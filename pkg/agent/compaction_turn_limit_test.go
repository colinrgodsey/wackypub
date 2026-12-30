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

	"google.golang.org/genai"
)

// The compaction agent must never be answered by the ordinary-turn budget
// guard: its seed is large by nature, and a tool call denied during
// compaction loops the runner to a second model call, where the guard
// would substitute the budget-stop text for a summary and the validator
// would then reject every retry.
func setupCompactionTurnLimitWorld(t *testing.T, responses []string) (*FolderAgent, *int32) {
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

	var mu sync.Mutex
	var callCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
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
	return fa, &callCount
}

func TestCompactionFirstReplyToolCallAboveLimitStillSummarizes(t *testing.T) {
	fa, callCount := setupCompactionTurnLimitWorld(t, []string{"TOOLCALL", "- Real summary after a denied tool call."})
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
	if *callCount != 2 {
		t.Errorf("expected 2 calls (tool call, then summary), got: %d", *callCount)
	}
}

func TestCompactionFirstReplyDegenerateAboveLimitSecondAttemptCallsModel(t *testing.T) {
	fa, callCount := setupCompactionTurnLimitWorld(t, []string{"", "- Good summary on the second attempt."})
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
	if *callCount != 2 {
		t.Errorf("expected 2 calls (degenerate first attempt, then a real second call), got: %d", *callCount)
	}
}
