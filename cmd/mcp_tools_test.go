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
	mu          sync.Mutex
	calls       []string
	release     chan struct{}
	lockRelease chan struct{}
	started     chan string
	onStart     func(agentID, text string)
	onEnd       func(agentID, text string)
	holdLock    bool  // block without landing, simulating waiting for the lock
	failErr     error // return this error after landing
}

func newFakeGenerate() *fakeGenerate {
	return &fakeGenerate{release: make(chan struct{}), lockRelease: make(chan struct{}), started: make(chan string, 16)}
}

func (f *fakeGenerate) generate(ctx context.Context, agentID, text string, seq int64, onLanded func()) error {
	f.mu.Lock()
	f.calls = append(f.calls, text)
	f.mu.Unlock()
	if f.holdLock {
		// Waiting for the lock: no landed turn yet.
		f.started <- text
		select {
		case <-f.lockRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	onLanded()
	if f.onStart != nil {
		f.onStart(agentID, text)
	}
	f.started <- text
	if f.failErr != nil {
		// A failed turn releases the lock, like the real one.
		if f.onEnd != nil {
			f.onEnd(agentID, text)
		}
		return f.failErr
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

func appendUserTurn(t *testing.T, ws, agentID, text string) {
	t.Helper()
	_, _, err := adkAgent.AppendSessionContentGetSeq(filepath.Join(ws, agentID), &genai.Content{
		Role:  "user",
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
	if ack.State != "queued" {
		t.Fatalf("expected queued ack, got %s", ack.State)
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
	if first.State != "queued" {
		t.Fatalf("first: expected queued ack, got %s", first.State)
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
	// A multi-megabyte session: four 800 KiB turns. The newest turn is cut to
	// the cap and paged within; earlier turns are reported as omitted.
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
	if len(out.Turns) != 1 || out.Turns[0].Seq != 4 {
		t.Fatalf("no-arg read should return only the newest turn (seq 4), got %v", out.Turns)
	}
	if out.Omitted != 3 {
		t.Errorf("expected omitted=3, got %d", out.Omitted)
	}
	if out.Turns[0].Next == nil || out.Turns[0].Next.Seq != 4 || out.Turns[0].Next.Offset == 0 {
		t.Fatalf("newest turn should carry Next for within-turn paging, got %+v", out.Turns[0].Next)
	}
	payload, _ := json.Marshal(out.Turns)
	if len(payload) > mcpReadSessionCap {
		t.Errorf("turns payload %d bytes exceeds cap %d", len(payload), mcpReadSessionCap)
	}

	// Page within the turn until exhausted; concatenation equals the original.
	var assembled strings.Builder
	offset := 0
	for {
		page := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "turn_seq": 4, "offset": offset})
		if len(page.Turns) != 1 || page.Turns[0].Seq != 4 {
			t.Fatalf("within-turn page should hold seq 4, got %v", page.Turns)
		}
		for _, p := range page.Turns[0].Parts {
			if p.Type == "text" {
				assembled.WriteString(p.Text)
			}
		}
		if page.Turns[0].Next == nil {
			break
		}
		offset = page.Turns[0].Next.Offset
	}
	if assembled.String() != strings.Repeat("x", 800*1024) {
		t.Errorf("paged text does not reassemble to the original (got %d bytes)", assembled.Len())
	}

	// last_turns=2: newest two considered, only the newest fits (cut).
	last := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "last_turns": 2})
	if len(last.Turns) != 1 || last.Turns[0].Seq != 4 {
		t.Errorf("last_turns=2 should keep only the newest turn (seq 4), got %v", last.Turns)
	}
	if last.Omitted != 1 {
		t.Errorf("last_turns=2 should report omitted=1, got %d", last.Omitted)
	}

	// Forward paging: after_seq=1 returns turn 1, cut with Next.
	fwd := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": 1})
	if len(fwd.Turns) != 1 || fwd.Turns[0].Seq != 2 {
		t.Errorf("after_seq=1 should return seq 2, got %v", fwd.Turns)
	}
	if fwd.Turns[0].Next == nil {
		t.Errorf("forward page turn should carry Next, got %+v", fwd.Turns[0])
	}
}

func TestMCPReadSessionWaitReturnsEarly(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	fake.onStart = func(agentID, text string) {
		writeLock(t, ws, agentID)
		appendUserTurn(t, ws, agentID, text)
	}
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

// The end of a reply over the cap is reachable by paging within the turn.
func TestMCPWithinTurnPagingEndMarker(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	close(fake.release)
	full := strings.Repeat("a", 40000) + "END-MARKER"
	line := map[string]any{"role": "model", "parts": []map[string]any{{"text": full}}, "seq": 1}
	data, _ := json.Marshal(line)
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.jsonl"), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo"})
	if len(out.Turns) != 1 || out.Turns[0].Next == nil {
		t.Fatalf("expected one cut turn with Next, got %+v", out)
	}
	page := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "turn_seq": 1, "offset": out.Turns[0].Next.Offset})
	if len(page.Turns) != 1 || page.Turns[0].Next != nil {
		t.Fatalf("final page should complete the turn, got %+v", page)
	}
	var tail string
	for _, p := range page.Turns[0].Parts {
		if p.Type == "text" {
			tail = p.Text
		}
	}
	if !strings.HasSuffix(tail, "END-MARKER") {
		t.Errorf("final page should end with END-MARKER, got %q", tail)
	}
}

func TestMCPNoArgReadReturnsNewest(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	close(fake.release)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := 1; i <= 5; i++ {
		line := map[string]any{"role": "model", "parts": []map[string]any{{"text": fmt.Sprintf("turn-%d", i)}}, "seq": i}
		if err := enc.Encode(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo"})
	if len(out.Turns) != 5 || out.Turns[len(out.Turns)-1].Seq != 5 {
		t.Fatalf("no-arg read should return all five turns, newest last, got %v", out.Turns)
	}
	last := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "last_turns": 2})
	if len(last.Turns) != 2 || last.Turns[0].Seq != 4 || last.Turns[1].Seq != 5 {
		t.Errorf("last_turns=2 should return seqs 4 and 5, got %v", last.Turns)
	}
}

// Cancel must not kill a message still waiting for the lock: with no landed
// turn, cancel_turn reports target none and the waiting message survives.
func TestMCPCancelWhileLockHeld(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, _ := mcpToolsServer(t, fake)
	client := srv.Client()

	first := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "first"})
	<-fake.started // landed, running
	close(fake.release)
	waitForState(t, mount, "dranbo", first.ID, mcpStateFinished, 5*time.Second)

	fake.holdLock = true
	second := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "second"})
	<-fake.started // worker picked it up, waiting for the lock (no landed turn)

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
		Target   string `json:"target"`
	}
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatal(err)
	}
	if res.Canceled || res.Target != "none" {
		t.Errorf("cancel while lock-held should report canceled=false target=none, got %s", text)
	}
	if got := messageState(t, mount, "dranbo", second.ID); got != mcpStateQueued {
		t.Errorf("waiting message should still be queued, got %s", got)
	}
	close(fake.lockRelease) // lands, then release is already closed
	waitForState(t, mount, "dranbo", second.ID, mcpStateFinished, 5*time.Second)
}

