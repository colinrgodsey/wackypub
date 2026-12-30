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

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// The compaction agent must never be answered by the ordinary-turn budget
// guard: its seed is large by nature, and a tool call denied during
// compaction loops the runner to a second model call, where the guard
// would substitute the budget-stop text for a summary and the validator
// would then reject every retry.
func setupCompactionTurnLimitWorld(t *testing.T, responses []string) (*FolderAgent, *atomic.Int32, func() []string) {
	t.Helper()
	wsDir := t.TempDir()
	agentID := "compaction-limit-bot"
	agentDir := filepath.Join(wsDir, agentID)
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
		genai.NewContentFromText("user one", "user"),
		genai.NewContentFromText("model one", "model"),
		genai.NewContentFromText("user two", "user"),
		genai.NewContentFromText("model two", "model"),
	}); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	if err := WriteMemoryFile(agentDir, "Initial Memory"); err != nil {
		t.Fatalf("WriteMemoryFile failed: %v", err)
	}

	var callCount atomic.Int32
	var bodiesMu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		bodiesMu.Lock()
		bodies = append(bodies, string(rawBody))
		bodiesMu.Unlock()
		c := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if c == 1 && strings.HasPrefix(responses[0], "TOOLCALL") {
			body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"test_tool.sh","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":90,"completion_tokens":5,"total_tokens":90}}`, c)
			io.WriteString(w, body)
			return
		}
		content := responses[min(int(c)-1, len(responses)-1)]
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 90, "completion_tokens": 10, "total_tokens": 90},
		})
		io.WriteString(w, string(body))
	}))
	t.Cleanup(srv.Close)

	runtimeData, _ := json.Marshal(&RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: srv.URL, ContextWindow: 100})
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	return fa, &callCount, func() []string {
		bodiesMu.Lock()
		defer bodiesMu.Unlock()
		out := make([]string, len(bodies))
		copy(out, bodies)
		return out
	}
}

func TestCompactionFirstReplyToolCallAboveLimitStillSummarizes(t *testing.T) {
	fa, callCount, requestBodies := setupCompactionTurnLimitWorld(t, []string{"TOOLCALL", "- Real summary after a denied tool call."})
	compacted, err := CheckAndCompactSessionWithFallback(context.Background(), fa.AgentDir, fa.RuntimeConfig, fa.compactionAgentLoader(filepath.Dir(fa.AgentDir)), true, false, nil)
	if err != nil {
		t.Fatalf("compaction failed: %v", err)
	}
	if !compacted {
		t.Fatal("expected compaction to run")
	}
	mem, err := ReadMemoryFile(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadMemoryFile failed: %v", err)
	}
	if !strings.Contains(mem, "Real summary after a denied tool call.") {
		t.Errorf("expected MEMORY.md to contain the summary, got: %q", mem)
	}
	// The second request must be a follow-up to the first call's tool call
	// (its tool_call_id echoed back), not a fresh retry of the same input:
	// that is what proves the model was given a second chance after the
	// denied call instead of the guard answering for it.
	if got := requestBodies(); len(got) != 2 || !strings.Contains(got[1], "call_1") {
		t.Errorf("expected the second request to follow up on call_1, got %d request bodies", len(got))
	}
	if callCount.Load() != 2 {
		t.Errorf("expected 2 calls (tool call, then summary), got: %d", callCount.Load())
	}
}

func TestCompactionFirstReplyDegenerateAboveLimitSecondAttemptCallsModel(t *testing.T) {
	fa, callCount, _ := setupCompactionTurnLimitWorld(t, []string{"", "- Good summary on the second attempt."})
	compacted, err := CheckAndCompactSessionWithFallback(context.Background(), fa.AgentDir, fa.RuntimeConfig, fa.compactionAgentLoader(filepath.Dir(fa.AgentDir)), true, false, nil)
	if err != nil {
		t.Fatalf("compaction failed: %v", err)
	}
	if !compacted {
		t.Fatal("expected compaction to run")
	}
	mem, err := ReadMemoryFile(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadMemoryFile failed: %v", err)
	}
	if !strings.Contains(mem, "Good summary on the second attempt.") {
		t.Errorf("expected MEMORY.md to contain the second-attempt summary, got: %q", mem)
	}
	if callCount.Load() != 2 {
		t.Errorf("expected 2 calls (degenerate first attempt, then a real second call), got: %d", callCount.Load())
	}
}

// CompactSession with an explicit --runtime path builds its disposable
// compaction agents through the same ForCompaction path as FolderAgent
// compaction, so the ordinary-turn budget guard never answers for it:
// a degenerate first attempt above the budget must be retried against the
// model, not stopped with the budget-stop text.
func TestCompactSessionRuntimePathDegenerateFirstAttemptRetries(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("write root marker: %v", err)
	}
	origCwd, _ := os.Getwd()
	if err := os.Chdir(wsDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer os.Chdir(origCwd)
	agentID := "runtime-path-compact"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed creating agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("# test agent"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{
		genai.NewContentFromText("u1", "user"),
		genai.NewContentFromText("m1", "model"),
		genai.NewContentFromText("u2", "user"),
		genai.NewContentFromText("m2", "model"),
	}); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	if err := WriteMemoryFile(agentDir, "Initial Memory"); err != nil {
		t.Fatalf("WriteMemoryFile failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(`{"provider":"openai","model":"live","endpoint":"http://127.0.0.1:9","apiKey":"k"}`), 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}

	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		c := callCount.Add(1)
		content := "- Good summary from the override runtime."
		if c == 1 {
			content = ""
		}
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 90, "completion_tokens": 10, "total_tokens": 90},
		})
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, string(body))
	}))
	defer srv.Close()

	overrideRtFile := filepath.Join(wsDir, "small-runtime.json")
	overrideRtData, _ := json.Marshal(&RuntimeConfig{Provider: "openai", Model: "small-model", Endpoint: srv.URL, APIKey: "k", ContextWindow: 100})
	if err := os.WriteFile(overrideRtFile, overrideRtData, 0644); err != nil {
		t.Fatalf("failed to write override runtime: %v", err)
	}

	sdk := NewSDK(wsDir)
	resp, err := sdk.CompactSession(context.Background(), &agentv1.CompactSessionRequest{
		AgentId:     agentID,
		Force:       true,
		RuntimePath: overrideRtFile,
	})
	if err != nil {
		t.Fatalf("CompactSession failed: %v", err)
	}
	if !resp.GetCompacted() {
		t.Fatal("expected compaction to succeed")
	}
	if callCount.Load() != 2 {
		t.Errorf("expected 2 calls (degenerate first attempt, then a real retry), got: %d", callCount.Load())
	}
	mem, err := ReadMemoryFile(agentDir)
	if err != nil {
		t.Fatalf("ReadMemoryFile failed: %v", err)
	}
	if !strings.Contains(mem, "Good summary from the override runtime.") {
		t.Errorf("expected MEMORY.md to contain the summary, got: %q", mem)
	}
}

// Next-message recovery: a session already measured as full, whose
// compaction first reply is a tool call above the budget, still compacts
// cleanly at turn start and answers the user's message.
func TestNextMessageRecoversWhenCompactionFirstReplyIsToolCall(t *testing.T) {
	wsDir := t.TempDir()
	agentID := "next-message-bot"
	agentDir := filepath.Join(wsDir, agentID)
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
		genai.NewContentFromText("hi", "user"),
		genai.NewContentFromText("hello back", "model"),
		genai.NewContentFromText("and now?", "user"),
	}); err != nil {
		t.Fatalf("WriteSessionTurns failed: %v", err)
	}
	if err := WriteLastUsage(agentDir, &LastUsageRecord{PromptTokens: 90, TotalTokens: 90}); err != nil {
		t.Fatalf("WriteLastUsage failed: %v", err)
	}

	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		c := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch c {
		case 1:
			body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"test_tool.sh","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":90,"completion_tokens":5,"total_tokens":90}}`, c)
			io.WriteString(w, body)
		case 2:
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "- Recovery summary."}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 90, "completion_tokens": 10, "total_tokens": 90},
			})
			io.WriteString(w, string(body))
		default:
			body, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "Recovered answer."}, "finish_reason": "stop"}},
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
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if !strings.Contains(resp, "Recovered answer.") {
		t.Errorf("expected recovered answer, got: %q", resp)
	}
	if callCount.Load() != 3 {
		t.Errorf("expected 3 calls (compaction tool call, compaction summary, generation), got: %d", callCount.Load())
	}
}
