package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	"google.golang.org/genai"
)

type mcpCLILogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mcpCLILogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *mcpCLILogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type mcpCLITestServer struct {
	wsDir   string
	agentID string
	bin     string
	base    string
	token   string
	log     *mcpCLILogBuffer
	cmd     *exec.Cmd
	done    chan struct{}
}

func startMCPCLIServer(t *testing.T, answer string, delay time.Duration) *mcpCLITestServer {
	t.Helper()
	wsDir, agentID := stdioWorkspaceSlow(t, answer, delay)
	runtimePath := filepath.Join(wsDir, agentID, "runtime.json")
	var runtime map[string]any
	data, err := os.ReadFile(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &runtime); err != nil {
		t.Fatal(err)
	}
	runtime["maxImageDimension"] = 1568
	data, _ = json.Marshal(runtime)
	if err := os.WriteFile(runtimePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	token := "test-mcp-token"
	tokenFile := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokenFile, []byte("mcp:"+token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := getWackypubBin(t)
	grpcAddr, wsAddr := freeAddr(t), freeAddr(t)
	cmd := exec.Command(bin, "--ws", wsDir, "tcp-serve", "--listen", grpcAddr, "--ws-listen", wsAddr, "--mcp", "--token-file", tokenFile)
	cmd.Dir = wsDir
	cmd.Env = append(unsetEnv(os.Environ(), serveTokenEnv),
		"WACKYPUB_SERVE_TOKEN=server-secret",
		"WACKYPUB_BRIDGE_HOPS=7",
		"WACKYPUB_CALL_CHAIN=chain")
	log := &mcpCLILogBuffer{}
	cmd.Stderr = log
	cmd.Stdout = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	s := &mcpCLITestServer{wsDir: wsDir, agentID: agentID, bin: bin, base: "http://" + wsAddr, token: token, log: log, cmd: cmd, done: done}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		status, _ := mcpCLIRequest(t, s.base+"/mcp/_all_", token, "tools/list", nil)
		if status == 200 {
			return s
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server did not become ready: %s", log.String())
	return nil
}

func mcpCLIRequest(t *testing.T, url, token, method string, params any) (int, string) {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		body["params"] = params
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func mcpCLIData(t *testing.T, body string) map[string]any {
	t.Helper()
	idx := strings.Index(body, "data: ")
	if idx < 0 {
		t.Fatalf("no MCP data in %q", body)
	}
	data := strings.TrimSpace(body[idx+len("data: "):])
	var out map[string]any
	if err := json.Unmarshal([]byte(data), &out); err != nil {
		t.Fatalf("unmarshal %q: %v", data, err)
	}
	return out
}

func mcpCLICall(t *testing.T, s *mcpCLITestServer, path string, args map[string]any) (int, map[string]any) {
	t.Helper()
	status, body := mcpCLIRequest(t, s.base+path, s.token, "tools/call", map[string]any{
		"name": "wackypub", "arguments": args,
	})
	if status != 200 {
		return status, nil
	}
	return status, mcpCLIData(t, body)
}

func mcpCLIResultText(t *testing.T, data map[string]any) string {
	t.Helper()
	result := data["result"].(map[string]any)
	content := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content: %+v", result)
	}
	first := content[0].(map[string]any)
	if first["type"] != "text" {
		t.Fatalf("expected text content: %+v", first)
	}
	return first["text"].(string)
}

func TestMCPCLIListAndPaths(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	status, body := mcpCLIRequest(t, s.base+"/mcp", s.token, "tools/list", nil)
	if status != 200 {
		t.Fatalf("status %d body %s", status, body)
	}
	data := mcpCLIData(t, body)
	tools := data["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "wackypub" {
		t.Fatalf("expected exactly one wackypub tool: %+v", tools)
	}
	status, _ = mcpCLIRequest(t, s.base+"/mcp/_all_", s.token, "tools/list", nil)
	if status != 200 {
		t.Fatalf("_all_ status %d", status)
	}
	status, body = mcpCLIRequest(t, s.base+"/mcp/"+s.agentID, s.token, "tools/list", nil)
	if status != 200 {
		t.Fatalf("scoped path status %d body %s", status, body)
	}
	data = mcpCLIData(t, body)
	description := data["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)["description"].(string)
	for _, want := range []string{"args", "stdin", "wait_seconds", "run", s.agentID, "scratchpad"} {
		if !strings.Contains(description, want) {
			t.Fatalf("scoped description missing %q: %s", want, description)
		}
	}
	for _, path := range []string{"/mcp/,", "/mcp/a/b", "/mcp/.."} {
		status, _ = mcpCLIRequest(t, s.base+path, s.token, "tools/list", nil)
		if status != 404 {
			t.Fatalf("malformed address %s returned %d", path, status)
		}
	}
}

func TestMCPCLIRunResultAndGuards(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	status, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{"args": []string{"agent", "context", s.agentID}})
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["exit_code"].(float64) != 0 {
		t.Fatalf("exit code = %+v", result["exit_code"])
	}
	direct := exec.Command(s.bin, "agent", "context", s.agentID)
	direct.Dir = s.wsDir
	out, err := direct.Output()
	if err != nil {
		t.Fatal(err)
	}
	if result["stdout"] != string(out) {
		t.Fatalf("stdout differs from direct command")
	}

	status, data = mcpCLICall(t, s, "/mcp/_all_", map[string]any{"args": []string{"--badflag"}})
	if status != 200 {
		t.Fatalf("failing command status %d", status)
	}
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["exit_code"].(float64) == 0 || result["stderr"] == "" {
		t.Fatalf("failing command result = %+v", result)
	}

	for _, args := range [][]string{{"tcp-serve"}, {"stdio-serve"}, {"tcp-bridge"}, {"agent", "repl"}, {"agent", "watch"}, {"--ws"}, {"--ws=x"}, {"--remote"}} {
		_, data = mcpCLICall(t, s, "/mcp/_all_", map[string]any{"args": args})
		text := mcpCLIResultText(t, data)
		if !strings.Contains(text, "refusing") {
			t.Fatalf("guard did not refuse %v: %s", args, text)
		}
	}
}

func TestMCPCLILongTurnAndDisconnect(t *testing.T) {
	s := startMCPCLIServer(t, "delayed-answer", 3*time.Second)
	status, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{
		"args": []string{"agent", "prompt", s.agentID}, "stdin": "hello", "wait_seconds": 1,
	})
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["running"] != true || result["run"] == "" {
		t.Fatalf("expected running result: %+v", result)
	}
	runID := result["run"].(string)

	// Start a second wait and cancel the HTTP request; the command must survive.
	reqBody, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
		"name": "wackypub", "arguments": map[string]any{"run": runID, "wait_seconds": 1},
	}})
	req, _ := http.NewRequest(http.MethodPost, s.base+"/mcp/_all_", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+s.token)
	ctx, cancel := context.WithCancel(context.Background())
	req = req.WithContext(ctx)
	client := &http.Client{}
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, _ = client.Do(req)

	status, data = mcpCLICall(t, s, "/mcp/_all_", map[string]any{"run": runID, "wait_seconds": 10})
	if status != 200 {
		t.Fatalf("final status %d", status)
	}
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["running"] != false || !strings.Contains(result["stdout"].(string), "delayed-answer") {
		t.Fatalf("final result = %+v", result)
	}
}

