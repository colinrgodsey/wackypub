package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func startTestRoutingClient(t *testing.T, wsDir string) (agentv1.AgentServiceClient, func()) {
	t.Helper()
	sdk := NewSDK(wsDir)
	router := NewRoutingServer(sdk)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := grpc.NewServer(router.UnknownServiceHandler())
	go func() {
		_ = srv.Serve(lis)
	}()

	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		srv.Stop()
		_ = lis.Close()
		t.Fatalf("grpc.NewClient: %v", err)
	}

	client := agentv1.NewAgentServiceClient(conn)
	cleanup := func() {
		_ = conn.Close()
		srv.Stop()
		_ = lis.Close()
	}
	return client, cleanup
}

func TestRoutingServer_ListAgents_MergesBridged(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}

	// Create native agent directory
	nativeDir := filepath.Join(wsDir, "nativeagent")
	if err := os.MkdirAll(nativeDir, 0755); err != nil {
		t.Fatalf("mkdir native: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nativeDir, "AGENTS.md"), []byte("native prompt"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	// Add bridged agent to REMOTE_MANIFEST without a directory
	manifest := "bridgedagent: /bin/echo\n"
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(manifest), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}

	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()

	resp, err := client.ListAgents(context.Background(), &agentv1.ListAgentsRequest{})
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}

	if len(resp.GetAgentIds()) != 2 {
		t.Fatalf("expected 2 agents, got %v", resp.GetAgentIds())
	}
	if resp.GetAgentIds()[0] != "bridgedagent" || resp.GetAgentIds()[1] != "nativeagent" {
		t.Fatalf("expected [bridgedagent, nativeagent], got %v", resp.GetAgentIds())
	}
}

func TestRoutingServer_BridgedAgentRouting(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)

	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}

	manifest := fmt.Sprintf("bridgedagent: %s --behavior=echo\n", shim)
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(manifest), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}

	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. InspectAgent routes to shim
	insp, err := client.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: "bridgedagent"})
	if err != nil {
		t.Fatalf("InspectAgent on bridged agent: %v", err)
	}
	if insp.GetAgentId() != "bridgedagent" {
		t.Errorf("expected agent ID %q, got %q", "bridgedagent", insp.GetAgentId())
	}

	// 2. AddAndGenerateTurnStream streams from shim
	stream, err := client.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId:     "bridgedagent",
		UserMessage: "hello bridge",
	})
	if err != nil {
		t.Fatalf("AddAndGenerateTurnStream: %v", err)
	}
	chunk, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream recv: %v", err)
	}
	if chunk.GetText() != "echo: hello bridge" {
		t.Errorf("expected 'echo: hello bridge', got %q", chunk.GetText())
	}

	// 3. ReadSession routes to shim
	readResp, err := client.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: "bridgedagent"})
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if len(readResp.GetTurns()) == 0 || readResp.GetTurns()[0].GetParts()[0].GetText() != "echo from shim: bridgedagent" {
		t.Errorf("expected shim read session echo, got %+v", readResp.GetTurns())
	}
}

func TestRoutingServer_RemoteManifestStrictPrecedence(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)

	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}

	// Create local folder for 'collisionagent' with local AGENTS.md
	localDir := filepath.Join(wsDir, "collisionagent")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir collisionagent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "AGENTS.md"), []byte("local directory"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	// Seed local session.jsonl with a local turn
	localSession := `{"seq":1,"role":"assistant","parts":[{"text":"local turn"}]}` + "\n"
	if err := os.WriteFile(filepath.Join(localDir, "session.jsonl"), []byte(localSession), 0644); err != nil {
		t.Fatalf("write session.jsonl: %v", err)
	}

	// Configure REMOTE_MANIFEST for collisionagent -> wackyshimbin
	manifest := fmt.Sprintf("collisionagent: %s --behavior=echo\n", shim)
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(manifest), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}

	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// ReadSession must hit the bridge (wackyshimbin), NEVER the local session.jsonl
	readResp, err := client.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: "collisionagent"})
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if len(readResp.GetTurns()) == 0 {
		t.Fatal("expected turns from shim")
	}
	if readResp.GetTurns()[0].GetParts()[0].GetText() == "local turn" {
		t.Fatal("COLLISION VIOLATION: routing server returned local session turn instead of bridge response!")
	}
	if readResp.GetTurns()[0].GetParts()[0].GetText() != "echo from shim: collisionagent" {
		t.Fatalf("expected shim echo, got %q", readResp.GetTurns()[0].GetParts()[0].GetText())
	}
}

