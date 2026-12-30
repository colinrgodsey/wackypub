package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

// A turn must never start on a session already measured as full. The
// cold-start guard used to gate on the raw estimate alone, which
// under-reads provider-reported usage by up to 65%, so a session the
// provider had just reported at/over budget slipped through and the
// first generation call was rejected. These tests seed a small session
// whose estimate is well under the budget and drive the guard with a
// measured reading instead.
func setupMeasuredUsageWorld(t *testing.T, usage *LastUsageRecord, trackerTotal int32) (*FolderAgent, *int32, *httptest.Server) {
	t.Helper()
	wsDir := t.TempDir()
	agentID := "measured-usage-bot"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed creating agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	// A small session: calibrated estimate stays far under the budget (80
	// on a 100-token window), so only a measured reading can trip the guard.
	seedTurns := []*genai.Content{
		genai.NewContentFromText("hi", "user"),
		genai.NewContentFromText("hello back", "model"),
		genai.NewContentFromText("and now?", "user"),
	}
	if err := WriteSessionTurns(agentDir, seedTurns); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	if usage != nil {
		if err := WriteLastUsage(agentDir, usage); err != nil {
			t.Fatalf("WriteLastUsage failed: %v", err)
		}
	}

	var mu sync.Mutex
	var callCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		content := "Ready after measured-usage compaction."
		if c == 1 {
			content = "- Measured usage summary of prior history."
		}
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
		})
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, string(body))
	}))

	runtimeData, _ := json.Marshal(&RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100})
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	if trackerTotal > 0 && fa.UsageTracker != nil {
		fa.UsageTracker.LastTotalTokens = trackerTotal
	}
	return fa, &callCount, srv
}

func TestTurnStartMeasuredUsageCompactsBeforeFirstCall(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, &LastUsageRecord{TotalTokens: 90, Timestamp: time.Now()}, 0)
	defer srv.Close()
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "Ready after measured-usage compaction.") {
		t.Errorf("expected generation response, got: %q", resp)
	}
	if *callCount != 2 {
		t.Errorf("expected 2 calls (compaction before call 1, then generation), got: %d", *callCount)
	}
	mem, err := ReadMemoryFile(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadMemoryFile failed: %v", err)
	}
	if !strings.Contains(mem, "Measured usage summary of prior history.") {
		t.Errorf("expected MEMORY.md to contain the compaction summary, got: %q", mem)
	}
}

func TestTurnStartCompactedUsageRecordDoesNotCompact(t *testing.T) {
	// A record marked Compacted describes a session that no longer exists
	// on disk, so a high reading there must not trigger compaction.
	fa, callCount, srv := setupMeasuredUsageWorld(t, &LastUsageRecord{TotalTokens: 90, Timestamp: time.Now(), Compacted: true}, 0)
	defer srv.Close()
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if *callCount != 1 {
		t.Errorf("expected 1 call (no compaction on a compacted record), got: %d", *callCount)
	}
}

func TestTurnStartInMemoryTrackerUsageCompacts(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, nil, 90)
	defer srv.Close()
	// A realistic post-turn tracker: one call made, prompt and total both
	// recorded. The compaction that follows must start from a reset
	// tracker, or ModelCalls >= 2 would hijack its first model call.
	if fa.UsageTracker != nil {
		fa.UsageTracker.ModelCalls = 1
		fa.UsageTracker.LastPromptTokens = 90
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "Ready after measured-usage compaction.") {
		t.Errorf("expected generation response, got: %q", resp)
	}
	if *callCount != 2 {
		t.Errorf("expected 2 calls (compaction before call 1, then generation), got: %d", *callCount)
	}
}

func TestTurnStartPromptTokensOnlyFallbackCompacts(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, &LastUsageRecord{PromptTokens: 90, TotalTokens: 0, Timestamp: time.Now()}, 0)
	defer srv.Close()
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if *callCount != 2 {
		t.Errorf("expected 2 calls (compaction before call 1, then generation), got: %d", *callCount)
	}
}

func TestTurnStartMissingUsageRecordFallsBackToEstimate(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, nil, 0)
	defer srv.Close()
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if *callCount != 1 {
		t.Errorf("expected 1 call (small session, no measured reading), got: %d", *callCount)
	}
}