func TestMCPCLIImageResult(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	img := image.NewRGBA(image.Rect(0, 0, 2000, 1000))
	for y := 0; y < 1000; y++ {
		for x := 0; x < 2000; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	entry, err := adkAgent.CreateBinaryScratchpad(filepath.Join(s.wsDir, s.agentID), buf.Bytes(), "test", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	status, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{
		"args": []string{"agent", "scratchpad", "read-data", s.agentID, entry.ID},
	})
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	result := data["result"].(map[string]any)
	content := result["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["type"] != "image" {
		t.Fatalf("expected image content: %+v", content)
	}
	imageContent := content[0].(map[string]any)
	decoded, err := base64.StdEncoding.DecodeString(imageContent["data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) > mcpCLIImageMaxBytes {
		t.Fatalf("image too large: %d", len(decoded))
	}
}

func TestMCPCLIEnvAndGuardUnit(t *testing.T) {
	t.Setenv("WACKYPUB_SERVE_TOKEN", "secret")
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "7")
	t.Setenv("WACKYPUB_CALL_CHAIN", "chain")
	t.Setenv("KEEP_ME", "yes")
	env := mcpCLIEnv()
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "WACKYPUB_SERVE_") || strings.Contains(joined, "WACKYPUB_BRIDGE_") || strings.Contains(joined, "WACKYPUB_CALL_CHAIN") {
		t.Fatalf("server settings leaked: %s", joined)
	}
	if !strings.Contains(joined, "KEEP_ME=yes") {
		t.Fatalf("ordinary env missing")
	}
	for _, args := range [][]string{{"tcp-serve"}, {"stdio-serve"}, {"tcp-bridge"}, {"agent", "repl"}, {"--ws"}, {"--ws=x"}, {"--remote"}} {
		if err := mcpCLIGuard(args); err == nil {
			t.Errorf("guard accepted %v", args)
		}
	}
	if err := mcpCLIGuard([]string{"agent", "context", "dranbo"}); err != nil {
		t.Errorf("guard refused normal command: %v", err)
	}
}

