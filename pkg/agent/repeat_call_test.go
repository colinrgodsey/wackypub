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
	"sync/atomic"
	"testing"

	"google.golang.org/genai"
)

// repeatStubModel answers each HTTP call with the JSON body produced by
// respond(callNumber). callNumber is 1-based and counts model calls only.
func repeatStubModel(t *testing.T, respond func(call int) string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		c := int(callCount.Add(1))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, respond(c))
	}))
	t.Cleanup(srv.Close)
	return srv, &callCount
}

func toolCallResponse(id, tool, args string) string {
	body, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{"name": tool, "arguments": args},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
	return string(body)
}

func textResponse(content string) string {
	body, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
	return string(body)
}

func setupRepeatWorld(t *testing.T, toolScript string, repeatLimit *int, respond func(call int) string) (*FolderAgent, *atomic.Int32) {
	t.Helper()
	wsDir := t.TempDir()
	agentID := "repeat-bot"
	agentDir := filepath.Join(wsDir, agentID)
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "test_tool.sh"), []byte(toolScript), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{genai.NewContentFromText("go", "user")}); err != nil {
		t.Fatal(err)
	}
	srv, callCount := repeatStubModel(t, respond)
	cfg := &RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100000, RepeatCallLimit: repeatLimit}
	runtimeData, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	return fa, callCount
}

func intPtr(v int) *int { return &v }

func persistedTurnText(t PersistedTurn) string {
	var b strings.Builder
	for _, part := range t.Parts {
		b.WriteString(part.Text)
	}
	return b.String()
}

func TestRepeatCall_SameCallManyTimesStops(t *testing.T) {
	fa, callCount := setupRepeatWorld(t, "#!/bin/sh\necho 'done'\n", intPtr(3), func(call int) string {
		return toolCallResponse(fmt.Sprintf("call_%d", call), "run_command", `{"command":"test_tool.sh","args":[]}`)
	})
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "repeated 3 times in a row") {
		t.Fatalf("expected repeat stop reason, got %q", resp)
	}
	if callCount.Load() != 3 {
		t.Fatalf("expected 3 model calls, got %d", callCount.Load())
	}
	// Session intact: the user turn and the stop reason are persisted.
	turns, err := ReadPersistedTurns(fa.AgentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) < 2 || turns[0].Role != "user" {
		t.Fatalf("session damaged: %d turns", len(turns))
	}
	if got := persistedTurnText(turns[len(turns)-1]); !strings.Contains(got, "repeated 3 times") {
		t.Fatalf("last persisted turn should carry the stop reason, got %q", got)
	}
}

func TestRepeatCall_ChangedResultResetsStreak(t *testing.T) {
	// Calls 1-2: "done", call 3: "changed", calls 4-6: "done".
	// The changed result resets the streak, so the trip comes at call 6.
	script := "#!/bin/sh\n" +
		"n=$(cat \"$HOME/repeat-counter\" 2>/dev/null || echo 0)\n" +
		"n=$((n + 1))\n" +
		"echo $n > \"$HOME/repeat-counter\"\n" +
		"case $n in 1|2|4|5|6) echo 'done';; *) echo 'changed';; esac\n"
	t.Setenv("HOME", t.TempDir())
	fa, callCount := setupRepeatWorld(t, script, intPtr(3), func(call int) string {
		return toolCallResponse(fmt.Sprintf("call_%d", call), "run_command", `{"command":"test_tool.sh","args":[]}`)
	})
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "repeated 3 times") {
		t.Fatalf("expected repeat stop after reset, got %q", resp)
	}
	if callCount.Load() != 6 {
		t.Fatalf("expected 6 model calls (reset pushed the trip), got %d", callCount.Load())
	}
}

func TestRepeatCall_TwoDifferentCallsInTurn(t *testing.T) {
	// Alternating tool names with the same result: no repeat, model finishes.
	fa, callCount := setupRepeatWorld(t, "#!/bin/sh\necho 'done'\n", intPtr(3), func(call int) string {
		if call > 4 {
			return textResponse("finished normally")
		}
		cmd := "test_tool.sh"
		if call%2 == 0 {
			cmd = "other_tool.sh"
		}
		return toolCallResponse(fmt.Sprintf("call_%d", call), "run_command", fmt.Sprintf(`{"command":%q,"args":[]}`, cmd))
	})
	// LoadFolderAgent builds tools from the tools dir; add the second tool.
	if err := os.WriteFile(filepath.Join(fa.AgentDir, "tools", "other_tool.sh"), []byte("#!/bin/sh\necho 'done'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	// Rebuild so the second tool is registered.
	fa, _ = LoadFolderAgent(filepath.Dir(fa.AgentDir), "repeat-bot", DefaultMaxToolTurns)
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if resp != "finished normally" {
		t.Fatalf("expected normal finish, got %q", resp)
	}
	if callCount.Load() != 5 {
		t.Fatalf("expected 5 model calls (4 tool calls + final text), got %d", callCount.Load())
	}
}

func TestRepeatCall_SeveralCallsAtOnce(t *testing.T) {
	// One response with three identical tool calls in a batch.
	fa, callCount := setupRepeatWorld(t, "#!/bin/sh\necho 'done'\n", intPtr(3), func(call int) string {
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"role": "assistant", "tool_calls": []any{
					map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "run_command", "arguments": "{\"command\":\"test_tool.sh\",\"args\":[]}"}},
					map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "run_command", "arguments": "{\"command\":\"test_tool.sh\",\"args\":[]}"}},
					map[string]any{"id": "c3", "type": "function", "function": map[string]any{"name": "run_command", "arguments": "{\"command\":\"test_tool.sh\",\"args\":[]}"}},
				}}, "finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
		return string(body)
	})
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "repeated 3 times") {
		t.Fatalf("expected repeat stop from a parallel batch, got %q", resp)
	}
	if callCount.Load() != 1 {
		t.Fatalf("expected 1 model call, got %d", callCount.Load())
	}
}

