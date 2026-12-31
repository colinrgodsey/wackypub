package agent

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestContextUsedForAgentUsesValidMeasuredRatio(t *testing.T) {
	dir := t.TempDir()
	turns := []*genai.Content{genai.NewContentFromText(strings.Repeat("x", 160), "user")}
	estimated := EstimateTokens(turns, false)
	fullEstimated := estimated + fixedPromptTokensForAgent(dir)
	measured := int32(math.Round(float64(fullEstimated) * 2.7))
	rec := &LastUsageRecord{TotalTokens: measured, Timestamp: time.Now(), Model: "model-a", Ratio: 2.7, RatioModel: "model-a", RatioEstimateTokens: int32(fullEstimated), RatioMeasuredTokens: measured}
	if err := WriteLastUsage(dir, rec); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	got, source := contextUsedForAgent(0, turns, false, dir, "model-a")
	want := int64(math.Round(float64(fullEstimated) * 2.7))
	if got != want || source != UsageSourceEstimate {
		t.Fatal("valid measured ratio was not used for the estimate")
	}
}

func TestContextUsedForAgentRejectsInvalidBrokenAndChangedModelRatios(t *testing.T) {
	dir := t.TempDir()
	turns := []*genai.Content{genai.NewContentFromText(strings.Repeat("x", 160), "user")}
	estimated := EstimateTokens(turns, false)
	fixedWant := int64(math.Round(float64(estimated) * EstimateCalibrationFactor))
	for _, ratio := range []float64{0.5, MaxMeasuredEstimatorRatio + 1, math.NaN(), math.Inf(1)} {
		got, _ := contextUsedWithRatio(0, turns, false, ratio)
		if got != fixedWant {
			t.Fatal("invalid ratio was used instead of the fixed fallback")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, LastUsageFileName), []byte("{broken"), 0644); err != nil {
		t.Fatalf("write broken usage: %v", err)
	}
	got, _ := contextUsedForAgent(0, turns, false, dir, "model-a")
	if got != fixedWant {
		t.Fatal("broken usage file did not fall back to the fixed estimate")
	}
	rec := &LastUsageRecord{TotalTokens: 100, Timestamp: time.Now(), Model: "model-a", Ratio: 2.7, RatioModel: "model-a"}
	if err := WriteLastUsage(dir, rec); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	got, _ = contextUsedForAgent(0, turns, false, dir, "model-b")
	if got != fixedWant {
		t.Fatal("ratio was used after the model changed")
	}
}

