package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openai/openai-go/v3"
	"google.golang.org/genai"
)

type compactionOverflowKey struct{}

type ContextOverflowInfo struct {
	ProviderTokens int64
	Estimate       int64
	Reason         string
	Budget         int
	ForceStub      bool
	Scratchpads    map[string]string
}

func detectContextOverflow(err error) (*ContextOverflowInfo, bool) {
	if err == nil {
		return nil, false
	}
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr == nil || apiErr.StatusCode != 400 {
		return nil, false
	}
	code := strings.ToLower(apiErr.Code)
	message := strings.ToLower(apiErr.Message)
	raw := apiErr.RawJSON()
	var payload map[string]any
	_ = json.Unmarshal([]byte(raw), &payload)
	if code == "" {
		code = strings.ToLower(findJSONString(payload, "code"))
	}
	if message == "" {
		message = strings.ToLower(findJSONString(payload, "message"))
	}
	overflow := code == "exceed_context_size_error" || code == "context_length_exceeded" ||
		strings.Contains(message, "maximum context length") || strings.Contains(message, "context length exceeded") ||
		strings.Contains(message, "exceed context size")
	if !overflow {
		return nil, false
	}
	providerTokens := findJSONInt(payload, "n_prompt_tokens")
	if providerTokens == 0 {
		providerTokens = findJSONInt(payload, "n_ctx")
	}
	reason := apiErr.Message
	if reason == "" {
		reason = findJSONString(payload, "message")
	}
	if reason == "" {
		reason = raw
	}
	return &ContextOverflowInfo{
		ProviderTokens: providerTokens,
		Reason:         redactSecretValues(reason),
		Scratchpads:    map[string]string{},
	}, true
}

func findJSONString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	if v, ok := payload[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	for _, v := range payload {
		if nested, ok := v.(map[string]any); ok {
			if s := findJSONString(nested, key); s != "" {
				return s
			}
		}
	}
	return ""
}

func findJSONInt(payload map[string]any, key string) int64 {
	if payload == nil {
		return 0
	}
	if v, ok := payload[key]; ok {
		switch n := v.(type) {
		case float64:
			return int64(n)
		case int:
			return int64(n)
		case int64:
			return n
		case string:
			var parsed int64
			_, _ = fmt.Sscanf(n, "%d", &parsed)
			return parsed
		}
	}
	for _, v := range payload {
		if nested, ok := v.(map[string]any); ok {
			if n := findJSONInt(nested, key); n != 0 {
				return n
			}
		}
	}
	return 0
}

func contextOverflowReason(info *ContextOverflowInfo) string {
	if info == nil {
		return ""
	}
	reason := redactSecretValues(info.Reason)
	return truncateRunesSafe(reason, 500)
}

func contextOverflowRecoveryError(info *ContextOverflowInfo, cause error) error {
	reason := contextOverflowReason(info)
	if reason == "" {
		reason = "provider refused the request"
	}
	if cause != nil {
		return fmt.Errorf("context overflow recovery failed: %s: %w", reason, cause)
	}
	return fmt.Errorf("context overflow recovery failed: %s", reason)
}

func overflowSeedFloor(runtimeCfg *RuntimeConfig) int {
	if runtimeCfg == nil || runtimeCfg.ContextWindow <= 0 {
		return 1
	}
	base := int(float64(runtimeCfg.ContextWindow) * compactionSeedTokenFraction)
	floor := runtimeCfg.ContextWindow / 4
	if floor < 32 {
		floor = 32
	}
	if floor > base {
		floor = base
	}
	if floor < 1 {
		floor = 1
	}
	return floor
}

func overflowSeedBudget(runtimeCfg *RuntimeConfig, info *ContextOverflowInfo) int {
	if runtimeCfg == nil || runtimeCfg.ContextWindow <= 0 {
		return 0
	}
	base := int(float64(runtimeCfg.ContextWindow) * compactionSeedTokenFraction)
	ratio := 2.0
	if info != nil && info.ProviderTokens > 0 && info.Estimate > 0 {
		ratio = float64(info.ProviderTokens) / float64(info.Estimate)
	}
	if ratio < 1 {
		ratio = 1
	}
	budget := int(float64(base) / ratio)
	floor := overflowSeedFloor(runtimeCfg)
	if budget < floor {
		budget = floor
	}
	if budget > base {
		budget = base
	}
	return budget
}