// A waiting reader on a large, unchanged session must not re-parse it: the
// wait stats the file and skips ReadSession while nothing changes.
func TestMCPWaitDoesNotReparseUnchangedSession(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, ws := mcpToolsServer(t, fake)
	// A large session file (3 x 200 KiB turns).
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := 1; i <= 3; i++ {
		line := map[string]any{"role": "model", "parts": []map[string]any{{"text": strings.Repeat("y", 200*1024)}}, "seq": i}
		if err := enc.Encode(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLock(t, ws, "dranbo") // agent stays busy; nothing ever lands
	client := srv.Client()
	start := time.Now()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": 3, "wait_seconds": 1})
	elapsed := time.Since(start)
	if mount.waitReadCount() != 0 {
		t.Errorf("wait re-parsed the unchanged session %d times", mount.waitReadCount())
	}
	if elapsed < 900*time.Millisecond {
		t.Errorf("wait returned after %v, expected to run the deadline", elapsed)
	}
	if !out.Busy {
		t.Errorf("agent should still be busy, got %+v", out)
	}
}

// A message that has already failed ends the wait at once.
func TestMCPFailedMessageEndsWait(t *testing.T) {
	fake := newFakeGenerate()
	fake.failErr = fmt.Errorf("model exploded")
	_, srv, _, ws := mcpToolsServer(t, fake)
	fake.onEnd = func(agentID, text string) { removeLock(t, ws, agentID) }
	client := srv.Client()
	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "boom"})
	start := time.Now()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": ack.Seq, "wait_seconds": 30})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("wait ran %v after the message failed, expected early return", elapsed)
	}
	found := false
	for _, m := range out.Messages {
		if m.ID == ack.ID && m.State == "failed" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected the failed message in the response, got %+v", out.Messages)
	}
}