func TestMCPCLITimeoutUnit(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := newMCPCLIRunner(dir)
	runner.binary = script
	runner.maxRunAge = 100 * time.Millisecond
	run, err := runner.start([]string{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if !isDone(run) {
		t.Fatal("command was not stopped by the age limit")
	}
	result := runner.result(run, false)
	if !result.TimedOut {
		t.Fatalf("timeout not reported: %+v", result)
	}
	runner.Shutdown()
}

func TestMCPCLIAddMediaAndLargeOutput(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	status, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{
		"args": []string{"agent", "add-media", s.agentID}, "stdin_base64": base64.StdEncoding.EncodeToString(buf.Bytes()),
	})
	if status != 200 {
		t.Fatalf("add-media status %d", status)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["exit_code"].(float64) != 0 {
		t.Fatalf("add-media failed: %+v", result)
	}

	largeEntry, err := adkAgent.CreateScratchpad(filepath.Join(s.wsDir, s.agentID), strings.Repeat("x", 300*1024), "test", true)
	if err != nil {
		t.Fatal(err)
	}
	_, data = mcpCLICall(t, s, "/mcp/_all_", map[string]any{"args": []string{"agent", "scratchpad", "read-data", s.agentID, largeEntry.ID}})
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["stdout_truncated"] != true || len(result["stdout"].(string)) > mcpCLIStreamCap {
		t.Fatalf("large output not capped: %+v", result)
	}
}

func TestMCPCLILiteralArgumentAndTokenRedaction(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	special := "literal;$(touch /tmp/nope)\"'"
	_, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{
		"args": []string{"agent", "scratchpad", "create", s.agentID, special},
	})
	var createdResult map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &createdResult); err != nil {
		t.Fatal(err)
	}
	created := createdResult["stdout"].(string)
	start := strings.Index(created, "\"")
	if start < 0 {
		t.Fatalf("no id in %q", created)
	}
	end := strings.Index(created[start+1:], "\"")
	if end < 0 {
		t.Fatalf("no id in %q", created)
	}
	id := created[start+1 : start+1+end]
	direct := exec.Command(s.bin, "agent", "scratchpad", "read", s.agentID, id)
	direct.Dir = s.wsDir
	out, err := direct.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSuffix(string(out), "\n") != special {
		t.Fatalf("literal argument changed: %q", out)
	}

	_, data = mcpCLICall(t, s, "/mcp/_all_", map[string]any{"args": []string{s.token}})
	text := mcpCLIResultText(t, data)
	if strings.Contains(text, s.token) {
		t.Fatalf("token appeared in result: %s", text)
	}
	if strings.Contains(s.log.String(), s.token) {
		t.Fatalf("token appeared in server log: %s", s.log.String())
	}
}

func TestMCPCLIShutdownPrompt(t *testing.T) {
	s := startMCPCLIServer(t, "delayed-answer", 2*time.Second)
	go func() {
		_, _ = mcpCLICall(t, s, "/mcp/_all_", map[string]any{
			"args": []string{"agent", "prompt", s.agentID}, "stdin": "hello", "wait_seconds": 80,
		})
	}()
	time.Sleep(300 * time.Millisecond)
	children, _ := exec.Command("pgrep", "-P", strconv.Itoa(s.cmd.Process.Pid)).Output()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("server shutdown was held up by a waiting call")
	}
	for _, pid := range strings.Fields(string(children)) {
		if n, err := strconv.Atoi(pid); err == nil {
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	}
}