func TestRoutingServer_MissingBridgeBinary_NoFallback(t *testing.T) {
	wsDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}
	// The repo-root WACKYPUB_ALLOWED_AGENTS is no longer committed; give this test its own
	// at the workspace root the SDK resolves to, and remove it afterwards.
	rootAllow := filepath.Join("..", "..", "WACKYPUB_ALLOWED_AGENTS")
	if err := os.WriteFile(rootAllow, []byte("agy\n"), 0644); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	defer func() { _ = os.Remove(rootAllow) }()
	t.Logf("cwd=%s allow=%v", mustGetwd(), fileExists(rootAllow))

	// Create local folder for 'ghostagent'
	localDir := filepath.Join(wsDir, "ghostagent")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir ghostagent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "AGENTS.md"), []byte("local ghost"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	// Route to non-existent binary
	manifest := "ghostagent: /nonexistent/path/to/bridge-bin\n"
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(manifest), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}

	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Must fail with bridge command not found error, and NEVER fall back to local directory
	_, err := client.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: "ghostagent"})
	if err == nil {
		t.Fatal("expected error for missing bridge binary, got nil")
	}
	if !strings.Contains(err.Error(), ErrBridgeCommandNotFound.Error()) && !errors.Is(err, ErrBridgeCommandNotFound) {
		t.Fatalf("expected bridge command not found error, got %v", err)
	}
}

func TestRoutingServer_NativeAgentRouting(t *testing.T) {
	wsDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}

	// The gate walks WACKYPUB_ALLOWED_AGENTS outward from the working directory, so stand
	// the roster in the workspace the test runs in and chdir there.
	if err := os.WriteFile(filepath.Join(wsDir, "WACKYPUB_ALLOWED_AGENTS"), []byte("agy\n"), 0644); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	t.Chdir(wsDir)

	nativeDir := filepath.Join(wsDir, "agy")
	if err := os.MkdirAll(nativeDir, 0755); err != nil {
		t.Fatalf("mkdir native: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nativeDir, "AGENTS.md"), []byte("hello native agent"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. InspectAgent via reflection calls targetSDK.InspectAgent
	insp, err := client.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: "agy"})
	if err != nil {
		t.Fatalf("InspectAgent on native agent: %v", err)
	}
	if !insp.GetAgentDirExists() {
		t.Fatal("expected native agent dir to exist")
	}

	// 2. RenderSystemPrompt via reflection calls targetSDK.RenderSystemPrompt
	promptResp, err := client.RenderSystemPrompt(ctx, &agentv1.RenderSystemPromptRequest{AgentId: "agy"})
	if err != nil {
		t.Fatalf("RenderSystemPrompt on native agent: %v", err)
	}
	if promptResp.GetRenderedPrompt() != "hello native agent" {
		t.Errorf("expected 'hello native agent', got %q", promptResp.GetRenderedPrompt())
	}

	// 3. InspectAgentLocks via reflection stays local
	locksResp, err := client.InspectAgentLocks(ctx, &agentv1.InspectAgentLocksRequest{})
	if err != nil {
		t.Fatalf("InspectAgentLocks: %v", err)
	}
	if len(locksResp.GetObservations()) != 1 || locksResp.GetObservations()[0].GetAgentId() != "agy" {
		t.Errorf("expected 1 observation for agy, got %+v", locksResp.GetObservations())
	}
}

