package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adkAgent "google.golang.org/adk/v2/agent"
	"google.golang.org/genai"
)

func usageCompactionTurns() []*genai.Content {
	turns := make([]*genai.Content, 0, 6)
	for i := 0; i < 6; i++ {
		role := "user"
		if i%2 == 1 {
			role = "model"
		}
		text := fmt.Sprintf("turn-%d ", i) + strings.Repeat("abcdefgh", 25)
		turns = append(turns, genai.NewContentFromText(text, genai.Role(role)))
	}
	return turns
}

func usageCompactionConfig(pct float64) *CompactConfig {
	return &CompactConfig{
		AppendOnly:              true,
		CompactPct:              pct,
		CompactOverheadPct:      20,
		MajorCompactOverheadPct: 40,
		MajorCompactEvery:       5,
		CompactionNotice:        defaultCompactionNotice,
		Prompt:                  "Stored directive.",
	}
}

func setUsageContextWindow(t *testing.T, fa *FolderAgent, window int) {
	t.Helper()
	fa.RuntimeConfig.ContextWindow = window
	data, err := json.Marshal(fa.RuntimeConfig)
	if err != nil {
		t.Fatalf("marshal runtime config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fa.AgentDir, "runtime.json"), data, 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
}

func runUsageManualCompaction(t *testing.T, pct float64) (int32, int) {
	t.Helper()
	dir := t.TempDir()
	if err := WriteSessionTurns(dir, usageCompactionTurns()); err != nil {
		t.Fatalf("WriteSessionTurns: %v", err)
	}
	if err := WriteMemoryFile(dir, "---\ncompact-cycle: 38\n---\nExisting notes.\n"); err != nil {
		t.Fatalf("WriteMemoryFile: %v", err)
	}
	cfg := &RuntimeConfig{Provider: "openai", Endpoint: "http://usage.test", Model: "model-a", ContextWindow: 10000}
	runtimeData, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal runtime config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.json"), runtimeData, 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	if err := WriteLastUsage(dir, &LastUsageRecord{PromptTokens: 90, CandidatesTokens: 10, TotalTokens: 100, Timestamp: time.Now(), Model: "model-a"}); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	stub := &fallbackStubModel{name: "stub", answer: "# Task Overview\n\nSession consolidated; nothing further to report."}
	var denials int64
	ca, err := BuildADKAgentWithConfigAndTrackerForCompaction("agent", "system", DefaultMaxToolTurns, cfg, stub, dir, nil, &denials)
	if err != nil {
		t.Fatalf("build compaction agent: %v", err)
	}
	loader := func(c *RuntimeConfig) (adkAgent.Agent, *int64, error) { return ca, &denials, nil }
	compacted, err := CheckAndCompactSessionWithFallback(context.Background(), dir, cfg, loader, true, true, usageCompactionConfig(pct))
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if !compacted {
		t.Fatal("forced major compaction did not run")
	}
	remaining, err := ReadSessionTurns(dir)
	if err != nil {
		t.Fatalf("ReadSessionTurns: %v", err)
	}
	rec, err := ReadLastUsage(dir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	if !rec.Estimated || !rec.Compacted || rec.BeforeCompaction == nil || rec.BeforeCompaction.TotalTokens != 100 {
		t.Fatal("compaction did not retain the old measurement and write an estimate")
	}
	if rec.TotalTokens != int32(EstimateTokens(remaining, false)) || rec.Model != "model-a" {
		t.Fatal("main usage does not describe the compacted session")
	}
	return rec.TotalTokens, len(remaining)
}

func TestManualCompactionPercentagesWithForceMajorWriteCurrentEstimate(t *testing.T) {
	estimates := make(map[float64]int32)
	for _, pct := range []float64{50, 90, 100} {
		t.Run(fmt.Sprintf("pct-%.0f", pct), func(t *testing.T) {
			estimate, remaining := runUsageManualCompaction(t, pct)
			estimates[pct] = estimate
			if remaining < 0 {
				t.Fatal("invalid remaining turn count")
			}
		})
	}
	if estimates[100] > estimates[50] || estimates[90] > estimates[50] {
		t.Fatal("larger compaction percentages did not reduce the current estimate")
	}
}

func TestAutomaticTurnStartCompactionWritesEstimateAndDoesNotRepeat(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, &LastUsageRecord{TotalTokens: 90, Timestamp: time.Now(), Model: "test-model"}, 0)
	defer srv.Close()
	turns, err := ReadSessionTurns(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns: %v", err)
	}
	if _, _, err := fa.checkColdStartCompaction(context.Background(), turns, ""); err != nil {
		t.Fatalf("checkColdStartCompaction: %v", err)
	}
	if *callCount != 1 {
		t.Fatalf("expected one compaction call, got %d", *callCount)
	}
	rec, err := ReadLastUsage(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	if !rec.Estimated || !rec.Compacted || rec.BeforeCompaction == nil || rec.BeforeCompaction.TotalTokens != 90 {
		t.Fatal("turn-start compaction did not write the new usage semantics")
	}
	remaining, err := ReadSessionTurns(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns after compaction: %v", err)
	}
	if rec.TotalTokens != int32(EstimateTokens(remaining, fa.RuntimeConfig.PreserveThinking)) {
		t.Fatal("turn-start estimate does not match the compacted session")
	}
	setUsageContextWindow(t, fa, 1000)
	before := *callCount
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn after compaction: %v", err)
	}
	if *callCount != before+1 {
		t.Fatal("the next turn compacted again")
	}
}

func TestAutomaticMidTurnCompactionWritesEstimateAndDoesNotRepeat(t *testing.T) {
	fa, callCount, srv := setupMeasuredUsageWorld(t, nil, 0)
	defer srv.Close()
	setUsageContextWindow(t, fa, 200)
	fa.UsageTracker.LastPromptTokens = 190
	fa.UsageTracker.LastTotalTokens = 190
	fa.UsageTracker.ModelCalls = 1
	if success := fa.compactForContinuation(context.Background(), func(string, error) bool { return true }); !success {
		t.Fatal("mid-turn compaction failed")
	}
	rec, err := ReadLastUsage(fa.AgentDir)
	if err != nil {
		t.Fatalf("ReadLastUsage: %v", err)
	}
	if !rec.Estimated || !rec.Compacted || rec.BeforeCompaction == nil || rec.BeforeCompaction.TotalTokens != 190 {
		t.Fatal("mid-turn compaction did not write the new usage semantics")
	}
	setUsageContextWindow(t, fa, 1000)
	before := *callCount
	if before == 0 {
		t.Fatal("mid-turn compaction made no provider call")
	}
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Fatalf("GenerateTurn after mid-turn compaction: %v", err)
	}
	if *callCount != before+1 {
		t.Fatal("the next turn compacted again after mid-turn compaction")
	}
}

func TestFailedCompactionLeavesUsageAndSessionUnchanged(t *testing.T) {
	dir := t.TempDir()
	if err := WriteSessionTurns(dir, usageCompactionTurns()); err != nil {
		t.Fatalf("WriteSessionTurns: %v", err)
	}
	if err := WriteLastUsage(dir, &LastUsageRecord{TotalTokens: 100, Timestamp: time.Now(), Model: "model-a"}); err != nil {
		t.Fatalf("WriteLastUsage: %v", err)
	}
	sessionBefore, err := os.ReadFile(filepath.Join(dir, SessionFileName))
	if err != nil {
		t.Fatalf("read session before: %v", err)
	}
	usageBefore, err := os.ReadFile(filepath.Join(dir, LastUsageFileName))
	if err != nil {
		t.Fatalf("read usage before: %v", err)
	}
	cfg := &RuntimeConfig{Provider: "openai", Endpoint: "http://usage.test", Model: "model-a", ContextWindow: 10000}
	loader := func(c *RuntimeConfig) (adkAgent.Agent, *int64, error) {
		return nil, nil, errors.New("compaction unavailable")
	}
	if _, err := CheckAndCompactSessionWithFallback(context.Background(), dir, cfg, loader, true, true, usageCompactionConfig(50)); err == nil {
		t.Fatal("expected compaction to fail")
	}
	sessionAfter, err := os.ReadFile(filepath.Join(dir, SessionFileName))
	if err != nil {
		t.Fatalf("read session after: %v", err)
	}
	usageAfter, err := os.ReadFile(filepath.Join(dir, LastUsageFileName))
	if err != nil {
		t.Fatalf("read usage after: %v", err)
	}
	if !bytes.Equal(sessionBefore, sessionAfter) || !bytes.Equal(usageBefore, usageAfter) {
		t.Fatal("failed compaction changed session or usage state")
	}
}