func TestMCPCLIConcurrentLimitUnit(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := newMCPCLIRunner(dir)
	runner.binary = script
	for i := 0; i < mcpCLIMaxConcurrent; i++ {
		if _, err := runner.start(nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runner.start(nil, nil); err == nil {
		t.Fatal("expected the concurrency limit to refuse another command")
	}
	runner.Shutdown()
}

func TestMCPCLIFinishRetentionUnit(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := newMCPCLIRunner(dir)
	runner.binary = script
	runner.finishedTTL = 1500 * time.Millisecond
	first, err := runner.start(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	<-first.done
	if _, err := runner.start(nil, nil); err != nil {
		t.Fatal(err)
	}
	if runner.get(first.id) == nil {
		t.Fatal("finished run was pruned from its start time instead of finish time")
	}
	time.Sleep(1600 * time.Millisecond)
	if _, err := runner.start(nil, nil); err != nil {
		t.Fatal(err)
	}
	if runner.get(first.id) != nil {
		t.Fatal("finished run was not pruned after the retention hour")
	}
	runner.Shutdown()
}

func TestMCPCLIGracefulStopUnit(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-cli")
	scriptText := "#!/bin/sh" + "\n" + "trap 'sleep 1; exit 0' TERM" + "\n" + "while :; do sleep 1; done" + "\n"
	if err := os.WriteFile(script, []byte(scriptText), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := newMCPCLIRunner(dir)
	runner.binary = script
	run, err := runner.start(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	run.kill()
	select {
	case <-run.done:
	case <-time.After(3 * time.Second):
		t.Fatal("command did not finish after SIGTERM")
	}
	if run.cmd.ProcessState.ExitCode() != 0 {
		t.Fatalf("command was killed instead of finishing gracefully: %d", run.cmd.ProcessState.ExitCode())
	}
	runner.Shutdown()
}

func TestMCPCLIWaitDelayUnit(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n(sleep 2) &\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := newMCPCLIRunner(dir)
	runner.binary = script
	runner.waitDelay = 100 * time.Millisecond
	run, err := runner.start(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("WaitDelay did not bound waiting for a background child")
	}
	runner.Shutdown()
}

func TestMCPCLICutUTF8Unit(t *testing.T) {
	data := []byte{0xff, 'a', 'b', 0xf0, 0x9f, 0x98, 0x80}
	if got := mcpCLICutUTF8(data, 6); got != 3 {
		t.Fatalf("cut = %d, want 3", got)
	}
	complete := []byte{0xff, 'a', 0xf0, 0x9f, 0x98, 0x80}
	if got := mcpCLICutUTF8(complete, len(complete)); got != len(complete) {
		t.Fatalf("complete rune was cut: %d", got)
	}
}

func TestMCPCLIReadSessionLast(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	agentDir := filepath.Join(s.wsDir, s.agentID)
	for i := 0; i < 5; i++ {
		if _, err := adkAgent.AppendSessionContent(agentDir, genai.NewContentFromText(fmt.Sprintf("turn-%d", i), "user")); err != nil {
			t.Fatal(err)
		}
	}
	_, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{
		"args": []string{"agent", "read-session", s.agentID, "--last", "2"},
	})
	var result map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(result["stdout"].(string)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected two turns, got %d: %s", len(lines), result["stdout"])
	}
	for i, line := range lines {
		var turn map[string]any
		if err := json.Unmarshal([]byte(line), &turn); err != nil {
			t.Fatal(err)
		}
		if turn["seq"].(float64) != float64(i+4) {
			t.Fatalf("unexpected turn seq: %+v", turn)
		}
	}
}

func cloneMCPAgent(t *testing.T, wsDir, src, dst string) {
	t.Helper()
	srcDir := filepath.Join(wsDir, src)
	dstDir := filepath.Join(wsDir, dst)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"AGENTS.md", "runtime.json"} {
		data, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dstDir, adkAgent.AllowedAgentsFile), []byte(dst+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMCPCLIScope(t *testing.T) {
	s := startMCPCLIServer(t, "answer", 0)
	cloneMCPAgent(t, s.wsDir, s.agentID, "archon")
	scopePath := "/mcp/" + s.agentID

	_, data := mcpCLICall(t, s, scopePath, map[string]any{"args": []string{"agent", "prompt", s.agentID}, "stdin": "hello"})
	var result map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	if result["exit_code"].(float64) != 0 {
		t.Fatalf("scoped prompt failed: %+v", result)
	}

	_, data = mcpCLICall(t, s, scopePath, map[string]any{"args": []string{"agent", "read-session", s.agentID}})
	if strings.Contains(mcpCLIResultText(t, data), "scoped address") {
		t.Fatal("read-session was refused on its own scope")
	}
	_, data = mcpCLICall(t, s, scopePath, map[string]any{"args": []string{"agent", "cancel", s.agentID}})
	if strings.Contains(mcpCLIResultText(t, data), "scoped address") {
		t.Fatal("cancel was refused on its own scope")
	}
	_, data = mcpCLICall(t, s, scopePath, map[string]any{"args": []string{"agent", "scratchpad", "create", s.agentID, "hello"}})
	if strings.Contains(mcpCLIResultText(t, data), "scoped address") {
		t.Fatal("scratchpad create was refused on its own scope")
	}

	_, data = mcpCLICall(t, s, scopePath, map[string]any{"args": []string{"agent", "prompt", "archon"}, "stdin": "hello"})
	if !strings.Contains(mcpCLIResultText(t, data), "not in scoped address") {
		t.Fatal("archon was not refused on the single-agent scope")
	}

	combinedPath := "/mcp/" + s.agentID + ",archon"
	for _, agent := range []string{s.agentID, "archon"} {
		_, data = mcpCLICall(t, s, combinedPath, map[string]any{"args": []string{"agent", "prompt", agent}, "stdin": "hello"})
		if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
			t.Fatal(err)
		}
		if result["exit_code"].(float64) != 0 {
			t.Fatalf("combined scope prompt for %s failed: %+v", agent, result)
		}
	}
	_, data = mcpCLICall(t, s, combinedPath, map[string]any{"args": []string{"agent", "prompt", "other"}, "stdin": "hello"})
	if !strings.Contains(mcpCLIResultText(t, data), "not in scoped address") {
		t.Fatal("third agent was not refused on the combined scope")
	}

	for _, args := range [][]string{
		{"agent", "compact", s.agentID},
		{"agent", "spawn", s.agentID},
		{"agent", "delete", s.agentID},
		{"agent", "scratchpad", "delete", s.agentID, "x"},
		{"workspace"},
		{"agent", "prompt"},
		{"agent", "prompt", "--async", "archon", "hi"},
	} {
		_, data = mcpCLICall(t, s, scopePath, map[string]any{"args": args})
		text := mcpCLIResultText(t, data)
		if !strings.Contains(text, "scoped address") && !strings.Contains(text, "not in scoped address") {
			t.Fatalf("scoped guard did not refuse %v: %s", args, text)
		}
	}
}

func TestMCPCLIScopeRunIDs(t *testing.T) {
	s := startMCPCLIServer(t, "delayed-answer", 3*time.Second)
	scopePath := "/mcp/" + s.agentID
	_, data := mcpCLICall(t, s, "/mcp/_all_", map[string]any{
		"args": []string{"agent", "prompt", s.agentID}, "stdin": "hello", "wait_seconds": 1,
	})
	var result map[string]any
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	allRun := result["run"].(string)
	_, data = mcpCLICall(t, s, scopePath, map[string]any{"run": allRun, "wait_seconds": 1})
	if !strings.Contains(mcpCLIResultText(t, data), "different MCP address") {
		t.Fatal("scoped address resumed an all-address run")
	}

	_, data = mcpCLICall(t, s, scopePath, map[string]any{
		"args": []string{"agent", "prompt", s.agentID}, "stdin": "hello", "wait_seconds": 1,
	})
	if err := json.Unmarshal([]byte(mcpCLIResultText(t, data)), &result); err != nil {
		t.Fatal(err)
	}
	scopedRun := result["run"].(string)
	_, data = mcpCLICall(t, s, "/mcp/_all_", map[string]any{"run": scopedRun, "wait_seconds": 1})
	if !strings.Contains(mcpCLIResultText(t, data), "different MCP address") {
		t.Fatal("all address resumed a scoped run")
	}
	mcpCLICall(t, s, "/mcp/_all_", map[string]any{"run": allRun, "wait_seconds": 10})
	mcpCLICall(t, s, scopePath, map[string]any{"run": scopedRun, "wait_seconds": 10})
}