func mustGetwd() string        { d, _ := os.Getwd(); return d }
func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// A bridged turn stream takes session.lock first, so while another
// caller holds it (e.g. a CLI dispatch), the server caller stands in
// the same wait line and does not reach the bridge until it frees.
func TestRoutingServer_BridgedTurnWaitsOnSessionLock(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte("bridgedagent: "+shim+" --behavior=echo\n"), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}
	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()
	lock, err := AcquireSessionLockContext(context.Background(), filepath.Join(wsDir, "bridgedagent"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId: "bridgedagent", UserMessage: "blocked"})
	if err != nil {
		t.Fatalf("AddAndGenerateTurnStream: %v", err)
	}
	// The shim has not been reached while session.lock is held.
	type recvResult struct {
		chunk *agentv1.AddAndGenerateTurnStreamResponse
		err   error
	}
	recvCh := make(chan recvResult, 1)
	go func() {
		c, err := stream.Recv()
		recvCh <- recvResult{c, err}
	}()
	select {
	case <-recvCh:
		t.Fatal("bridged turn reached the shim while session.lock was held")
	case <-time.After(300 * time.Millisecond):
	}
	lock.Release()
	res := <-recvCh
	chunk, err := res.chunk, res.err
	if err != nil {
		t.Fatalf("stream recv after release: %v", err)
	}
	if chunk.GetText() != "echo: blocked" {
		t.Errorf("expected 'echo: blocked', got %q", chunk.GetText())
	}
}

// Several CLI-style and server callers wait for one bridged agent
// whose bridge takes a second lock at process start. With session.lock
// first everywhere, bridges are only spawned by the lock holder, so
// nobody deadlocks and turns complete in arrival order.
func TestRoutingServer_MixedCLIAndServerCallersInOrder(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}
	bridgeLock := filepath.Join(wsDir, "bridgedagent", "acp-session.lock")
	manifest := fmt.Sprintf("bridgedagent: %s --behavior=echo --bridge-lock=%s --bridge-lock-at-start\n", shim, bridgeLock)
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(manifest), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}
	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()
	sdk := NewSDK(wsDir)
	var mu sync.Mutex
	var done []string
	var wg sync.WaitGroup
	call := func(name string, viaServer bool) {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var stream agentv1.AgentService_AddAndGenerateTurnStreamClient
		var err error
		if viaServer {
			stream, err = client.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "bridgedagent", UserMessage: name})
		} else {
			// CLI style: session.lock first, then resolve the bridge.
			lock, lerr := AcquireSessionLockContext(ctx, filepath.Join(wsDir, "bridgedagent"))
			if lerr != nil {
				t.Errorf("cli %s session.lock: %v", name, lerr)
				return
			}
			defer lock.Release()
			cli, cl, rerr := ResolveAgentClient(ctx, sdk, "bridgedagent")
			if rerr != nil {
				t.Errorf("cli %s resolve: %v", name, rerr)
				return
			}
			defer cl()
			stream, err = cli.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "bridgedagent", UserMessage: name})
		}
		if err != nil {
			t.Errorf("caller %s stream: %v", name, err)
			return
		}
		for {
			chunk, rerr := stream.Recv()
			if rerr != nil {
				break
			}
			if chunk.GetText() != "" {
				mu.Lock()
				done = append(done, chunk.GetText())
				mu.Unlock()
			}
		}
	}
	names := []string{"cli1", "srv1", "cli2", "srv2", "cli3", "srv3"}
	for i, name := range names {
		wg.Add(1)
		go call(name, i%2 == 1)
		time.Sleep(100 * time.Millisecond)
	}
	wg.Wait()
	want := []string{"echo: cli1", "echo: srv1", "echo: cli2", "echo: srv2", "echo: cli3", "echo: srv3"}
	if fmt.Sprint(done) != fmt.Sprint(want) {
		t.Fatalf("completion order = %v, want %v", done, want)
	}
}