const maxProtectedTurnChars = 200000

func overflowProtectedStart(turns []*genai.Content) int {
	if len(turns) == 0 {
		return 0
	}
	lastModel := -1
	for i, t := range turns {
		if t != nil && t.Role == "model" {
			lastModel = i
		}
	}
	if lastModel == -1 {
		if strings.Contains(ContentText(turns[0]), "<PERSISTENT_MEMORY>") {
			return 1
		}
		return 0
	}
	if hasFunctionCall(turns[lastModel]) {
		return lastModel
	}
	return lastModel + 1
}

func shortenProtectedTurns(agentDir string, turns []*genai.Content, start int, info *ContextOverflowInfo) error {
	if info == nil || start >= len(turns) {
		return nil
	}
	if info.Scratchpads == nil {
		info.Scratchpads = map[string]string{}
	}
	for i := start; i < len(turns); i++ {
		if turns[i] == nil {
			continue
		}
		for j, p := range turns[i].Parts {
			if p == nil {
				continue
			}
			if isTextPart(p) {
				if len(p.Text) <= maxProtectedTurnChars {
					continue
				}
				id, err := protectedScratchpadID(agentDir, p.Text, fmt.Sprintf("%d/%d", i, j), info)
				if err != nil {
					return err
				}
				runes := []rune(p.Text)
				head := string(runes[:1000])
				tail := string(runes[len(runes)-1000:])
				cut := len(runes) - 2000
				p.Text = head + fmt.Sprintf("\n\n[... %d chars cut; full text in scratchpad %s ...]\n\n", cut, id) + tail
				continue
			}
			if p.FunctionResponse != nil {
				if err := shortenStructuredJSON(agentDir, &p.FunctionResponse.Response, "response", i, j, info); err != nil {
					return err
				}
			}
			if p.FunctionCall != nil {
				if err := shortenStructuredJSON(agentDir, &p.FunctionCall.Args, "args", i, j, info); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func protectedScratchpadID(agentDir, text, key string, info *ContextOverflowInfo) (string, error) {
	if id := info.Scratchpads[key]; id != "" {
		return id, nil
	}
	entry, err := CreateScratchpad(agentDir, text, "context-overflow-recovery")
	if err != nil {
		return "", err
	}
	info.Scratchpads[key] = entry.ID
	return entry.ID, nil
}

func shortenStructuredJSON(agentDir string, target *map[string]any, kind string, turn, part int, info *ContextOverflowInfo) error {
	if target == nil || len(*target) == 0 {
		return nil
	}
	data, err := json.Marshal(*target)
	if err != nil || len(data) <= maxProtectedTurnChars {
		return nil
	}
	key := fmt.Sprintf("%d/%d/%s", turn, part, kind)
	id, err := protectedScratchpadID(agentDir, string(data), key, info)
	if err != nil {
		return err
	}
	runes := []rune(string(data))
	head := string(runes[:1000])
	tail := string(runes[len(runes)-1000:])
	cut := len(runes) - 2000
	*target = map[string]any{
		"truncated":     head + fmt.Sprintf("\n\n[... %d chars cut; full text in scratchpad %s ...]\n\n", cut, id) + tail,
		"scratchpad_id": id,
		"cut_chars":     cut,
	}
	return nil
}

func forceStubSeedForOverflow(turns []*genai.Content, maxTokens int) []*genai.Content {
	if len(turns) == 0 || maxTokens <= 0 {
		return turns
	}
	out := make([]*genai.Content, len(turns))
	for i, t := range turns {
		if t == nil {
			continue
		}
		parts := make([]*genai.Part, 0, len(t.Parts))
		for _, p := range t.Parts {
			if p == nil {
				continue
			}
			if isTextPart(p) {
				parts = append(parts, &genai.Part{Text: "[cut]"})
			} else {
				parts = append(parts, &genai.Part{Text: "[drop]"})
			}
		}
		out[i] = &genai.Content{Role: t.Role, Parts: parts}
	}
	return out
}

func compactionNoticeAccounting(turns []*genai.Content, preserveThinking bool) (int, int64) {
	count := 0
	var tokens int64
	for _, t := range turns {
		if t != nil && strings.Contains(ContentText(t), "<COMPACTION_NOTICE>") {
			count++
			tokens += int64(EstimateTokens([]*genai.Content{t}, preserveThinking))
		}
	}
	return count, tokens
}