// A newline-heavy turn must still be cut into the cap: JSON escaping
// inflates the cut, so fitTurns shrinks it until it marshals under the cap.
func TestFitTurnsNewlineHeavy(t *testing.T) {
	turns := []readSessionTurn{
		{Seq: 3, Role: "user", Parts: []readSessionPart{{Type: "text", Text: "LONG please"}}},
		{Seq: 4, Role: "model", Parts: []readSessionPart{{Type: "text", Text: strings.Repeat("long-reply-line\n", 3200) + "END-MARKER"}}},
	}
	kept, truncated, next, _ := fitTurns(turns, false)
	if len(kept) != 2 || kept[1].Seq != 4 {
		t.Fatalf("expected both turns kept, got %d", len(kept))
	}
	if !truncated || kept[1].Next == nil || kept[1].Next.Seq != 4 {
		t.Fatalf("second turn should be cut with Next, got %+v", kept[1])
	}
	if next != 4 {
		t.Errorf("expected next_after_seq 4, got %d", next)
	}
	payload, _ := json.Marshal(kept)
	if len(payload) > mcpReadSessionCap {
		t.Errorf("kept payload %d bytes exceeds cap %d", len(payload), mcpReadSessionCap)
	}
}

// A follow-up wait from the user turn's seq returns once the reply lands:
// the user turn already landed, so only one new turn is expected.
func TestMCPWaitFromUserTurnSeq(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	fake.onStart = func(agentID, text string) {
		writeLock(t, ws, agentID)
		appendUserTurn(t, ws, agentID, text)
	}
	fake.onEnd = func(agentID, text string) {
		appendModelTurn(t, ws, agentID, "reply: "+text)
		removeLock(t, ws, agentID)
	}
	client := srv.Client()
	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "hello"})
	<-fake.started
	first := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": ack.Seq})
	if len(first.Turns) != 1 || first.Turns[0].Role != "user" {
		t.Fatalf("first read should see only the user turn, got %v", first.Turns)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(fake.release)
	}()
	start := time.Now()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": first.Turns[0].Seq, "wait_seconds": 15})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("wait from user turn seq ran %v, expected early return", elapsed)
	}
	if len(out.Turns) == 0 || out.Turns[len(out.Turns)-1].Role != "model" {
		t.Fatalf("expected the model reply after the wait, got %v", out.Turns)
	}
}

// A turn with many large tool results is shrunk, not dropped, and forward
// paging reaches the end of the session.
func TestMCPForwardPagingOversizedToolResultTurn(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	close(fake.release)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	_ = enc.Encode(map[string]any{"role": "user", "parts": []map[string]any{{"text": "go"}}, "seq": 1})
	big := "x"
	for i := 0; i < 9000; i++ {
		big += "y"
	}
	var parts []map[string]any
	for i := 0; i < 10; i++ {
		parts = append(parts, map[string]any{"functionResponse": map[string]any{
			"name": "big_tool", "response": map[string]any{"output": big},
		}})
	}
	_ = enc.Encode(map[string]any{"role": "model", "parts": parts, "seq": 2})
	_ = enc.Encode(map[string]any{"role": "model", "parts": []map[string]any{{"text": "final answer"}}, "seq": 3})
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": 1})
	if len(out.Turns) != 1 || out.Turns[0].Seq != 2 {
		t.Fatalf("expected the oversized turn 2, got %v", out.Turns)
	}
	if len(out.Turns[0].Parts) != 10 {
		t.Fatalf("expected 10 tool result parts, got %d", len(out.Turns[0].Parts))
	}
	for _, p := range out.Turns[0].Parts {
		if p.Type != "tool_result" || p.Name != "big_tool" || !p.Truncated || p.FullBytes <= 256 {
			t.Errorf("tool part should keep name + full size, got %+v", p)
		}
		if len(p.Text) > 256 {
			t.Errorf("tool result not shrunk: %d bytes", len(p.Text))
		}
	}
	if !out.Truncated || out.NextAfterSeq != 2 {
		t.Errorf("expected truncated with next_after_seq 2, got truncated=%v next=%d", out.Truncated, out.NextAfterSeq)
	}
	next := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": out.NextAfterSeq})
	if len(next.Turns) != 1 || next.Turns[0].Seq != 3 {
		t.Errorf("paging forward should reach turn 3, got %v", next.Turns)
	}
	// turns is always an array, never null.
	empty := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "after_seq": 99})
	if empty.Turns == nil {
		t.Errorf("empty read should return turns as [], got null")
	}
}

