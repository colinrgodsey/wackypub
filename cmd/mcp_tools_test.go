package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	"google.golang.org/genai"
)

// fakeGenerate blocks until released or its context is canceled, recording
// call order. It stands in for the SDK turn so tests can drive the runner
// without a model.
type fakeGenerate struct {
	mu      sync.Mutex
	calls   []string
	release chan struct{}
	started chan string
	onStart func(agentID, text string)
	onEnd   func(agentID, text string)
}

func newFakeGenerate() *fakeGenerate {
	return &fakeGenerate{release: make(chan struct{}), started: make(chan string, 16)}
}

func (f *fakeGenerate) generate(ctx context.Context, agentID, text string) error {
	f.mu.Lock()
	f.calls = append(f.calls, text)
	f.mu.Unlock()
	f.started <- text
	if f.onStart != nil {
		f.onStart(agentID, text)
	}
	select {
	case <-f.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if f.onEnd != nil {
		f.onEnd(agentID, text)
	}
	return nil
}

func (f *fakeGenerate) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func mcpToolsServer(t *testing.T, fake *fakeGenerate) (*mcpMount, *httptest.Server, *mcpLogBuffer, string) {
	t.Helper()
	ws := mcpTestWorkspace(t)
	// Per-agent SDK calls are authorized by walking up from the CWD; the
	// temp workspace is the agent directory tree, so chdir into it and mark
	// the root (production runs tcp-serve from the workspace root).
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	prevWs := adkAgent.ActiveWorkspaceDir()
	adkAgent.SetActiveWorkspaceDir(ws)
	t.Cleanup(func() { adkAgent.SetActiveWorkspaceDir(prevWs) })
	t.Chdir(ws)
	sdk := adkAgent.NewSDK(ws)
	holder := &tokensHolder{tk: mcpTestTokens}
	mount := newMCPMount(holder, sdk)
	if fake != nil {
		mount.runner.generate = fake.generate
	}
	logBuf := &mcpLogBuffer{}
	mount.logf = logBuf.logf
	mount.runner.logf = logBuf.logf
	mux := http.NewServeMux()
	mux.Handle(mcpPathPrefix, mount)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return mount, srv, logBuf, ws
}

func callTool(t *testing.T, client *http.Client, base, scope, token, name string, args any, id int) (int, []byte) {
	t.Helper()
	status, hdr, body := mcpRPC(t, client, base+mcpPathPrefix+scope, token, "tools/call", map[string]any{
		"name": name, "arguments": args,
	}, id)
	return status, mcpJSON(t, hdr, body)
}

// toolResultText parses a tools/call response. The go-sdk reports handler
// errors as IsError results, not JSON-RPC errors.
func toolResultText(t *testing.T, body []byte) (string, bool) {
	t.Helper()
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("unmarshal tool response: %v body %s", err, body)
	}
	if resp.Error != nil {
		t.Fatalf("tool returned JSON-RPC error: %s", resp.Error.Message)
	}
	if len(resp.Result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(resp.Result.Content))
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func callToolResult(t *testing.T, body []byte) string {
	t.Helper()
	text, isError := toolResultText(t, body)
	if isError {
		t.Fatalf("tool returned IsError: %s", text)
	}
	return text
}

func callToolError(t *testing.T, client *http.Client, base, scope, token, name string, args any, id int, wantSubstr string) {
	t.Helper()
	status, body := callTool(t, client, base, scope, token, name, args, id)
	if status != http.StatusOK {
		t.Fatalf("%s: expected 200 with IsError, got status %d body %s", name, status, body)
	}
	text, isError := toolResultText(t, body)
	if !isError {
		t.Fatalf("%s: expected IsError result, got %q", name, text)
	}
	if !strings.Contains(text, wantSubstr) {
		t.Fatalf("%s: expected error containing %q, got %q", name, wantSubstr, text)
	}
}

type sendAck struct {
	Agent string `json:"agent"`
	ID    int64  `json:"id"`
	Seq   int64  `json:"seq"`
	State string `json:"state"`
}

func sendMessage(t *testing.T, client *http.Client, base, scope, token string, args map[string]any) sendAck {
	t.Helper()
	status, body := callTool(t, client, base, scope, token, "send_message", args, 3)
	if status != http.StatusOK {
		t.Fatalf("send_message %s: status %d body %s", scope, status, body)
	}
	var ack sendAck
	if err := json.Unmarshal([]byte(callToolResult(t, body)), &ack); err != nil {
		t.Fatalf("send_message ack: %v", err)
	}
	return ack
}

func readSessionTool(t *testing.T, client *http.Client, base, scope, token string, args map[string]any) readSessionResult {
	t.Helper()
	status, body := callTool(t, client, base, scope, token, "read_session", args, 4)
	if status != http.StatusOK {
		t.Fatalf("read_session %s: status %d body %s", scope, status, body)
	}
	var out readSessionResult
	if err := json.Unmarshal([]byte(callToolResult(t, body)), &out); err != nil {
		t.Fatalf("read_session result: %v", err)
	}
	return out
}

func messageState(t *testing.T, mount *mcpMount, agentID string, id int64) mcpMessageState {
	t.Helper()
	for _, msg := range mount.runner.messages(agentID) {
		if msg.id == id {
			return msg.state
		}
	}
	t.Fatalf("message id=%d not tracked for %s", id, agentID)
	return ""
}

func waitForState(t *testing.T, mount *mcpMount, agentID string, id int64, want mcpMessageState, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, msg := range mount.runner.messages(agentID) {
			if msg.id == id && msg.state == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("message id=%d never reached state %s; messages %v", id, want, mount.runner.messages(agentID))
}

// appendModelTurn writes a model turn to the agent's session via the same
// append path the SDK uses.
func appendModelTurn(t *testing.T, ws, agentID, text string) {
	t.Helper()
	_, _, err := adkAgent.AppendSessionContentGetSeq(filepath.Join(ws, agentID), &genai.Content{
		Role:  "model",
		Parts: []*genai.Part{{Text: text}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func writeLock(t *testing.T, ws, agentID string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ws, agentID, "session.lock"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
}

func removeLock(t *testing.T, ws, agentID string) {
	t.Helper()
	if err := os.Remove(filepath.Join(ws, agentID, "session.lock")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestMCPSendDisconnectTurnStillFinishes(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, ws := mcpToolsServer(t, fake)
	fake.onEnd = func(agentID, text string) { appendModelTurn(t, ws, agentID, "reply: "+text) }

	// A dedicated client we can destroy mid-turn.
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Transport: transport}
	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "first"})
	if ack.State != "started" {
		t.Fatalf("expected started, got %s", ack.State)
	}
	if got := <-fake.started; got != "first" {
		t.Fatalf("fake started with %q", got)
	}
	// Destroy the client right after the ack; the turn must not be tied to it.
	client.CloseIdleConnections()
	transport.CloseIdleConnections()
	close(fake.release)
	waitForState(t, mount, "dranbo", ack.ID, mcpStateFinished, 5*time.Second)

	out := readSessionTool(t, srv.Client(), srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": ack.Seq})
	if len(out.Turns) != 1 || out.Turns[0].Role != "model" {
		t.Fatalf("expected the model reply after the disconnect, got %v", out.Turns)
	}
}

func TestMCPSendOrder(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, _ := mcpToolsServer(t, fake)
	client := srv.Client()

	first := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "first"})
	if first.State != "started" {
		t.Fatalf("first: expected started, got %s", first.State)
	}
	second := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "second"})
	if second.State != "queued" {
		t.Fatalf("second: expected queued, got %s", second.State)
	}
	if got := fake.order(); len(got) != 1 || got[0] != "first" {
		t.Fatalf("while blocked, only first should have started: %v", got)
	}
	close(fake.release)
	waitForState(t, mount, "dranbo", first.ID, mcpStateFinished, 5*time.Second)
	waitForState(t, mount, "dranbo", second.ID, mcpStateFinished, 5*time.Second)
	if got := fake.order(); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("turns did not run in order: %v", got)
	}
}

func TestMCPSendQueueBound(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, _ := mcpToolsServer(t, fake)
	client := srv.Client()
	// 1 started + 8 queued fill the bound; the 10th send is refused clearly.
	for i := 0; i < mcpQueueBound+1; i++ {
		sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": fmt.Sprintf("m%d", i)})
	}
	callToolError(t, client, srv.URL, "_all_", "mcp-secret", "send_message", map[string]any{"agent": "dranbo", "text": "overflow"}, 3, "queue is full")
	close(fake.release)
	waitForState(t, mount, "dranbo", 1, mcpStateFinished, 5*time.Second)
}

func TestMCPSendOutOfScopeAgent(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, _ := mcpToolsServer(t, fake)
	client := srv.Client()

	// Single-agent scope: naming another agent is refused.
	callToolError(t, client, srv.URL, "dranbo", "mcp-secret", "send_message", map[string]any{"agent": "archon", "text": "hi"}, 3, "not in this endpoint's scope")
	// Multi-agent scope: the argument is required.
	callToolError(t, client, srv.URL, "dranbo,archon", "mcp-secret", "send_message", map[string]any{"text": "hi"}, 3, "required")
	// Multi-agent scope: an unknown agent is refused.
	callToolError(t, client, srv.URL, "dranbo,archon", "mcp-secret", "read_session", map[string]any{"agent": "nope"}, 4, "not in this endpoint's scope")
	close(fake.release)
}

func TestMCPCancel(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, _ := mcpToolsServer(t, fake)
	client := srv.Client()

	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "long"})
	if got := <-fake.started; got != "long" {
		t.Fatalf("fake started with %q", got)
	}
	text := callToolResult(t, func() []byte {
		status, body := callTool(t, client, srv.URL, "_all_", "mcp-secret", "cancel_turn", map[string]any{"agent": "dranbo"}, 5)
		if status != http.StatusOK {
			t.Fatalf("cancel_turn: status %d body %s", status, body)
		}
		return body
	}())
	var res struct {
		Agent    string `json:"agent"`
		Canceled bool   `json:"canceled"`
	}
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Canceled {
		t.Errorf("expected canceled=true, got %s", text)
	}
	waitForState(t, mount, "dranbo", ack.ID, mcpStateFailed, 5*time.Second)
}

