package agent

import (
	"context"
	"encoding/json"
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
		w.Header().Set("Content-Type", "application/json")
		content := "Ready after measured-usage compaction."
		if c == 1 {
			content = "- Measured usage summary of prior history."
		}
		body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 40}})
		io.WriteString(w, string(body))
	}))

	runtimeCfg := &RuntimeConfig{
		Provider:      "openai",
		Model:         "test-model",
		Endpoint:      srv.URL,
		ContextWindow: 100, // budget is 80 via the percentage fallback
	}
	runtimeData, _ := json.Marshal(runtimeCfg)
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
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn failed: %v", err)
	}
	if *callCount != 2 {
		t.Errorf("expected 2 calls (compaction before call 1, then generation), got: %d", *callCount)
	}
}