func TestTurnStartNewInputPushesSessionOverBudget(t *testing.T) {
	// The persisted reading is from the previous turn and below budget.
	// A large user turn appended since then must still trip the guard via
	// the calibrated estimate of the current session - the stale low
	// reading must not undercut it.
	fa, callCount, srv := setupMeasuredUsageWorld(t, &LastUsageRecord{TotalTokens: 10, Timestamp: time.Now()}, 0)
	defer srv.Close()
	turns, err := ReadSessionTurns(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns failed: %v", err)
	}
	turns = append(turns, genai.NewContentFromText(strings.Repeat("word ", 200), "user"))
	if err := WriteSessionTurns(fa.AgentDir, turns); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "Ready after measured-usage compaction.") {
		t.Errorf("expected generation response after compaction, got: %q", resp)
	}
	if *callCount != 2 {
		t.Errorf("expected 2 calls (compaction before call 1, then generation), got: %d", *callCount)
	}
}

// Two real turns on one FolderAgent. Turn 1 finishes over budget, so the
// post-turn check compacts. Turn 2 must generate directly: the compaction
// call's own usage must not be left in the tracker to trigger a spurious
// second compaction (and the tracker must be reset before any compaction
// call, or its call count hijacks the compaction itself).
func TestTwoTurnsPostTurnCompactionDoesNotDoubleCompact(t *testing.T) {
	wsDir := t.TempDir()
	agentID := "two-turn-bot"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed creating agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{
		genai.NewContentFromText("first question", "user"),
	}); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}

	var mu sync.Mutex
	var callCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		contents := map[int32]string{
			1: "Turn one answer.",
			2: "- Post-turn summary.",
			3: "Turn two answer.",
		}
		content, ok := contents[c]
		if !ok {
			content = "Unexpected extra call."
		}
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 85, "completion_tokens": 5, "total_tokens": 90},
		})
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, string(body))
	}))
	defer srv.Close()

	runtimeData, _ := json.Marshal(&RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100})
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}

	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if !strings.Contains(resp, "Turn one answer.") {
		t.Errorf("expected Turn 1 answer, got: %q", resp)
	}

	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns failed: %v", err)
	}
	turns = append(turns, genai.NewContentFromText("second question", "user"))
	if err := WriteSessionTurns(agentDir, turns); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	resp, err = fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if !strings.Contains(resp, "Turn two answer.") {
		t.Errorf("expected Turn 2 answer (no spurious compaction), got: %q", resp)
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	// Turn 2's own post-turn check compacts again (its usage is also 90),
	// which is the 4th call - expected. A double-compaction *before*
	// Turn 2 would have made call 3 the compaction and the response
	// check above would have failed.
	if count != 4 {
		t.Errorf("expected exactly 4 calls (turn 1, post-turn compaction, turn 2, post-turn compaction), got: %d", count)
	}
}

// Early stop: compactForContinuation resets the tracker before it compacts.
// If the caller disconnects during that compaction, the measurement that
// caused the early stop must already be on disk, or the next turn starts
// on the full session again. A fresh FolderAgent on the same folder must
// then compact before its first call.