// A server message still waiting in session.lock, taken back via its
// context, never reaches the bridge.
func TestRoutingServer_WaitingBridgedTurnCancelledBeforeBridge(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte("bridgedagent: "+shim+" --behavior=echo\n"), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}
	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()
	lock, err := AcquireSessionLockContext(context.Background(), filepath.Join(wsDir, "bridgedagent"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := client.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId: "bridgedagent", UserMessage: "taken back"})
	if err != nil {
		t.Fatalf("AddAndGenerateTurnStream: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	cancel()
	// The forward must error out without reaching the shim.
	if _, err := stream.Recv(); err == nil {
		t.Fatal("cancelled waiting turn reached the bridge")
	}
	lock.Release()
	// The server still serves the agent afterwards.
	stream2, err := client.AddAndGenerateTurnStream(context.Background(), &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId: "bridgedagent", UserMessage: "after"})
	if err != nil {
		t.Fatalf("post-cancel stream: %v", err)
	}
	chunk, err := stream2.Recv()
	if err != nil || chunk.GetText() != "echo: after" {
		t.Fatalf("post-cancel turn: chunk=%v err=%v", chunk, err)
	}
}

// CancelTurn from another caller ends only the in-flight bridged turn
// while the server holds session.lock for it; the server keeps running.
func TestRoutingServer_CancelBridgedTurnKeepsServer(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}
	bridgeLock := filepath.Join(wsDir, "bridgedagent", "acp-session.lock")
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(fmt.Sprintf("bridgedagent: %s --behavior=block-until-cancel --bridge-lock=%s\n", shim, bridgeLock)), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}
	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()
	stream, err := client.AddAndGenerateTurnStream(context.Background(), &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId: "bridgedagent", UserMessage: "held"})
	if err != nil {
		t.Fatalf("AddAndGenerateTurnStream: %v", err)
	}
	// Give the turn time to reach the shim and hold.
	time.Sleep(300 * time.Millisecond)
	if _, err := client.CancelTurn(context.Background(), &agentv1.CancelTurnRequest{AgentId: "bridgedagent"}); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	// The in-flight stream ends.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelled turn stream did not end")
		}
	}
	// The server still serves the agent.
	stream2, err := client.AddAndGenerateTurnStream(context.Background(), &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId: "bridgedagent", UserMessage: "again"})
	if err != nil {
		t.Fatalf("post-cancel stream: %v", err)
	}
	_ = stream2
}

// With report_waiting set, the waiting frame arrives while the caller
// still waits for session.lock; started arrives only after release.
func TestRoutingServer_BridgedWaitingSentBeforeLockGranted(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("root marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte("bridgedagent: "+shim+" --behavior=echo\n"), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}
	client, cleanup := startTestRoutingClient(t, wsDir)
	defer cleanup()
	lock, err := AcquireSessionLockContext(context.Background(), filepath.Join(wsDir, "bridgedagent"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	stream, err := client.AddAndGenerateTurnStream(context.Background(), &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId: "bridgedagent", UserMessage: "held", ReportWaiting: true})
	if err != nil {
		t.Fatalf("AddAndGenerateTurnStream: %v", err)
	}
	// waiting must arrive while the lock is still held by this test.
	type recvResult struct {
		chunk *agentv1.AddAndGenerateTurnStreamResponse
		err   error
	}
	recvCh := make(chan recvResult, 1)
	go func() {
		c, err := stream.Recv()
		recvCh <- recvResult{c, err}
	}()
	select {
	case res := <-recvCh:
		if res.err != nil {
			t.Fatalf("first frame error: %v", res.err)
		}
		if !res.chunk.GetWaiting() || res.chunk.GetPosition() != 0 {
			t.Fatalf("first frame = %+v, want waiting position 0", res.chunk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting frame did not arrive while the lock was held")
	}
	// started must not arrive until the lock is released.
	select {
	case res := <-recvCh:
		t.Fatalf("frame arrived before release: %+v", res.chunk)
	case <-time.After(200 * time.Millisecond):
	}
	lock.Release()
	go func() {
		c, err := stream.Recv()
		recvCh <- recvResult{c, err}
	}()
	select {
	case res := <-recvCh:
		if res.err != nil || !res.chunk.GetStarted() {
			t.Fatalf("frame after release = %+v err=%v, want started", res.chunk, res.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("started frame did not arrive after release")
	}
}
