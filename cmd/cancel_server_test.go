package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// startServeWithAgent starts a tcp-serve on loopback for wsDir and returns
// its address and process. The caller owns killing/waiting on the process.
func startServeWithAgent(t *testing.T, wsDir, token string) (string, *exec.Cmd) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	serve := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", addr)
	serve.Dir = wsDir
	serve.Env = append(os.Environ(), "WACKYPUB_SERVE_TOKEN="+token)
	serve.Stderr = os.Stderr
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	waitServeReady(t, addr)
	return addr, serve
}

func writeServeAgent(t *testing.T, wsDir, agentID, endpoint string) {
	t.Helper()
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(agentDir, "AGENTS.md"), []byte(agentID))
	runtimeJSON := fmt.Sprintf(`{"provider":"openai","endpoint":%q,"model":"m","apiKey":"k","contextWindow":100000}`, endpoint)
	mustWrite(t, filepath.Join(agentDir, "runtime.json"), []byte(runtimeJSON))
}

func dialServeClient(t *testing.T, addr, token string) agentv1.AgentServiceClient {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial serve: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

// startBlockingTurn starts an AddAndGenerateTurnStream on the server
// directly (no dispatching CLI, so the server process holds the session
// lock) and drains the stream in a goroutine.
func startBlockingTurn(t *testing.T, client agentv1.AgentServiceClient, agentID, token string) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ctx = withBearer(ctx, token)
	stream, err := client.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: agentID, UserMessage: "go"})
	if err != nil {
		cancel()
		t.Fatalf("start turn: %v", err)
	}
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()
	return cancel
}

func waitForServerLock(t *testing.T, wsDir, agentID string) {
	t.Helper()
	lockPath := filepath.Join(wsDir, agentID, "session.lock")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(lockPath); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server turn never wrote %s", lockPath)
}

func assertProcessAlive(t *testing.T, cmd *exec.Cmd, what string) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("%s exited unexpectedly: %v", what, err)
	}
}