func TestMCPReadSessionCapAndPaging(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	close(fake.release)
	// A multi-megabyte session: four 800 KiB turns. Each turn truncates to
	// 8 KiB, so the first page holds three and pages to the fourth.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := 1; i <= 4; i++ {
		line := map[string]any{"role": "model", "parts": []map[string]any{{"text": strings.Repeat("x", 800*1024)}}, "seq": i}
		if err := enc.Encode(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	client := srv.Client()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo"})
	if !out.Truncated || out.NextAfterSeq == 0 {
		t.Fatalf("expected paging (truncated + next_after_seq), got %+v", out)
	}
	if len(out.Turns) != 3 || out.NextAfterSeq != 3 {
		t.Fatalf("first page should hold seqs 1-3 with next_after_seq 3, got %d turns next=%d", len(out.Turns), out.NextAfterSeq)
	}
	if !out.Turns[0].Truncated || out.Turns[0].FullBytes <= mcpTurnTextCap {
		t.Errorf("big turn should be shortened with its full size, got %+v", out.Turns[0])
	}
	if len(out.Turns[0].ContentJSON) > mcpTurnTextCap {
		t.Errorf("content_json not shortened: %d bytes", len(out.Turns[0].ContentJSON))
	}
	// The serialized turns payload stays under the hard cap.
	payload, _ := json.Marshal(out.Turns)
	if len(payload) > mcpReadSessionCap {
		t.Errorf("turns payload %d bytes exceeds cap %d", len(payload), mcpReadSessionCap)
	}
	// Page forward from the cursor.
	rest := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": out.NextAfterSeq})
	if len(rest.Turns) != 1 || rest.Turns[0].Seq != 4 {
		t.Fatalf("second page should hold seq 4 only, got %v", rest.Turns)
	}
	if rest.Truncated {
		t.Errorf("second page should not be truncated, got %+v", rest)
	}
	// last_turns bounds the count.
	last := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "last_turns": 1})
	if len(last.Turns) != 1 || last.Turns[0].Seq != 4 {
		t.Errorf("last_turns=1 should return seq 4 only, got %v", last.Turns)
	}
}

