package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

func TestMeasuredUsageBeforeTurnIgnoresEstimate(t *testing.T) {
	fa, _, srv := setupMeasuredUsageWorld(t, &LastUsageRecord{TotalTokens: 90, Estimated: true, Timestamp: time.Now()}, 0)
	defer srv.Close()
	if got := fa.measuredUsageBeforeTurn(); got != 0 {
		t.Fatal("an estimate was treated as a provider measurement")
	}
}

func TestInspectSessionContextShowsEstimateAndPreCompactionMeasurement(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), nil, 0644); err != nil {
		t.Fatalf("write workspace marker: %v", err)
	}
	agentDir := filepath.Join(wsDir, "context-bot")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatalf("write agent prompt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(`{"model":"model-a","contextWindow":100000}`), 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	old := &UsageMeasurement{PromptTokens: 90, CandidatesTokens: 10, TotalTokens: 100, Timestamp: time.Now(), Model: "model-a"}
	if err := WriteLastUsage(agentDir, &LastUsageRecord{TotalTokens: 42, Timestamp: time.Now(), Compacted: true, Estimated: true, Model: "model-a", BeforeCompaction: old}); err != nil {
		t.Fatalf("write estimate record: %v", err)
	}
	prompt, err := RenderAgentSystemPrompt(wsDir, "context-bot")
	if err != nil {
		t.Fatalf("render prompt: %v", err)
	}
	sdk := NewSDK(wsDir)
	rep, err := sdk.InspectSessionContext(context.Background(), &agentv1.InspectSessionContextRequest{AgentId: "context-bot"})
	if err != nil {
		t.Fatalf("InspectSessionContext: %v", err)
	}
	wantEstimate := 42 + len(prompt)/4
	if rep.GetEstimatedTotalTokens() != int32(wantEstimate) {
		t.Fatal("context did not show the current estimate")
	}
	if rep.GetLastTotalTokens() != 100 || rep.GetLastPromptTokens() != 90 || rep.GetLastCandidatesTokens() != 10 {
		t.Fatal("context did not retain the pre-compaction measurement")
	}
	if !rep.GetCompacted() {
		t.Fatal("context did not mark the old reading as pre-compaction")
	}
}

func TestReadLastUsageAcceptsOldRecordForm(t *testing.T) {
	dir := t.TempDir()
	oldJSON := `{"prompt_tokens":90,"candidates_tokens":10,"total_tokens":100,"timestamp":"2026-12-30T20:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, LastUsageFileName), []byte(oldJSON), 0644); err != nil {
		t.Fatalf("write old usage record: %v", err)
	}
	rec, err := ReadLastUsage(dir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	if rec.Estimated || rec.TotalTokens != 100 || lastUsageMeasurement(rec).TotalTokens != 100 {
		t.Fatal("old usage record changed meaning")
	}
}