func TestMCPOmittedCountsExact(t *testing.T) {
	fake := newFakeGenerate()
	_, srv, _, ws := mcpToolsServer(t, fake)
	close(fake.release)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := 1; i <= 5; i++ {
		_ = enc.Encode(map[string]any{"role": "model", "parts": []map[string]any{{"text": strings.Repeat("z", 9000)}}, "seq": i})
	}
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	out := readSessionTool(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo"})
	if len(out.Turns) != 4 {
		t.Fatalf("expected newest 4 turns (3 full + 1 cut), got %d", len(out.Turns))
	}
	if out.Turns[0].Seq != 2 || out.Turns[3].Seq != 5 {
		t.Errorf("expected seqs 2-5, got %v", out.Turns)
	}
	if out.Omitted != 1 {
		t.Errorf("expected omitted=1, got %d", out.Omitted)
	}
	if out.Turns[0].Next == nil {
		t.Errorf("oldest kept turn should be cut with Next, got %+v", out.Turns[0])
	}
}

// A message reads started while the model is still running: started means
// the user turn was written, not that the first chunk arrived.
func TestMCPSlowModelCallReadsStarted(t *testing.T) {
	fake := newFakeGenerate()
	mount, srv, _, _ := mcpToolsServer(t, fake)
	client := srv.Client()
	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "slow"})
	<-fake.started // landed (user turn written), blocked on release
	if got := messageState(t, mount, "dranbo", ack.ID); got != mcpStateStarted {
		t.Fatalf("expected started during the model call, got %s", got)
	}
	close(fake.release)
	waitForState(t, mount, "dranbo", ack.ID, mcpStateFinished, 5*time.Second)
}

// Another caller's turns landing while our message waits for the lock must not
// mark it started or make cancel_turn target it.
func TestMCPCancelIgnoresOtherCallersTurns(t *testing.T) {
	fake := newFakeGenerate()
	fake.holdLock = true
	mount, srv, _, ws := mcpToolsServer(t, fake)
	client := srv.Client()

	ack := sendMessage(t, client, srv.URL, "_all_", "mcp-secret", map[string]any{"agent": "dranbo", "text": "waiting"})
	<-fake.started // worker picked up the message, still waiting for the lock

	appendModelTurn(t, ws, "dranbo", "other caller tool call")
	appendModelTurn(t, ws, "dranbo", "other caller tool result")
	appendModelTurn(t, ws, "dranbo", "other caller model turn")
	if got := messageState(t, mount, "dranbo", ack.ID); got != mcpStateQueued {
		t.Fatalf("other caller's turns marked our message %s", got)
	}

	status, body := callTool(t, client, srv.URL, "_all_", "mcp-secret", "cancel_turn", map[string]any{"agent": "dranbo"}, 9)
	if status != 200 {
		t.Fatalf("cancel_turn status %d body %s", status, body)
	}
	var res struct {
		Canceled bool   `json:"canceled"`
		Target   string `json:"target"`
	}
	if err := json.Unmarshal([]byte(callToolResult(t, body)), &res); err != nil {
		t.Fatal(err)
	}
	if res.Canceled || res.Target != "none" {
		t.Fatalf("cancel targeted another caller's turn: %s", body)
	}
	if got := messageState(t, mount, "dranbo", ack.ID); got != mcpStateQueued {
		t.Fatalf("cancel killed the waiting message: %s", got)
	}

	close(fake.lockRelease)
	<-fake.started // our user turn landed now
	if got := messageState(t, mount, "dranbo", ack.ID); got != mcpStateStarted {
		t.Fatalf("message should be started after our turn lands, got %s", got)
	}
	close(fake.release)
	waitForState(t, mount, "dranbo", ack.ID, mcpStateFinished, 5*time.Second)
}