func TestMCPReadSessionWaitReturnsEarly(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	fake.onStart = func(agentID, text string) { writeLock(t, ws, agentID) }
	fake.onEnd = func(agentID, text string) {
		appendModelTurn(t, ws, agentID, "reply: "+text)
		removeLock(t, ws, agentID)
	}
	client := srv.Client()
	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "hello"})
	<-fake.started

	go func() {
		time.Sleep(200 * time.Millisecond)
		close(fake.release)
	}()
	start := time.Now()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": ack.Seq, "wait_seconds": 30})
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("wait returned after %v, expected early return", elapsed)
	}
	if len(out.Turns) == 0 || out.Turns[len(out.Turns)-1].Role != "model" {
		t.Fatalf("expected the model reply after the wait, got %v", out.Turns)
	}
	if out.Busy {
		t.Errorf("agent should be idle after the wait returns, got busy")
	}
}

func TestMCPShutdownDropsQueuedAndWakesWaiters(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, logBuf, _ := mcpToolsServer(t, fake)
	client := srv.Client()

	first := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "first"})
	second := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "second"})
	if second.State != "queued" {
		t.Fatalf("second should be queued, got %s", second.State)
	}

	// A waiting reader, blocked on the wait.
	type waitResult struct {
		out readSessionResult
		ms  time.Duration
	}
	waitDone := make(chan waitResult, 1)
	go func() {
		start := time.Now()
		out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": first.Seq, "wait_seconds": 30})
		waitDone <- waitResult{out: out, ms: time.Since(start)}
	}()
	time.Sleep(200 * time.Millisecond) // let the waiter settle into the poll

	shutdownDone := make(chan struct{})
	go func() {
		mount.Shutdown()
		close(shutdownDone)
	}()
	// The waiter must return at once, not after 30s.
	select {
	case wr := <-waitDone:
		if !wr.out.Interrupted {
			t.Errorf("waiting reader should report interrupted, got %+v", wr.out)
		}
		if wr.ms > 5*time.Second {
			t.Errorf("waiting reader took %v to return after shutdown", wr.ms)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting reader did not return after Shutdown")
	}
	// The queued message was dropped and logged; the running one drains.
	if got := messageState(t, mount, "dranbo", second.ID); got != mcpStateFailed {
		t.Errorf("queued message should be dropped, got state %s", got)
	}
	if !strings.Contains(logBuf.String(), "dropped queued message") {
		t.Errorf("drop not logged; log: %s", logBuf.String())
	}
	close(fake.release)
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after the running turn drained")
	}
	if got := messageState(t, mount, "dranbo", first.ID); got != mcpStateFinished {
		t.Errorf("running turn should drain to finished, got %s", got)
	}
	// New sends are refused after shutdown.
	callToolError(t, client, srv.URL, "_all_", "mcp-secret", "send_message", map[string]any{"agent": "dranbo", "text": "late"}, 3, "shutting down")
}
