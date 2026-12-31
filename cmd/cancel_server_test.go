package cmd

import (
	"context"
	"fmt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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

// startBlockingTurn starts an AddAndGenerateTurnStream on the server directly
// (no dispatching CLI, so the server process holds the session lock) and
// drains the stream in a goroutine. It returns a cancel func for the client
// context and the serve address.
func startBlockingTurn(t *testing.T, client agentv1.AgentServiceClient, agentID string) context.CancelFunc {
	return startBlockingTurnWithToken(t, client, agentID, "serversecret")
}

func startBlockingTurnWithToken(t *testing.T, client agentv1.AgentServiceClient, agentID, token string) context.CancelFunc {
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

// A turn running inside tcp-serve is cancelled through the CancelTurn RPC
// via the manifest route; the server process is not signalled and keeps
// serving.
func TestAgentCancel_ServerTurnCancelledViaRPC_ServerKeepsRunning(t *testing.T) {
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
	cancelTurn := startBlockingTurn(t, client, "serveragent")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}
	waitForServerLock(t, wsDir, "serveragent")

	// Route the agent through tcp-bridge so local cancel can reach the server.
	tokFile := filepath.Join(t.TempDir(), "token")
	mustWrite(t, tokFile, []byte("serversecret\n"))
	manifest := fmt.Sprintf("serveragent: %s tcp-bridge --remote %s --token-file %s\n", getWackypubBin(t), addr, tokFile)
	mustWrite(t, filepath.Join(wsDir, adkAgent.RemoteManifestFile), []byte(manifest))

	out, err := runBinary(t, wsDir, "agent", "serveragent", "cancel")
	if err != nil {
		t.Fatalf("cancel failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "on the server") {
		t.Fatalf("cancel output = %q, want the remote-server acknowledgement", out)
	}

	// The model observed the cancellation (turn ended in the server).
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("server turn did not stop after RPC cancel")
	}
	// The server process is still alive.
	if err := serve.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("serve process exited after cancel: %v", err)
	}
}

// Without a manifest route the turn cannot be reached except by signalling
// the server, so cancel refuses and does nothing.
func TestAgentCancel_ServerTurnNoRoute_RefusesAndServerKeepsRunning(t *testing.T) {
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
	cancelTurn := startBlockingTurn(t, client, "serveragent")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}
	waitForServerLock(t, wsDir, "serveragent")

	out, err := runBinary(t, wsDir, "agent", "serveragent", "cancel")
	if err == nil {
		t.Fatalf("cancel with no manifest route returned nil, want refusal; out=%s", out)
	}
	if !strings.Contains(out, "refusing to signal") {
		t.Fatalf("output = %q, want refusal to signal the server", out)
	}
	// The turn is still running: the model has not observed a cancellation.
	select {
	case <-done:
		t.Fatal("turn was cancelled despite refusal")
	default:
	}
	if err := serve.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("serve process exited after refused cancel: %v", err)
	}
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
	// Consume the initial snapshot so the watch is live-streaming.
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
	cancelTurn := startBlockingTurnWithToken(t, client, "turnagent", "turnsecret")
	defer cancelTurn()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("model never hit")
	}

	if err := serve.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	// While the turn runs, shutdown must wait.
	waitErr := make(chan error, 1)
	go func() { waitErr <- serve.Wait() }()
	select {
	case <-waitErr:
		t.Fatal("tcp-serve exited while a turn was still running")
	case <-time.After(2 * time.Second):
	}
	// Let the turn finish; the server then exits.
	close(release)
	select {
	case <-waitErr:
	case <-time.After(10 * time.Second):
		t.Fatal("tcp-serve did not exit after the turn finished")
	}
}
