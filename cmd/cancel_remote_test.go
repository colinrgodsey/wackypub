package cmd

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

// writeManifest adds a REMOTE_MANIFEST line routing agentID through the shim
// with the given behavior.
func writeManifest(t *testing.T, wsDir, agentID, behavior string) string {
	t.Helper()
	shim := getShim(t)
	content := fmt.Sprintf("%s: %s --behavior=%s\n", agentID, shim, behavior)
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RemoteManifestFile), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return shim
}

// writeManifestArgs is writeManifest with extra route args (used to point the
// shim at a bridge lock that mirrors wackyacp holding acp-session.lock).
func writeManifestArgs(t *testing.T, wsDir, agentID, behavior string, extraArgs ...string) string {
	t.Helper()
	shim := getShim(t)
	parts := append([]string{fmt.Sprintf("%s: %s --behavior=%s", agentID, shim, behavior)}, extraArgs...)
	content := strings.Join(parts, " ") + "\n"
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RemoteManifestFile), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return shim
}

func setupBridgedWS(t *testing.T, agentID, behavior string) string {
	t.Helper()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RootMarkerFile), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.AllowedAgentsFile), []byte(agentID+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, wsDir, agentID, behavior)
	return wsDir
}

// runBinary runs the real wackypub binary and returns its stdout/stderr.
func runBinary(t *testing.T, wsDir string, args ...string) (string, error) {
	t.Helper()
	bin := getWackypubBin(t)
	cmd := exec.Command(bin, append([]string{"--ws", wsDir}, args...)...)
	cmd.Dir = wsDir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

// TestAgentCancelCmd_BridgedRunningTurnStops is the review's key acceptance: a
// manifest-routed turn that is actually running (the shim blocks until
// cancelled) must stop when cancel is issued, and the next prompt must work.
func TestAgentCancelCmd_BridgedRunningTurnStops(t *testing.T) {
	agentID := "blockator"
	wsDir := setupBridgedWS(t, agentID, "block-until-cancel")

	bin := getWackypubBin(t)
	// Start a real prompt that will block in the shim's stream (the turn IS
	// running). The dispatching CLI holds the agent's session lock, writing
	// its PID; the next cancel finds it and SIGTERMs it.
	prompt := exec.Command(bin, "--ws", wsDir, "agent", agentID, "prompt", "go")
	prompt.Dir = wsDir
	var promptOut bytes.Buffer
	prompt.Stdout = &promptOut
	prompt.Stderr = &promptOut
	if err := prompt.Start(); err != nil {
		t.Fatal(err)
	}
	cleanupPrompt := func() { _ = prompt.Process.Kill(); _, _ = prompt.Process.Wait() }
	defer cleanupPrompt()

	// Wait until the session.lock exists and is held (the prompt's PID is in
	// it) - i.e. the turn is in flight.
	lockPath := filepath.Join(wsDir, agentID, "session.lock")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(lockPath); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("bridged turn never wrote %s (prompt out: %s)", lockPath, promptOut.String())
	}
	// The lock must name the prompt's PID (the dispatching process).
	data, _ := os.ReadFile(lockPath)
	promptPID := fmt.Sprintf("%d", prompt.Process.Pid)
	if strings.TrimSpace(string(data)) != promptPID {
		t.Fatalf("session.lock PID %q, want %q (dispatching prompt process)", strings.TrimSpace(string(data)), promptPID)
	}

	// Cancel from a separate process.
	cancelOut, cancelErr := runBinary(t, wsDir, "agent", agentID, "cancel")
	if cancelErr != nil {
		t.Fatalf("cancel failed: %v\n%s", cancelErr, cancelOut)
	}
	if !strings.Contains(cancelOut, "Sent SIGTERM") {
		t.Fatalf("cancel output = %q, want the SIGTERM acknowledgement", cancelOut)
	}

	// The prompt process must exit (SIGTERM -> signal ctx cancel -> stream ends).
	done := make(chan error, 1)
	go func() { done <- prompt.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("prompt process did not stop after cancel (out: %s)", promptOut.String())
	}

	// Next prompt works: re-route to the echo shim and confirm a reply.
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RemoteManifestFile),
		[]byte(agentID+": "+getShim(t)+" --behavior=echo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := runBinary(t, wsDir, "agent", agentID, "prompt", "again")
	if err != nil {
		t.Fatalf("next prompt failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "echo: again") {
		t.Fatalf("next prompt reply = %q, want 'echo: again'", out)
	}
}

// TestAgentCancelCmd_BridgedNoTurnRunning reports the no-in-flight-turn error
// when cancel is issued with nothing running (lock absent or stale).
func TestAgentCancelCmd_BridgedNoTurnRunning(t *testing.T) {
	agentID := "idlebridged"
	wsDir := setupBridgedWS(t, agentID, "echo")
	out, err := runBinary(t, wsDir, "agent", agentID, "cancel")
	if err == nil {
		t.Fatalf("cancel with no bridged turn running returned nil, want error; out=%s", out)
	}
	if !strings.Contains(out, `no in-flight turn for agent "`+agentID+`"`) {
		t.Fatalf("output = %q, want the no-in-flight-turn error", out)
	}
}

// TestAgentCancelCmd_BridgedNativeStillLocal preserves the native path: no
// manifest entry, no agent dir lock, cancel reports no turn (not a route dial).
func TestAgentCancelCmd_BridgedNativeStillLocal(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RootMarkerFile), nil, 0644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(wsDir, "nativeagent")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("native"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, adkAgent.AllowedAgentsFile), []byte("nativeagent\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := runBinary(t, wsDir, "agent", "nativeagent", "cancel")
	if err == nil {
		t.Fatalf("native cancel with no turn returned nil, want error; out=%s", out)
	}
	if !strings.Contains(out, `no in-flight turn for agent "nativeagent"`) {
		t.Fatalf("output = %q, want local no-turn error", out)
	}
}

// blockingModel answers a chat completion only after the request context ends,
// so a turn against it stays "running" until cancelled - used to hold a real
// turn open through a tcp-bridge -> tcp-serve path.
func blockingModel(t *testing.T, done chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		select {
		case done <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	return srv
}

// TestAgentCancelCmd_ThroughTCPBridge drives the cancel across a tcp-bridge to
// a tcp-serve host: the local dispatching CLI holds the session lock, and its
// SIGTERM cancels the turn that is running on the remote serve through the
// stdio bridge.
func TestAgentCancelCmd_ThroughTCPBridge(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "bridgesecret")
	// Remote serve workspace: a native agent whose model blocks until cancel.
	remoteWS := t.TempDir()
	mustWrite(t, filepath.Join(remoteWS, adkAgent.RootMarkerFile), nil)
	agentDir := filepath.Join(remoteWS, "remoteagent")
	mustWrite(t, filepath.Join(agentDir, "AGENTS.md"), []byte("remote"))
	mustWrite(t, filepath.Join(agentDir, adkAgent.AllowedAgentsFile), []byte("remoteagent\n"))
	done := make(chan struct{}, 1)
	model := blockingModel(t, done)
	defer model.Close()
	runtimeJSON := fmt.Sprintf(`{"provider":"openai","endpoint":%q,"model":"m","apiKey":"k","contextWindow":100000}`, model.URL)
	mustWrite(t, filepath.Join(agentDir, "runtime.json"), []byte(runtimeJSON))

	bin := getWackypubBin(t)
	// tcp-serve on loopback.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveAddr := lis.Addr().String()
	_ = lis.Close()
	serve := exec.Command(bin, "tcp-serve", "--listen", serveAddr)
	serve.Dir = remoteWS
	serve.Env = append(os.Environ(), "WACKYPUB_SERVE_TOKEN=bridgesecret")
	serve.Stderr = os.Stderr
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() }()

	// local ws: route remoteagent through tcp-bridge --remote <serveAddr>.
	localWS := t.TempDir()
	mustWrite(t, filepath.Join(localWS, adkAgent.RootMarkerFile), nil)
	mustWrite(t, filepath.Join(localWS, adkAgent.AllowedAgentsFile), []byte("remoteagent\n"))
	tokFile := filepath.Join(t.TempDir(), "token")
	mustWrite(t, tokFile, []byte("bridgesecret\n"))
	manifest := fmt.Sprintf("remoteagent: %s tcp-bridge --remote %s --token-file %s\n", bin, serveAddr, tokFile)
	mustWrite(t, filepath.Join(localWS, adkAgent.RemoteManifestFile), []byte(manifest))

	// Wait for serve readiness.
	waitServeReady(t, serveAddr)
	time.Sleep(200 * time.Millisecond)

	// Start a prompt; the remote turn blocks in the model.
	prompt := exec.Command(bin, "--ws", localWS, "agent", "remoteagent", "prompt", "go")
	prompt.Dir = localWS
	var pout bytes.Buffer
	prompt.Stdout = &pout
	prompt.Stderr = &pout
	if err := prompt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = prompt.Process.Kill(); _, _ = prompt.Process.Wait() }()

	lockPath := filepath.Join(localWS, "remoteagent", "session.lock")
	waitForFile(t, lockPath, 10*time.Second)

	// Cancel: SIGTERM the dispatching CLI; its ctx ends, the bridge stream
	// closes, the remote turn's request context ends.
	out, err := runBinary(t, localWS, "agent", "remoteagent", "cancel")
	if err != nil {
		t.Fatalf("cancel through tcp-bridge failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Sent SIGTERM") {
		t.Fatalf("cancel output = %q, want SIGTERM ack", out)
	}
	// Remote model must observe its request context ended (turn cancelled).
	// The SIGTERM -> CLI signal ctx -> bridge stream close -> remote turn
	// request context chain is threaded through several processes; allow a
	// generous bound so a loaded suite does not flake on a slightly slower hop.
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("remote model never observed cancellation - turn did not stop")
	}
}

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func waitServeReady(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("tcp-serve not ready on %s", addr)
}