// Early stop through the real GenerateTurn path: call 1 returns a tool
// call reporting 85 prompt tokens (over the 80 mid-turn stop), so
// compactForContinuation runs and its compaction call blocks. Cancelling
// there must still leave the 90-token reading on disk - persist happens
// before the tracker reset - and a fresh FolderAgent must compact before
// its first call.
func TestEarlyStopCompactionCancelledLeavesMeasurementOnDisk(t *testing.T) {
	wsDir := t.TempDir()
	agentID := "early-stop-bot"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed creating agent dir: %v", err)
	}
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("failed creating tools dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "test_tool.sh"), []byte("#!/bin/sh\necho 'done'\n"), 0755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{
		genai.NewContentFromText("run the tool", "user"),
	}); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}

	var mu sync.Mutex
	var callCount int32
	compactionStarted := make(chan struct{})
	releaseCompaction := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch c {
		case 1:
			body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"test_tool.sh","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":85,"completion_tokens":5,"total_tokens":90}}`, c)
			io.WriteString(w, body)
		case 2:
			close(compactionStarted)
			<-releaseCompaction
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "- Early stop summary."}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
			})
			io.WriteString(w, string(body))
		case 3:
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "- Fresh summary after kill."}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
			})
			io.WriteString(w, string(body))
		default:
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "Answer after the cancelled compaction."}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
			})
			io.WriteString(w, string(body))
		}
	}))
	defer srv.Close()

	runtimeData, _ := json.Marshal(&RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100})
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := fa.GenerateTurn(ctx)
		done <- err
	}()
	select {
	case <-compactionStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("early-stop compaction never started")
	}
	cancel()
	releaseCompaction <- struct{}{}
	<-done

	rec, err := ReadLastUsage(agentDir)
	if err != nil {
		t.Fatalf("ReadLastUsage failed: %v", err)
	}
	if rec == nil || rec.TotalTokens != 90 || rec.Compacted {
		t.Fatalf("expected the 90-token reading persisted before the reset, got %+v", rec)
	}

	// A fresh FolderAgent on the same folder must compact before call 1.
	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns failed: %v", err)
	}
	turns = append(turns, genai.NewContentFromText("hello again", "user"))
	if err := WriteSessionTurns(agentDir, turns); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	fa2, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent (fresh) failed: %v", err)
	}
	resp, err := fa2.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("fresh GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "Answer after the cancelled compaction.") {
		t.Errorf("expected generation answer, got: %q", resp)
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	if count != 4 {
		t.Errorf("expected 4 calls (tool call, cancelled compaction, fresh compaction, generation), got: %d", count)
	}
}

// A turn cancelled between two generation calls leaves its last measurement
// on disk via the turn-exit persist. Call 1 reports prompt 75 (below the
// 80 mid-turn stop) and total 90 (over the next-call budget), so no
// early-stop compaction fires; call 2 is a real generation call that blocks
// until cancelled. Only the exit persist can write the record, and a fresh
// FolderAgent must then compact before its first call.
func TestTurnCancelledBetweenCallsLeavesMeasurementOnDisk(t *testing.T) {
	wsDir := t.TempDir()
	agentID := "cancel-between-calls-bot"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed creating agent dir: %v", err)
	}
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("failed creating tools dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "test_tool.sh"), []byte("#!/bin/sh\necho 'done'\n"), 0755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{
		genai.NewContentFromText("run the tool", "user"),
	}); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}

	var mu sync.Mutex
	var callCount int32
	secondCallStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch c {
		case 1:
			body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"test_tool.sh","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":75,"completion_tokens":15,"total_tokens":90}}`, c)
			io.WriteString(w, body)
		case 2:
			close(secondCallStarted)
			<-releaseSecond
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "should not be reached"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
			})
			io.WriteString(w, string(body))
		case 3:
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "- Fresh summary after cancel."}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
			})
			io.WriteString(w, string(body))
		default:
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "Answer after cancel."}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40},
			})
			io.WriteString(w, string(body))
		}
	}))
	defer srv.Close()

	runtimeData, _ := json.Marshal(&RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100})
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := fa.GenerateTurn(ctx)
		done <- err
	}()
	select {
	case <-secondCallStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("second model call never started")
	}
	cancel()
	releaseSecond <- struct{}{}
	<-done

	mu.Lock()
	if callCount != 2 {
		mu.Unlock()
		t.Fatalf("expected exactly 2 calls (tool call, cancelled generation call), got: %d", callCount)
	}
	mu.Unlock()
	rec, err := ReadLastUsage(agentDir)
	if err != nil {
		t.Fatalf("ReadLastUsage failed: %v", err)
	}
	if rec == nil || rec.TotalTokens != 90 || rec.Compacted {
		t.Fatalf("expected the 90-token reading left on disk by the cancelled turn, got %+v", rec)
	}

	// A fresh FolderAgent must compact before its first call.
	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns failed: %v", err)
	}
	turns = append(turns, genai.NewContentFromText("hello again", "user"))
	if err := WriteSessionTurns(agentDir, turns); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	fa2, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent (fresh) failed: %v", err)
	}
	resp, err := fa2.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("fresh GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "Answer after cancel.") {
		t.Errorf("expected generation answer, got: %q", resp)
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	if count != 4 {
		t.Errorf("expected 4 calls (tool call, cancelled generation, fresh compaction, generation), got: %d", count)
	}
}