// A turn running inside tcp-serve is cancelled through the server's local
// control socket; the server process is not signalled, and a second agent's
// turn that is in flight at the same time finishes undisturbed.
func TestAgentCancel_ServerTurnCancelledViaControlSocket_SecondAgentUndisturbed(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "serversecret")
	wsDir := t.TempDir()
	mustWrite(t, filepath.Join(wsDir, adkAgent.RootMarkerFile), nil)
	done := make(chan struct{}, 1)
	model, hit := blockingModel(t, done)
	defer model.Close()
	writeServeAgent(t, wsDir, "serveragent", model.URL)

	// Second agent on a gated model: it stays in flight until released, so
	// the cancel below lands while both turns are running.
	otherHit := make(chan struct{}, 1)
	otherRelease := make(chan struct{})
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case otherHit <- struct{}{}:
		default:
		}
		<-otherRelease
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"other reply"},"finish_reason":"stop"}]}`)
	}))
	defer otherSrv.Close()
	writeServeAgent(t, wsDir, "otheragent", otherSrv.URL)

	addr, serve := startServeWithAgent(t, wsDir, "serversecret")
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()

	client := dialServeClient(t, addr, "serversecret")
	cancelTurn := startBlockingTurn(t, client, "serveragent", "serversecret")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}
	waitForServerLock(t, wsDir, "serveragent")

	// Start the second agent's turn and confirm it is in flight before the cancel.
	ctx, cancelCtx := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelCtx()
	ctx = withBearer(ctx, "serversecret")
	otherStream, err := client.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "otheragent", UserMessage: "hi"})
	if err != nil {
		t.Fatalf("second agent turn: %v", err)
	}
	select {
	case <-otherHit:
	case <-time.After(10 * time.Second):
		t.Fatal("second agent model never hit")
	}

	// Cancel the first agent while both turns are running.
	out, err := runBinary(t, wsDir, "agent", "serveragent", "cancel")
	if err != nil {
		t.Fatalf("cancel failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "on the server") {
		t.Fatalf("cancel output = %q, want the remote-server acknowledgement", out)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("server turn did not stop after control-socket cancel")
	}
	assertProcessAlive(t, serve, "serve process")

	// The second agent is still in flight: release its model and verify the
	// full reply arrives undisturbed.
	close(otherRelease)
	reply := ""
	for {
		resp, err := otherStream.Recv()
		if err != nil {
			break
		}
		if resp.GetText() != "" {
			reply = resp.GetText()
		}
	}
	if reply != "other reply" {
		t.Fatalf("second agent reply = %q, want %q", reply, "other reply")
	}
}

// The control socket lives in a fixed per-user directory, not $TMPDIR, so a
// cancel issued with a different TMPDIR than the server still finds it.
func TestAgentCancel_ServerTurn_DifferentTMPDIR(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "serversecret")
	wsDir := t.TempDir()
	mustWrite(t, filepath.Join(wsDir, adkAgent.RootMarkerFile), nil)
	done := make(chan struct{}, 1)
	model, hit := blockingModel(t, done)
	defer model.Close()
	writeServeAgent(t, wsDir, "serveragent", model.URL)

	addr, serve := startServeWithAgent(t, wsDir, "serversecret")
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()

	client := dialServeClient(t, addr, "serversecret")
	cancelTurn := startBlockingTurn(t, client, "serveragent", "serversecret")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}
	waitForServerLock(t, wsDir, "serveragent")

	// Cancel from a shell whose TMPDIR differs from the server's.
	bin := getWackypubBin(t)
	cmd := exec.Command(bin, "--ws", wsDir, "agent", "serveragent", "cancel")
	cmd.Dir = wsDir
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("cancel with different TMPDIR failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "on the server") {
		t.Fatalf("cancel output = %q, want the remote-server acknowledgement", out.String())
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("server turn did not stop")
	}
	assertProcessAlive(t, serve, "serve process")
}

// When the server's control socket is gone (e.g. a server that does not
// expose one), cancel refuses and does nothing: no signal, turn keeps
// running.
func TestAgentCancel_ServerTurnNoControlSocket_Refuses(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "serversecret")
	wsDir := t.TempDir()
	mustWrite(t, filepath.Join(wsDir, adkAgent.RootMarkerFile), nil)
	done := make(chan struct{}, 1)
	model, hit := blockingModel(t, done)
	defer model.Close()
	writeServeAgent(t, wsDir, "serveragent", model.URL)

	addr, serve := startServeWithAgent(t, wsDir, "serversecret")
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()

	client := dialServeClient(t, addr, "serversecret")
	cancelTurn := startBlockingTurn(t, client, "serveragent", "serversecret")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}
	waitForServerLock(t, wsDir, "serveragent")

	// Remove the control socket for the serve PID, as if the server did not
	// expose one.
	sock := filepath.Join("/tmp", fmt.Sprintf("wackypub-ctl-%d", os.Getuid()), fmt.Sprintf("wackypub-serve-%d.sock", serve.Process.Pid))
	if err := os.Remove(sock); err != nil {
		t.Fatalf("remove control socket: %v", err)
	}

	out, err := runBinary(t, wsDir, "agent", "serveragent", "cancel")
	if err == nil {
		t.Fatalf("cancel with no control socket returned nil, want refusal; out=%s", out)
	}
	if !strings.Contains(out, "refusing to signal") {
		t.Fatalf("output = %q, want refusal to signal the server", out)
	}
	select {
	case <-done:
		t.Fatal("turn was cancelled despite refusal")
	default:
	}
	assertProcessAlive(t, serve, "serve process")
}

// A bridged turn proxied through server A to server B is cancelled by a
// CancelTurn RPC sent to server A: A cancels its forwarded stream, which
// tears down the bridge turn on B.
func TestCancelTurn_BridgedTurnViaServerACancelledAtA(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "bridgesecret")
	// Server B: hosts the bridged agent with a blocking model.
	wsB := t.TempDir()
	mustWrite(t, filepath.Join(wsB, adkAgent.RootMarkerFile), nil)
	done := make(chan struct{}, 1)
	model, hit := blockingModel(t, done)
	defer model.Close()
	writeServeAgent(t, wsB, "bridgedagent", model.URL)
	addrB, serveB := startServeWithAgent(t, wsB, "bridgesecret")
	defer func() { _ = serveB.Process.Kill(); _, _ = serveB.Process.Wait() }()

	// Server A: routes bridgedagent through tcp-bridge to B.
	wsA := t.TempDir()
	mustWrite(t, filepath.Join(wsA, adkAgent.RootMarkerFile), nil)
	tokFile := filepath.Join(t.TempDir(), "token")
	mustWrite(t, tokFile, []byte("bridgesecret\n"))
	manifest := fmt.Sprintf("bridgedagent: %s tcp-bridge --remote %s --token-file %s\n", getWackypubBin(t), addrB, tokFile)
	mustWrite(t, filepath.Join(wsA, adkAgent.RemoteManifestFile), []byte(manifest))
	addrA, serveA := startServeWithAgent(t, wsA, "bridgesecret")
	defer func() { _ = serveA.Process.Kill(); _, _ = serveA.Process.Wait() }()

	clientA := dialServeClient(t, addrA, "bridgesecret")
	cancelTurn := startBlockingTurn(t, clientA, "bridgedagent", "bridgesecret")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model on server B never hit")
	}

	ctx, cancelCtx := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelCtx()
	ctx = withBearer(ctx, "bridgesecret")
	if _, err := clientA.CancelTurn(ctx, &agentv1.CancelTurnRequest{AgentId: "bridgedagent"}); err != nil {
		t.Fatalf("CancelTurn via server A: %v", err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("bridged turn did not stop after CancelTurn at server A")
	}
	assertProcessAlive(t, serveA, "server A")
	assertProcessAlive(t, serveB, "server B")
}

// SIGTERM with an open watch stream exits promptly: watch streams are
// ended immediately on shutdown instead of holding GracefulStop open.
func TestTCPServe_SIGTERMWithOpenWatch_ExitsPromptly(t *testing.T) {
	wsDir := t.TempDir()
	mustWrite(t, filepath.Join(wsDir, adkAgent.RootMarkerFile), nil)
	agentDir := filepath.Join(wsDir, "watchagent")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(agentDir, "AGENTS.md"), []byte("watch"))
	_ = adkAgent.AppendSessionTurn(agentDir, "user", "hello")

	addr, serve := startServeWithAgent(t, wsDir, "watchsecret")
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()

	ctx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	ctx = withBearer(ctx, "watchsecret")
	client := dialServeClient(t, addr, "watchsecret")
	stream, err := client.SubscribeSession(ctx, &agentv1.SubscribeSessionRequest{AgentId: "watchagent"})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("initial watch event: %v", err)
	}

	watchDone := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				watchDone <- err
				return
			}
		}
	}()

	if err := serve.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- serve.Wait() }()
	select {
	case <-waitErr:
	case <-time.After(10 * time.Second):
		t.Fatal("tcp-serve did not exit promptly with an open watch stream")
	}
	select {
	case <-watchDone:
	case <-time.After(5 * time.Second):
		t.Fatal("watch stream did not end on shutdown")
	}
}

// SIGTERM with a watch on a bridged agent also exits promptly: bridged
// SubscribeSession streams are registered in the watch registry too.
func TestTCPServe_SIGTERMWithBridgedWatch_ExitsPromptly(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "bridgesecret")
	wsB := t.TempDir()
	mustWrite(t, filepath.Join(wsB, adkAgent.RootMarkerFile), nil)
	agentDir := filepath.Join(wsB, "bridgedwatch")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(agentDir, "AGENTS.md"), []byte("bridgedwatch"))
	_ = adkAgent.AppendSessionTurn(agentDir, "user", "hello")
	addrB, serveB := startServeWithAgent(t, wsB, "bridgesecret")
	defer func() { _ = serveB.Process.Kill(); _, _ = serveB.Process.Wait() }()

	wsA := t.TempDir()
	mustWrite(t, filepath.Join(wsA, adkAgent.RootMarkerFile), nil)
	tokFile := filepath.Join(t.TempDir(), "token")
	mustWrite(t, tokFile, []byte("bridgesecret\n"))
	manifest := fmt.Sprintf("bridgedwatch: %s tcp-bridge --remote %s --token-file %s\n", getWackypubBin(t), addrB, tokFile)
	mustWrite(t, filepath.Join(wsA, adkAgent.RemoteManifestFile), []byte(manifest))
	addrA, serveA := startServeWithAgent(t, wsA, "bridgesecret")
	defer func() { _ = serveA.Process.Kill(); _, _ = serveA.Process.Wait() }()

	ctx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	ctx = withBearer(ctx, "bridgesecret")
	clientA := dialServeClient(t, addrA, "bridgesecret")
	stream, err := clientA.SubscribeSession(ctx, &agentv1.SubscribeSessionRequest{AgentId: "bridgedwatch"})
	if err != nil {
		t.Fatalf("subscribe bridged: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("initial bridged watch event: %v", err)
	}

	if err := serveA.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- serveA.Wait() }()
	select {
	case <-waitErr:
	case <-time.After(10 * time.Second):
		t.Fatal("server A did not exit promptly with an open bridged watch stream")
	}
	assertProcessAlive(t, serveB, "server B")
}

// SIGTERM with a real turn running waits for the turn, then exits.
func TestTCPServe_SIGTERMWithTurnRunning_WaitsForTurn(t *testing.T) {
	wsDir := t.TempDir()
	mustWrite(t, filepath.Join(wsDir, adkAgent.RootMarkerFile), nil)
	release := make(chan struct{})
	hit := make(chan struct{}, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case hit <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	defer model.Close()
	writeServeAgent(t, wsDir, "turnagent", model.URL)

	addr, serve := startServeWithAgent(t, wsDir, "turnsecret")
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()

	client := dialServeClient(t, addr, "turnsecret")
	cancelTurn := startBlockingTurn(t, client, "turnagent", "turnsecret")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}

	if err := serve.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- serve.Wait() }()
	select {
	case <-waitErr:
		t.Fatal("tcp-serve exited while a turn was still running")
	case <-time.After(2 * time.Second):
	}
	close(release)
	select {
	case <-waitErr:
	case <-time.After(10 * time.Second):
		t.Fatal("tcp-serve did not exit after the turn finished")
	}
}

// Colin's reproduction: two prompts for the same bridged agent through a
// front server. FIRST holds the turn, SECOND waits on the session lock.
// CancelTurn on the front server must end FIRST (the running turn), leave
// SECOND queued, and a second CancelTurn after FIRST ends must end SECOND.
func TestCancelTurn_BridgedTwoPrompts_CancelsRunningThenWaiting(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "bridgesecret")
	wsB := t.TempDir()
	mustWrite(t, filepath.Join(wsB, adkAgent.RootMarkerFile), nil)
	var mu sync.Mutex
	var calls int32
	hits := make(chan int32, 4)
	cancelled := make(chan int32, 4)
	release := make([]chan struct{}, 3)
	for i := range release {
		release[i] = make(chan struct{})
	}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		select {
		case hits <- c:
		default:
		}
		idx := int(c) - 1
		if idx < 0 || idx > 2 {
			idx = 2
		}
		select {
		case <-release[idx]:
		case <-r.Context().Done():
			select {
			case cancelled <- c:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"reply-%d"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`, c)
	}))
	defer model.Close()
	writeServeAgent(t, wsB, "cc", model.URL)
	addrB, serveB := startServeWithAgent(t, wsB, "bridgesecret")
	defer func() { _ = serveB.Process.Kill(); _, _ = serveB.Process.Wait() }()

	wsA := t.TempDir()
	mustWrite(t, filepath.Join(wsA, adkAgent.RootMarkerFile), nil)
	tokFile := filepath.Join(t.TempDir(), "token")
	mustWrite(t, tokFile, []byte("bridgesecret\n"))
	manifest := fmt.Sprintf("cc: %s tcp-bridge --remote %s --token-file %s\n", getWackypubBin(t), addrB, tokFile)
	mustWrite(t, filepath.Join(wsA, adkAgent.RemoteManifestFile), []byte(manifest))
	addrA, serveA := startServeWithAgent(t, wsA, "bridgesecret")
	defer func() { _ = serveA.Process.Kill(); _, _ = serveA.Process.Wait() }()

	startPrompt := func(text string) (agentv1.AgentService_AddAndGenerateTurnStreamClient, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ctx = withBearer(ctx, "bridgesecret")
		stream, err := dialServeClient(t, addrA, "bridgesecret").AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "cc", UserMessage: text})
		if err != nil {
			cancel()
			t.Fatalf("start prompt %q: %v", text, err)
		}
		return stream, cancel
	}
	cancelOnA := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = withBearer(ctx, "bridgesecret")
		if _, err := dialServeClient(t, addrA, "bridgesecret").CancelTurn(ctx, &agentv1.CancelTurnRequest{AgentId: "cc"}); err != nil {
			t.Fatalf("CancelTurn on A: %v", err)
		}
	}

	firstStream, firstCancel := startPrompt("first")
	defer firstCancel()
	select {
	case c := <-hits:
		if c != 1 {
			t.Fatalf("expected first model call, got %d", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first prompt never reached the model")
	}
	secondStream, secondCancel := startPrompt("second")
	defer secondCancel()
	// Give SECOND time to forward and queue on the session lock behind FIRST.
	time.Sleep(500 * time.Millisecond)

	cancelOnA()
	select {
	case c := <-cancelled:
		if c != 1 {
			t.Fatalf("cancelled model call %d, want 1 (the running turn)", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("FIRST turn was not cancelled")
	}
	// SECOND must still be in flight and reach the model.
	select {
	case c := <-hits:
		if c != 2 {
			t.Fatalf("expected second model call, got %d", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SECOND prompt never reached the model after FIRST was cancelled")
	}
	// THIRD arrives while SECOND is running; it must queue behind SECOND,
	// not take over the in-flight registration.
	thirdStream, thirdCancel := startPrompt("third")
	defer thirdCancel()
	time.Sleep(500 * time.Millisecond)

	// A second cancel now ends SECOND (the running turn), not THIRD.
	cancelOnA()
	select {
	case c := <-cancelled:
		if c != 2 {
			t.Fatalf("cancelled model call %d, want 2 (the turn now running)", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SECOND turn was not cancelled by the second CancelTurn")
	}
	// THIRD must reach the model and finish undisturbed.
	select {
	case c := <-hits:
		if c != 3 {
			t.Fatalf("expected third model call, got %d", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("THIRD prompt never reached the model after SECOND was cancelled")
	}
	close(release[2])
	reply := ""
	for {
		resp, err := thirdStream.Recv()
		if err != nil {
			break
		}
		if resp.GetText() != "" {
			reply = resp.GetText()
		}
	}
	if reply != "reply-3" {
		t.Fatalf("THIRD reply = %q, want %q", reply, "reply-3")
	}
	// The cancelled streams end without erroring the clients.
	for _, st := range []agentv1.AgentService_AddAndGenerateTurnStreamClient{firstStream, secondStream} {
		for {
			if _, err := st.Recv(); err != nil {
				break
			}
		}
	}
	assertProcessAlive(t, serveA, "server A")
	assertProcessAlive(t, serveB, "server B")
}
