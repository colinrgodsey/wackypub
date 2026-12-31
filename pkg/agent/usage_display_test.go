package agent

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/genai"
)

func setupUsageDisplayAgent(t *testing.T) (string, string, int, int32) {
	t.Helper()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), nil, 0644); err != nil {
		t.Fatalf("write workspace marker: %v", err)
	}
	agentDir := filepath.Join(wsDir, "display-bot")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatalf("write prompt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(`{"model":"model-a","contextWindow":100000}`), 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	turns := []*genai.Content{genai.NewContentFromText(strings.Repeat("x", 160), "user")}
	if err := WriteSessionTurns(agentDir, turns); err != nil {
		t.Fatalf("WriteSessionTurns: %v", err)
	}
	sessionEstimate := EstimateTokens(turns, false)
	fullEstimate := sessionEstimate + fixedPromptTokensForAgent(agentDir)
	measured := int32(math.Round(float64(fullEstimate) * 2.7))
	return wsDir, agentDir, fullEstimate, measured
}

func TestInvalidateLastUsageUsesMeasuredRatioForMainTotal(t *testing.T) {
	_, agentDir, fullEstimate, measured := setupUsageDisplayAgent(t)
	seed := &LastUsageRecord{TotalTokens: measured, Timestamp: time.Now(), Model: "model-a", Ratio: 2.7, RatioModel: "model-a", RatioEstimateTokens: int32(fullEstimate), RatioMeasuredTokens: measured}
	if err := WriteLastUsage(agentDir, seed); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	if err := InvalidateLastUsage(agentDir); err != nil {
		t.Fatalf("InvalidateLastUsage: %v", err)
	}
	rec, err := ReadLastUsage(agentDir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	want := int32(math.Round(float64(fullEstimate) * 2.7))
	if rec.TotalTokens != want || !rec.Estimated || rec.Ratio != 2.7 {
		t.Fatal("post-compaction total did not use the measured ratio")
	}
	if rec.BeforeCompaction == nil || rec.BeforeCompaction.TotalTokens != measured {
		t.Fatal("pre-compaction measurement was not retained")
	}
}

func TestInspectSessionContextUsesMeasuredRatioForEstimatedTotal(t *testing.T) {
	wsDir, agentDir, fullEstimate, measured := setupUsageDisplayAgent(t)
	old := &UsageMeasurement{PromptTokens: 90, CandidatesTokens: 10, TotalTokens: measured, Timestamp: time.Now(), Model: "model-a"}
	rec := &LastUsageRecord{TotalTokens: 1, Timestamp: time.Now(), Compacted: true, Estimated: true, Model: "model-a", Ratio: 2.7, RatioModel: "model-a", RatioEstimateTokens: int32(fullEstimate), RatioMeasuredTokens: measured, BeforeCompaction: old}
	if err := WriteLastUsage(agentDir, rec); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	sdk := NewSDK(wsDir)
	rep, err := sdk.InspectSessionContext(context.Background(), &agentv1.InspectSessionContextRequest{AgentId: "display-bot"})
	if err != nil {
		t.Fatalf("InspectSessionContext: %v", err)
	}
	want := int32(math.Round(float64(fullEstimate) * 2.7))
	if rep.GetEstimatedTotalTokens() != want {
		t.Fatal("agent context did not use the measured ratio for its estimated total")
	}
	if rep.GetLastTotalTokens() != measured || !rep.GetCompacted() {
		t.Fatal("agent context lost the pre-compaction measurement semantics")
	}
}