func TestRepeatCall_LimitZeroDisables(t *testing.T) {
	fa, callCount := setupRepeatWorld(t, "#!/bin/sh\necho 'done'\n", intPtr(0), func(call int) string {
		if call > 5 {
			return textResponse("finished normally")
		}
		return toolCallResponse(fmt.Sprintf("call_%d", call), "run_command", `{"command":"test_tool.sh","args":[]}`)
	})
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if resp != "finished normally" {
		t.Fatalf("limit 0 must not stop the turn, got %q", resp)
	}
	if callCount.Load() != 6 {
		t.Fatalf("expected 6 model calls, got %d", callCount.Load())
	}
}

// A repeated failing call with a low limit keeps its error every time and
// still stops the turn at the limit (the failure breaker at 10 would not
// fire first).
func TestRepeatCall_FailingCallKeepsErrorAndStops(t *testing.T) {
	var bodiesMu sync.Mutex
	var bodies []string
	srv, callCount := repeatStubModelCapture(t, func(call int) string {
		return toolCallResponse(fmt.Sprintf("call_%d", call), "run_command", `{"command":"fail_tool.sh","args":[]}`)
	}, &bodiesMu, &bodies)
	wsDir := t.TempDir()
	agentID := "repeat-bot"
	agentDir := filepath.Join(wsDir, agentID)
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "fail_tool.sh"), []byte("#!/bin/sh\necho 'disk full' >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{genai.NewContentFromText("go", "user")}); err != nil {
		t.Fatal(err)
	}
	cfg := &RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100000, RepeatCallLimit: intPtr(3)}
	runtimeData, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "repeated 3 times in a row") {
		t.Fatalf("expected repeat stop reason, got %q", resp)
	}
	if callCount.Load() != 3 {
		t.Fatalf("expected 3 model calls, got %d", callCount.Load())
	}
	// bodies[2] (the third request) carries both call_1's and call_2's tool
	// results; call_2 is the note threshold (limit 3), so this is where a
	// note would replace the error. Both must still carry "disk full".
	bodiesMu.Lock()
	defer bodiesMu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("expected exactly 3 captured requests, got %d", len(bodies))
	}
	if strings.Contains(bodies[2], "times in a row") {
		t.Fatal("third request carries a repeat note over a tool error")
	}
	if n := strings.Count(bodies[2], "disk full"); n < 2 {
		t.Fatalf("third request should carry \"disk full\" for both call_1 and call_2, found %d", n)
	}
}

// repeatStubModelCapture is repeatStubModel plus request-body capture.
func repeatStubModelCapture(t *testing.T, respond func(call int) string, bodiesMu *sync.Mutex, bodies *[]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodiesMu.Lock()
		*bodies = append(*bodies, string(raw))
		bodiesMu.Unlock()
		c := int(callCount.Add(1))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, respond(c))
	}))
	t.Cleanup(srv.Close)
	return srv, &callCount
}

// The noted call is still reported through the tool-event sink: annotating
// in place must not stop later callbacks from running.
func TestRepeatCall_SinkSeesEveryCallFinish(t *testing.T) {
	sink := NewToolEventSink()
	wsDir := t.TempDir()
	agentID := "repeat-bot"
	agentDir := filepath.Join(wsDir, agentID)
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "test_tool.sh"), []byte("#!/bin/sh\necho 'done'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{genai.NewContentFromText("go", "user")}); err != nil {
		t.Fatal(err)
	}
	var sinkBodiesMu sync.Mutex
	var sinkBodies []string
	srv, _ := repeatStubModelCapture(t, func(call int) string {
		if call > 5 {
			return textResponse("finished normally")
		}
		return toolCallResponse(fmt.Sprintf("call_%d", call), "run_command", `{"command":"test_tool.sh","args":[]}`)
	}, &sinkBodiesMu, &sinkBodies)
	cfg := &RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100000, RepeatCallLimit: intPtr(10)}
	runtimeData, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgentWithHookEnvWithSink(wsDir, agentID, nil, nil, DefaultMaxToolTurns, sink)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if resp != "finished normally" {
		t.Fatalf("expected normal finish, got %q", resp)
	}
	// 5 calls, each announced then completed. The noted call (5th, note at
	// threshold 5) must appear as completed, not hang as running.
	completed := 0
	for _, ev := range sink.Drain() {
		if ev.Status == string(ToolEventStatusCompleted) {
			completed++
		}
	}
	if completed != 5 {
		t.Fatalf("expected 5 completed tool events (noted call included), got %d", completed)
		// Wire-level: the 6th request (after the noted 5th call, limit 10 so the
		// threshold is 5) carries the in-place note through to the model.
		sinkBodiesMu.Lock()
		defer sinkBodiesMu.Unlock()
		if len(sinkBodies) != 6 {
			t.Fatalf("expected 6 captured requests, got %d", len(sinkBodies))
		}
		if !strings.Contains(sinkBodies[5], "this call gave the same result 5 times in a row") {
			t.Fatal("6th request should carry the in-place repeat note")
		}
	}
}