func TestMeasuredRatioSurvivesCompactionAndResetsWithModel(t *testing.T) {
	dir := t.TempDir()
	if err := WriteSessionTurns(dir, []*genai.Content{genai.NewContentFromText("current session", "user")}); err != nil {
		t.Fatalf("WriteSessionTurns: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.json"), []byte(`{"model":"model-a","contextWindow":100000}`), 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	seed := &LastUsageRecord{TotalTokens: 100, Timestamp: time.Now(), Model: "model-a", Ratio: 2.7, RatioModel: "model-a", RatioEstimateTokens: 10, RatioMeasuredTokens: 27}
	if err := WriteLastUsage(dir, seed); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	if err := InvalidateLastUsage(dir); err != nil {
		t.Fatalf("InvalidateLastUsage: %v", err)
	}
	rec, err := ReadLastUsage(dir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	if rec.Ratio != 2.7 || rec.RatioModel != "model-a" || !rec.Estimated {
		t.Fatal("compaction did not preserve the valid ratio")
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.json"), []byte(`{"model":"model-b","contextWindow":100000}`), 0644); err != nil {
		t.Fatalf("change runtime model: %v", err)
	}
	if err := InvalidateLastUsage(dir); err != nil {
		t.Fatalf("InvalidateLastUsage after model change: %v", err)
	}
	rec, err = ReadLastUsage(dir)
	if err != nil {
		t.Fatalf("ReadLastUsage after model change: %v", err)
	}
	if rec.Ratio != 0 || rec.Model != "model-b" {
		t.Fatal("model change did not reset the ratio")
	}
}

func TestPersistLastUsageRecordsMeasuredRatio(t *testing.T) {
	fa, _, srv := setupMeasuredUsageWorld(t, nil, 0)
	defer srv.Close()
	turns, err := ReadSessionTurns(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns: %v", err)
	}
	sessionEstimated := EstimateTokens(turns, fa.RuntimeConfig.PreserveThinking)
	estimated := sessionEstimated + fixedPromptTokens(fa.AgentDir, fa.SystemPrompt, fa.Tools)
	measured := int32(math.Round(float64(estimated) * 2.7))
	fa.UsageTracker.LastPromptTokens = measured
	fa.UsageTracker.LastTotalTokens = measured
	fa.persistLastUsage()
	rec, err := ReadLastUsage(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	wantRatio := float64(measured) / float64(estimated)
	if math.Abs(rec.Ratio-wantRatio) > 0.000001 || rec.RatioModel != "test-model" || rec.RatioEstimateTokens != int32(estimated) || rec.RatioMeasuredTokens != measured {
		t.Fatal("provider measurement and known estimate were not recorded as a ratio")
	}
}

func TestTurnStartMeasuredRatioCompactsInTime(t *testing.T) {
	run := func(t *testing.T, usage *LastUsageRecord) int32 {
		t.Helper()
		fa, callCount, srv := setupMeasuredUsageWorld(t, usage, 0)
		defer srv.Close()
		turns, err := ReadSessionTurns(fa.AgentDir)
		if err != nil {
			t.Fatalf("ReadSessionTurns: %v", err)
		}
		turns = append(turns, genai.NewContentFromText(strings.Repeat("x", 160), "user"))
		if err := WriteSessionTurns(fa.AgentDir, turns); err != nil {
			t.Fatalf("WriteSessionTurns: %v", err)
		}
		if _, err := fa.GenerateTurn(context.Background()); err != nil {
			t.Fatalf("GenerateTurn: %v", err)
		}
		return *callCount
	}
	t.Run("measured ratio crosses budget", func(t *testing.T) {
		usage := &LastUsageRecord{TotalTokens: 45, Timestamp: time.Now(), Compacted: true, Estimated: true, Model: "test-model", Ratio: 2.7, RatioModel: "test-model", RatioEstimateTokens: 45, RatioMeasuredTokens: 122}
		if got := run(t, usage); got != 2 {
			t.Fatalf("measured ratio did not compact before generation: calls=%d", got)
		}
	})
	t.Run("no measurement keeps fixed fallback", func(t *testing.T) {
		if got := run(t, nil); got != 1 {
			t.Fatalf("fixed fallback behavior changed: calls=%d", got)
		}
	})
}

func TestLargeFixedPromptRatioDoesNotCompactSmallSession(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, nil, 0)
	defer srv.Close()
	wsDir := filepath.Dir(fa.AgentDir)
	agentID := fa.AgentID
	if err := os.WriteFile(filepath.Join(fa.AgentDir, "AGENTS.md"), []byte(strings.Repeat("p", 136000)), 0644); err != nil {
		t.Fatalf("write large prompt: %v", err)
	}
	runtimeData, err := json.Marshal(&RuntimeConfig{Provider: "openai", Endpoint: srv.URL, Model: "test-model", ContextWindow: 400000})
	if err != nil {
		t.Fatalf("marshal runtime config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fa.AgentDir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	fa, err = LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatalf("LoadFolderAgent: %v", err)
	}
	firstTurns := []*genai.Content{genai.NewContentFromText(strings.Repeat("x", 17000), "user")}
	if err := WriteSessionTurns(fa.AgentDir, firstTurns); err != nil {
		t.Fatalf("WriteSessionTurns: %v", err)
	}
	firstSessionEstimate := EstimateTokens(firstTurns, fa.RuntimeConfig.PreserveThinking)
	fullEstimated := firstSessionEstimate + fixedPromptTokens(fa.AgentDir, fa.SystemPrompt, fa.Tools)
	measured := int32(fullEstimated)
	rec := &LastUsageRecord{TotalTokens: measured, Timestamp: time.Now(), Compacted: true, Estimated: true, Model: "test-model", Ratio: 1, RatioModel: "test-model", RatioEstimateTokens: int32(fullEstimated), RatioMeasuredTokens: measured}
	if err := WriteLastUsage(fa.AgentDir, rec); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	secondTurns := append(firstTurns, genai.NewContentFromText(strings.Repeat("y", 180000), "user"))
	if err := WriteSessionTurns(fa.AgentDir, secondTurns); err != nil {
		t.Fatalf("WriteSessionTurns: %v", err)
	}
	currentSessionEstimate := EstimateTokens(secondTurns, fa.RuntimeConfig.PreserveThinking)
	budget := int64(contextBudget(400000, 0, 20))
	oldRatio := float64(measured) / float64(firstSessionEstimate)
	oldWrong := int64(math.Round(float64(currentSessionEstimate) * oldRatio))
	if oldWrong < budget {
		t.Fatal("fixture does not reproduce the session-only early compaction")
	}
	used, _ := contextUsedForAgent(0, secondTurns, fa.RuntimeConfig.PreserveThinking, fa.AgentDir, "test-model")
	if used >= budget {
		t.Fatal("fixed prompt was amplified by the measured ratio")
	}
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn: %v", err)
	}
	if *callCount != 1 {
		t.Fatalf("turn start compacted a small session with a large fixed prompt: calls=%d", *callCount)
	}
}