// TestAgentCancelCmd_BridgedBridgeLockReached reproduces the live-check
// failure on the NUC (bugs/wackypub/cancel-ignores-remote-manifest-routes):
// `workspace locks` showed the turn HELD with the dispatching CLI's PID while
// `cancel` answered "session.lock is not held and records no usable PID",
// because the CLI-side session.lock hold had ended early (Release truncates
// the hint before unlocking) while the wackyacp bridge - which holds
// acp-session.lock for the whole turn - kept the harness turn running. Cancel
// must reach that bridge: it recovers the flock holder from the kernel
// /proc/locks view of acp-session.lock and SIGTERMs it, even though the lock
// file carries no usable PID hint.
func TestAgentCancelCmd_BridgedBridgeLockReached(t *testing.T) {
	agentID := "bridgehold"
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RootMarkerFile), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.AllowedAgentsFile), []byte(agentID+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}
	// The shim acts as the wackyacp bridge: it holds a lock at the bridge
	// lock path for the turn lifetime (like wackyacp's acp-session.lock).
	bridgeLock := filepath.Join(agentDir, "acp-session.lock")
	writeManifestArgs(t, wsDir, agentID, "block-until-cancel", "--bridge-lock", bridgeLock)

	bin := getWackypubBin(t)
	prompt := exec.Command(bin, "--ws", wsDir, "agent", agentID, "prompt", "go")
	prompt.Dir = wsDir
	var promptOut bytes.Buffer
	prompt.Stdout = &promptOut
	prompt.Stderr = &promptOut
	if err := prompt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = prompt.Process.Kill(); _, _ = prompt.Process.Wait() }()

	t.Logf("stage: starting; bridgeLock=%s", bridgeLock)
	// Wait until the bridge lock exists and is held by the shim (the running
	// turn's true owner).
	deadline := time.Now().Add(20 * time.Second)
	lockSeen := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(bridgeLock); err == nil {
			lockSeen = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("stage: bridge lock seen=%v prompt=%s", lockSeen, promptOut.String())
	if !lockSeen {
		t.Fatalf("bridge lock never appeared at %s (prompt out: %s)", bridgeLock, promptOut.String())
	}

	// Simulate the NUC state: the dispatching CLI's session.lock hold is gone
	// from the cancel process's view (on the NUC the cancel resolved a folder
	// where session.lock was absent/empty - Release leaves an empty file
	// behind, and a different cwd/A2A context can resolve a different root).
	// The bridge, however, still holds acp-session.lock for the turn, and that
	// is what cancel must reach.
	sessionLock := filepath.Join(agentDir, "session.lock")
	_ = os.Remove(sessionLock) // simulating the NUC: no usable session.lock

	// Cancel must now reach the BRIDGE (not the dead session.lock), via the
	// kernel flock holder of acp-session.lock.
	t.Logf("stage: issuing cancel")
	cancelOut, cancelErr := runBinary(t, wsDir, "agent", agentID, "cancel")
	t.Logf("stage: cancel returned out=%q err=%v", cancelOut, cancelErr)
	if cancelErr != nil {
		t.Fatalf("cancel failed: %v\n%s", cancelErr, cancelOut)
	}
	if !strings.Contains(cancelOut, "Sent SIGTERM") {
		t.Fatalf("cancel output = %q, want the SIGTERM acknowledgement", cancelOut)
	}
	// It must name the shim bridge executable, not the dispatching CLI.
	if !strings.Contains(cancelOut, "wackyshimbin") {
		t.Fatalf("cancel output = %q, want the bridge executable named", cancelOut)
	}

	// The prompt process must exit: the bridge got SIGTERM, its stream context
	// ends, and the dispatching CLI observes the stream end.
	t.Logf("stage: waiting for prompt process to exit")
	done := make(chan error, 1)
	go func() { done <- prompt.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Logf("stage: prompt out after cancel: %s", promptOut.String())
		if out, err := exec.Command("ps", "aux").Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				if strings.Contains(line, "bridgehold") || strings.Contains(line, "wackyshimbin") || strings.Contains(line, "block-until-cancel") {
					t.Logf("leftover: %s", line)
				}
			}
		}
		t.Fatalf("prompt process did not stop after bridge cancel (out: %s)", promptOut.String())
	}

	// Next prompt works: re-route to the echo behavior and confirm a reply
	// through a fresh bridge.
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RemoteManifestFile),
		[]byte(agentID+": "+getShim(t)+" --behavior=echo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := runBinary(t, wsDir, "agent", agentID, "prompt", "again")
	if err != nil {
		t.Fatalf("next prompt failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "echo: again") {
		t.Fatalf("next prompt reply = %q, want 'echo: again'", out)
	}
}
