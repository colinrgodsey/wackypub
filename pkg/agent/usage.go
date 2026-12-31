package agent

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"
)

const LastUsageFileName = ".last_usage.json"

// UsageMeasurement is the provider-reported reading retained when a session is compacted.
type UsageMeasurement struct {
	PromptTokens     int32     `json:"prompt_tokens"`
	CandidatesTokens int32     `json:"candidates_tokens"`
	TotalTokens      int32     `json:"total_tokens"`
	Timestamp        time.Time `json:"timestamp"`
	Model            string    `json:"model,omitempty"`
}

type LastUsageRecord struct {
	PromptTokens        int32             `json:"prompt_tokens"`
	CandidatesTokens    int32             `json:"candidates_tokens"`
	TotalTokens         int32             `json:"total_tokens"`
	Timestamp           time.Time         `json:"timestamp"`
	Compacted           bool              `json:"compacted,omitempty"`
	Estimated           bool              `json:"estimated,omitempty"`
	Model               string            `json:"model,omitempty"`
	BeforeCompaction    *UsageMeasurement `json:"before_compaction,omitempty"`
	Ratio               float64           `json:"ratio,omitempty"`
	RatioModel          string            `json:"ratio_model,omitempty"`
	RatioEstimateTokens int32             `json:"ratio_estimate_tokens,omitempty"`
	RatioMeasuredTokens int32             `json:"ratio_measured_tokens,omitempty"`
}

// WriteLastUsage writes the last turn usage atomically via tempfile + rename.
func WriteLastUsage(agentDir string, usage *LastUsageRecord) error {
	if agentDir == "" || usage == nil {
		return nil
	}
	data, err := json.MarshalIndent(usage, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal last usage: %w", err)
	}

	tmp, err := os.CreateTemp(agentDir, ".last_usage_tmp_*")
	if err != nil {
		return fmt.Errorf("failed to create temp file for last usage: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to write last usage: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	target := filepath.Join(agentDir, LastUsageFileName)
	return os.Rename(tmpName, target)
}

// ReadLastUsage reads the last usage record from <agentDir>/.last_usage.json.
// Returns nil, nil if the file does not exist. Old records without the estimate
// fields retain their original provider-measurement meaning.
func ReadLastUsage(agentDir string) (*LastUsageRecord, error) {
	if agentDir == "" {
		return nil, nil
	}
	target := filepath.Join(agentDir, LastUsageFileName)
	data, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var rec LastUsageRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", LastUsageFileName, err)
	}
	return &rec, nil
}

func hasProviderUsage(rec *LastUsageRecord) bool {
	return rec != nil && (rec.TotalTokens > 0 || rec.PromptTokens > 0 || rec.CandidatesTokens > 0)
}

func measurementFromLastUsage(rec *LastUsageRecord) *UsageMeasurement {
	if !hasProviderUsage(rec) || rec.Estimated {
		return nil
	}
	return &UsageMeasurement{
		PromptTokens:     rec.PromptTokens,
		CandidatesTokens: rec.CandidatesTokens,
		TotalTokens:      rec.TotalTokens,
		Timestamp:        rec.Timestamp,
		Model:            rec.Model,
	}
}

// lastUsageMeasurement returns the real reading to display, never the current estimate.
func lastUsageMeasurement(rec *LastUsageRecord) *UsageMeasurement {
	if rec == nil {
		return nil
	}
	if measurement := measurementFromLastUsage(rec); measurement != nil {
		return measurement
	}
	return rec.BeforeCompaction
}

func currentSessionUsageEstimate(agentDir string) (int32, int32, string, error) {
	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		return 0, 0, "", err
	}
	preserveThinking := false
	model := ""
	if cfg, cfgErr := LoadRuntimeConfig(agentDir); cfgErr == nil && cfg != nil {
		preserveThinking = cfg.PreserveThinking
		model = cfg.Model
	}
	sessionEstimate := EstimateTokens(turns, preserveThinking)
	fullEstimate := sessionEstimate + fixedPromptTokensForAgent(agentDir)
	return int32(sessionEstimate), int32(fullEstimate), model, nil
}

// InvalidateLastUsage replaces the main numbers with an estimate of the session
// that exists now. The last real provider reading remains available as
// before_compaction, and estimates are never provider measurements.
func InvalidateLastUsage(agentDir string) error {
	prev, prevErr := ReadLastUsage(agentDir)
	var before *UsageMeasurement
	if prevErr == nil && prev != nil {
		if measurement := measurementFromLastUsage(prev); measurement != nil {
			before = measurement
		} else {
			before = prev.BeforeCompaction
		}
	}

	sessionTotal, fullTotal, model, err := currentSessionUsageEstimate(agentDir)
	if err != nil {
		return fmt.Errorf("failed to estimate session after compaction: %w", err)
	}
	ratio := 0.0
	if prevErr == nil && prev != nil {
		ratio = measuredRatioForModel(prev, model)
	}
	total := sessionTotal
	if validMeasuredRatio(ratio) {
		total = int32(math.Round(float64(fullTotal) * ratio))
	}
	rec := &LastUsageRecord{
		TotalTokens:      total,
		Timestamp:        time.Now(),
		Compacted:        true,
		Estimated:        true,
		Model:            model,
		BeforeCompaction: before,
	}
	if validMeasuredRatio(ratio) {
		rec.Ratio = ratio
		rec.RatioModel = prev.RatioModel
		rec.RatioEstimateTokens = prev.RatioEstimateTokens
		rec.RatioMeasuredTokens = prev.RatioMeasuredTokens
	}
	return WriteLastUsage(agentDir, rec)
}
