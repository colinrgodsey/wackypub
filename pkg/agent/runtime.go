package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"google.golang.org/adk/v2/model"
)

// DefaultHTTPTimeoutSeconds is the default timeout (15 minutes) for HTTP client calls to LLM backends.
const DefaultHTTPTimeoutSeconds = 900

// DefaultTurnDeadlineSeconds bounds a single fallback-level stream (the turn watchdog).
// Six hours: long research/implementation turns are normal agent work, and the watchdog
// exists to convert an infinite wedge - a stream that never terminates, which would
// otherwise hold the session lock for the whole turn - into a named, terminal, backend-named
// error, not to bound legitimate work. Per-agent turnDeadlineSeconds remains the tuning knob
// for tighter bounds.
const DefaultTurnDeadlineSeconds = 21600

// RuntimeConfig represents the agent's runtime.json configuration.
type RuntimeConfig struct {
	// Provider selects the model provider: "openai" (default when Endpoint is set),
	// "gemini" (default when Endpoint is empty), or "anthropic".
	Provider string `json:"provider,omitempty"`

	Endpoint      string `json:"endpoint"`
	Model         string `json:"model"`
	APIKey        string `json:"apiKey"`
	ContextWindow int    `json:"contextWindow"`
	// MaxOutputReserve is the token headroom kept free for the model's reply. The
	// mid-turn budget stop fires at ContextWindow - MaxOutputReserve - safety margin
	// instead of a flat share of the window. Unset or <= 0 selects
	// DefaultMaxOutputReserveTokens.
	MaxOutputReserve int `json:"maxOutputReserve,omitempty"`

	// TimeoutSeconds sets the HTTP client timeout in seconds for API calls to the LLM backend.
	// Defaults to DefaultHTTPTimeoutSeconds (900s / 15 minutes) when unset or <= 0.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// MaxRetries bounds the extra attempts a model client makes after a throttled
	// or failing response. Unset keeps DefaultModelMaxRetries, the count the OpenAI SDK
	// applied before this was operator-tunable; 0 disables retrying entirely.
	MaxRetries *int `json:"maxRetries,omitempty"`
	// RepeatCallLimit caps consecutive identical tool calls (same tool,
	// arguments and result) in one turn. Unset selects
	// DefaultRepeatCallLimit; 0 disables repeat detection.
	RepeatCallLimit *int `json:"repeatCallLimit,omitempty"`
	// MaxRetryDelaySeconds ceilings a single rate-limit wait. The OpenAI-compatible
	// model dependency honors Retry-After with no ceiling at all, so a provider that
	// answers 429 with Retry-After: 300 parks a turn for five minutes per retry. Unset
	// keeps DefaultModelRetryDelayCeiling; 0 retries without sleeping.
	MaxRetryDelaySeconds *int `json:"maxRetryDelaySeconds,omitempty"`
	// RetryAfterFailoverSeconds is the server-requested wait above which a level gives
	// up at once so the fallback chain takes over, rather than retrying an endpoint
	// whose usage window has run out. Unset keeps DefaultRetryAfterFailover (60s). 0
	// disables magnitude fail-over and leaves only the bounded retry budget; a negative
	// value is read as the same intent and warns.
	RetryAfterFailoverSeconds *int `json:"retryAfterFailoverSeconds,omitempty"`

	// TurnDeadlineSeconds bounds a single fallback level's stream via the turn watchdog:
	// if the level's stream does not terminate within the bound, the level fails with a
	// named terminal error naming the backend (zero-text wedges descend to the fallback
	// like any other qualifying failure). Defaults to DefaultTurnDeadlineSeconds (21600s)
	// when unset or <= 0.
	TurnDeadlineSeconds int `json:"turnDeadlineSeconds,omitempty"`

	// Anthropic-specific thinking fields:
	AnthropicThinkingBudgetTokens *int   `json:"anthropicThinkingBudgetTokens,omitempty"`
	AnthropicThinkingEffort       string `json:"anthropicThinkingEffort,omitempty"`
	AnthropicThinkingMode         string `json:"anthropicThinkingMode,omitempty"`

	// Gemini-specific thinking fields:
	GeminiThinkingBudget  *int   `json:"geminiThinkingBudget,omitempty"`
	GeminiThinkingLevel   string `json:"geminiThinkingLevel,omitempty"`
	GeminiIncludeThoughts *bool  `json:"geminiIncludeThoughts,omitempty"`

	// OpenAI / OpenRouter-specific reasoning fields:
	ReasoningEffort          string         `json:"reasoningEffort,omitempty"`
	ReasoningEgress          string         `json:"reasoningEgress,omitempty"`
	ReasoningField           string         `json:"reasoningField,omitempty"`
	SupportsReasoningDetails bool           `json:"supportsReasoningDetails,omitempty"`
	ExtraBody                map[string]any `json:"extraBody,omitempty"`

	// ExtraHeaders overrides the default identifying HTTP headers
	// (X-Title, HTTP-Referer) sent on every request - a key present here
	// replaces the default of the same name. See D43.
	ExtraHeaders map[string]string `json:"extraHeaders,omitempty"`

	// Generic thinking aliases (fallback if provider-specific fields are unset):
	ThinkingBudgetTokens *int   `json:"thinkingBudgetTokens,omitempty"`
	ThinkingEffort       string `json:"thinkingEffort,omitempty"`
	ThinkingMode         string `json:"thinkingMode,omitempty"`

	// PreserveThinking should be set for backends that resend and bill for
	// prior reasoning/thinking text on every turn (e.g. Kimi K2 Thinking,
	// DeepSeek V4 thinking mode, or any provider used with reasoning egress
	// enabled). When true, EstimateTokens includes Thought-marked part text
	// in its count, since that text is actually replayed to the model on
	// every subsequent request and consumes real context budget. Leave false
	// for backends that drop or ignore reasoning_content in history by
	// default (e.g. Qwen3), where thinking never counts toward future
	// requests' token usage.
	PreserveThinking bool `json:"preserveThinking,omitempty"`

	// MaxImageDimension gates "wackypub agent <id> add-media" (D47): the
	// longer side, in pixels, an attached image is downscaled to fit (never
	// upscaled). Absent or <= 0 means image attachments are rejected outright
	// - image support is opt-in per agent, not on by default.
	MaxImageDimension int `json:"maxImageDimension,omitempty"`

	// MaxAutoContinuations limits auto-continuation turns for this agent (D88).
	// When unset, defaults to DefaultMaxAutoContinuations (4) or DefaultMaxAutoContinuationsA2A (2) for A2A turns.
	MaxAutoContinuations *int `json:"maxAutoContinuations,omitempty"`
	// MaxAutoContinuationsImages limits image-queue auto-continuation turns for this
	// agent (D88). Image-queue continuations draw from this budget, not the general
	// MaxAutoContinuations budget. When unset, defaults to the agent maxToolTurns: every
	// action a turn can take is an image load, so the budget structurally covers one full
	// turn of image work.
	MaxAutoContinuationsImages *int `json:"maxAutoContinuationsImages,omitempty"`

	// DisableAutoContinuation disables automatic continuation turns (D88).
	DisableAutoContinuation bool `json:"disableAutoContinuation,omitempty"`

	// Fallback is an optional fully-specified RuntimeConfig used when the primary
	// backend fails with a qualifying error (transport, 429-after-retries, 5xx) at turn
	// setup before any text has been yielded. Each level is self-describing - no sparse
	// inheritance - and may itself carry a Fallback, giving a recursive failover chain.
	// Validated at load time: depth capped at MaxFallbackDepth, cycles rejected.
	Fallback *RuntimeConfig `json:"fallback,omitempty"`
}

// TurnDeadline returns the effective turn-watchdog bound for this level.
func (c *RuntimeConfig) TurnDeadline() time.Duration {
	if c.TurnDeadlineSeconds > 0 {
		return time.Duration(c.TurnDeadlineSeconds) * time.Second
	}
	return DefaultTurnDeadlineSeconds * time.Second
}

// MaxFallbackDepth caps how deeply a runtime.json fallback chain may nest. Inline JSON
// nesting makes true cycles structurally impossible (a config can only embed its children),
// so the caps guards pathological hand-edits and bounds the failover fan-out.
const MaxFallbackDepth = 4

// DefaultRuntimeJSON holds examples/runtimes/openrouter-auto.json's content (D74).
//
// Set from main.go, which embeds examples/runtimes/openrouter-auto.json and assigns
// it here before cmd.Execute() runs - mirrors DefaultCompactMD (D45), required because
// examples/ isn't reachable by a //go:embed directive living in pkg/agent.
// Tests populate this themselves (see TestMain in test files) or via direct assignment.
var DefaultRuntimeJSON string

// LoadRuntimeConfig reads and unmarshals runtime.json for an agent.
// Loads workspace root and per-agent .env files, expands environment variables (${VAR} / $VAR) in runtime.json data,
// and handles symlinks transparently using os.ReadFile / filepath.EvalSymlinks.
// Falls back to DefaultRuntimeJSON (bundled openrouter-auto) when runtime.json is absent (D74).
func LoadRuntimeConfig(agentDir string) (*RuntimeConfig, error) {
	// 0. Load root and per-agent .env files for this agent's expansion only.
	dotEnv, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load agent .env: %w", err)
	}

	runtimePath := filepath.Join(agentDir, "runtime.json")

	// Resolve symlink if runtimePath is a symlink
	realPath, err := filepath.EvalSymlinks(runtimePath)
	if err != nil {
		if os.IsNotExist(err) {
			// If missing, check if runtimePath itself exists (in case EvalSymlinks failed because dest is missing)
			realPath = runtimePath
		} else {
			realPath = runtimePath
		}
	}

	data, err := os.ReadFile(realPath)
	usingDefault := false
	if err != nil {
		if os.IsNotExist(err) && DefaultRuntimeJSON != "" {
			data = []byte(DefaultRuntimeJSON)
			usingDefault = true
		} else {
			return nil, fmt.Errorf("failed to read runtime config from %s: %w", runtimePath, err)
		}
	}

	// Expand environment variables (${VAR} / $VAR) in runtime.json data
	expandedData := expandEnvWithOverlays(string(data), dotEnv)

	var cfg RuntimeConfig
	if err := json.Unmarshal([]byte(expandedData), &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse runtime.json at %s: %w", runtimePath, err)
	}

	if usingDefault && cfg.APIKey == "" {
		return nil, fmt.Errorf("no runtime.json found for agent in %s; using bundled default openrouter-auto configuration, but OPENROUTER_API_KEY is not set (see examples/runtimes/README.md for setup instructions)", agentDir)
	}

	normalizeProviderDefaults(&cfg)
	if err := validateFallbackChain(&cfg); err != nil {
		return nil, fmt.Errorf("invalid runtime.json at %s: %w", runtimePath, err)
	}

	return &cfg, nil
}

// normalizeProviderDefaults applies the provider defaulting rule to a config and each of
// its recursive fallback levels. Fallback levels are fully-specified configs, but the
// "endpoint set => openai, else gemini" shorthand is still honored per level so a fallback
// does not silently inherit the root provider.
func normalizeProviderDefaults(cfg *RuntimeConfig) {
	for cur := cfg; cur != nil; cur = cur.Fallback {
		provider := strings.ToLower(strings.TrimSpace(cur.Provider))
		if provider == "" {
			if cur.Endpoint != "" {
				provider = "openai"
			} else {
				provider = "gemini"
			}
		}
		cur.Provider = provider
	}
}

// validateFallbackChain walks the nested fallback pointers, enforcing the depth cap.
// Called at load time so a broken chain fails fast instead of at turn setup. Inline JSON
// nesting makes true pointer cycles structurally impossible (each unmarshaled level is a
// distinct object that can only embed its children), so the depth cap is the guard.
func validateFallbackChain(cfg *RuntimeConfig) error {
	depth := 0
	for cur := cfg; cur != nil; cur = cur.Fallback {
		if depth > MaxFallbackDepth {
			return fmt.Errorf("runtime fallback chain exceeds maximum depth %d: nested fallback at level %d", MaxFallbackDepth, depth)
		}
		depth++
	}
	return nil
}

// FallbackChain returns the ordered list of runtime configs to attempt for one turn:
// the primary first, then each nested fallback in depth order. Always non-empty (holds
// at least the receiver). Each element is fully-specified; no inheritance is applied.
func (c *RuntimeConfig) FallbackChain() []*RuntimeConfig {
	var chain []*RuntimeConfig
	for cur := c; cur != nil; cur = cur.Fallback {
		chain = append(chain, cur)
	}
	return chain
}

// IsQualifyingFallbackError reports whether a turn setup/generation error may flip to the
// next runtime fallback backend. Qualifying classes: transport failures (connection refused,
// timeout, DNS), 429-after-retries, and 5xx server errors. Explicitly NOT qualifying: 401/403
// auth failures (fallback would repeat them or mask credential rot - fail loud) and empty
// model output (a quality judgment, not an availability signal).
// urlRegex matches URL/address forms inside an error message so status-code
// substrings inside them (scheme, host, ephemeral port) cannot misclassify the
// error as another status. Two classes of bug: (1) httptest ports containing
// "401"/"403"/"429"/5xx digits rejected genuinely qualifying 429/503 fallback
// errors when they sat in a quoted URL; (2) the SAME digits in the bare
// address inside a net/http dial error ("dial tcp 127.0.0.1:40173: connect:
// connection refused") are NOT inside a quoted URL and leaked into the checks,
// flipping a qualifying transport error into a false auth error.
//
// Addressed forms: quoted URLs, scheme URLs, bare IPv4:port, bracketed IPv6:port,
// and localhost[.]localdomain:port / localhost:port.
var urlRegex = regexp.MustCompile(`\"https?://[^\"]+\"|https?://[^\s\"]+|\d{1,3}(\.\d{1,3}){3}:\d+|\[[a-fA-F0-9:]+\]:\d+|localhost[.]localdomain:\d+|localhost:\d+`)

func IsQualifyingFallbackError(err error) bool {
	if err == nil {
		return false
	}
	// openai-go 3.71+ stopped putting the provider message into Error(), but the
	// structured error still carries the HTTP status code. Classify by that first
	// so a real adapter error is decided on the field the server actually set,
	// and fall back to the formatted text for non-OpenAI errors.
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr != nil && apiErr.StatusCode != 0 {
		switch {
		case apiErr.StatusCode == http.StatusTooManyRequests:
			return true
		case apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden:
			return false
		case apiErr.StatusCode >= 500 && apiErr.StatusCode <= 599:
			return true
		}
	}
	msg := strings.ToLower(err.Error())

	// Strip URL/address forms before numeric checks: httptest picks ephemeral ports
	// that can contain the digits of another status code (:44017 contains "401"),
	// and net/http dial errors carry the same digits in a bare address
	// ("dial tcp 127.0.0.1:40173"). Either embedded form would otherwise
	// misclassify a genuinely qualifying transport/429/5xx error as an auth error.
	msg = urlRegex.ReplaceAllString(msg, " ")

	// Non-qualifying checks first so a message containing both "401" and "connection"
	// (e.g. a proxy 401 wrapping a dial failure) never flips.
	if strings.Contains(msg, "unauthorized") || strings.Contains(msg, "authentication") ||
		strings.Contains(msg, "invalid api key") || strings.Contains(msg, "401") ||
		strings.Contains(msg, "403") ||
		strings.Contains(msg, "empty response from agent") {
		return false
	}

	// Transport: refused, reset, timeout, DNS, handshake, unreachable.
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "no such host") || strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "tls handshake") || strings.Contains(msg, "read: connection") ||
		strings.Contains(msg, "write: connection") || strings.Contains(msg, "lookup ") ||
		strings.Contains(msg, "eof") || strings.Contains(msg, "connection closed") ||
		strings.Contains(msg, "http: connection has been closed") {
		return true
	}

	// Rate limit after retries: 429 is conventionally the qualifying marker.
	if strings.Contains(msg, "429") || strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "too many requests") {
		return true
	}

	// 5xx server errors.
	for _, code := range []string{"500", "501", "502", "503", "504", "505", "507", "508"} {
		if strings.Contains(msg, code) {
			return true
		}
	}

	return false
}

// isRateLimitError reports whether err is a quota/rate-limit-class error: HTTP
// 429 (preferred via the structured OpenAI error when available) or the textual
// markers. Transport failures and 5xx are NOT rate limits - they may be
// transient, so they must not seed a failed-until window.
func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr != nil && apiErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	// Strip URL/address forms before numeric checks, exactly like
	// IsQualifyingFallbackError: ephemeral ports and dial errors carry stray
	// digits (":44291"), so a transport error must not read as a rate limit.
	msg := urlRegex.ReplaceAllString(strings.ToLower(err.Error()), " ")
	return strings.Contains(msg, "429") || strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "too many requests")
}

// LoadRuntimeConfigFile reads and unmarshals a RuntimeConfig from an explicit file path (D84).
// Resolves symlinks, expands environment variables (${VAR} / $VAR), and sets default provider.
// Returns an error if the file is absent, unreadable, or invalid JSON (no bundled-default fallback).
func LoadRuntimeConfigFile(path string) (*RuntimeConfig, error) {
	return loadRuntimeConfigFileWithOverlays(path)
}

func loadRuntimeConfigFileWithOverlays(path string, overlays ...map[string]string) (*RuntimeConfig, error) {
	if path == "" {
		return nil, fmt.Errorf("failed to read runtime config file: path cannot be empty")
	}

	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		realPath = path
	}

	data, err := os.ReadFile(realPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read runtime config file: %w", err)
	}

	expandedData := expandEnvWithOverlays(string(data), overlays...)

	var cfg RuntimeConfig
	if err := json.Unmarshal([]byte(expandedData), &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse runtime config file: %w", err)
	}

	normalizeProviderDefaults(&cfg)
	if err := validateFallbackChain(&cfg); err != nil {
		return nil, fmt.Errorf("invalid runtime config at %s: %w", path, err)
	}

	return &cfg, nil
}

// NewModelForRuntime initializes an ADK model.LLM adapter according to runtimeCfg.Provider.
func NewModelForRuntime(ctx context.Context, runtimeCfg *RuntimeConfig, agentID string) (model.LLM, error) {
	return newModelForRuntime(ctx, runtimeCfg, agentID, nil)
}

func newModelForRuntime(ctx context.Context, runtimeCfg *RuntimeConfig, agentID string, dotEnv map[string]string) (model.LLM, error) {
	if runtimeCfg == nil {
		return nil, fmt.Errorf("runtime config cannot be nil")
	}

	switch runtimeCfg.Provider {
	case "anthropic":
		return NewAnthropicModel(runtimeCfg), nil
	case "openai", "openai-compatible":
		return NewOpenAIModel(runtimeCfg), nil
	case "gemini":
		geminiModel, err := createGeminiModel(ctx, runtimeCfg.Model, runtimeCfg.APIKey, dotEnv)
		if err != nil {
			return nil, fmt.Errorf("failed to create Gemini model for %s: %w", agentID, err)
		}
		return geminiModel, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q in runtime configuration for agent %s (supported: openai, gemini, anthropic)", runtimeCfg.Provider, agentID)
	}
}

// quotaResetTimeLayout is the timestamp format z.ai (and similar providers) embed in 429
// bodies: "Your limit will reset at 2026-09-19 12:14:43". No timezone suffix means the
// provider's local clock; we treat it as UTC for the failed-until window, which is a
// conservative over-estimate of the outage (any offset makes us skip a little longer, never
// less).
const quotaResetTimeLayout = "2006-01-02 15:04:05"

// usecQuotaResetRe matches the two known quota-reset shapes in error text:
//
//	... limit will reset at 2026-09-19 12:14:43 ...
//	... resets at 2026-09-19 12:14:43 ...
var quotaResetRe = regexp.MustCompile(`(?i)reset\s+at\s+(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})`)

// parseQuotaResetHintText scans raw text for a backend-supplied quota reset
// timestamp (e.g. z.ai 429 bodies "Your limit will reset at 2026-09-19 12:14:43",
// or generic "resets at <time>"). Returns (zero time, false) when absent or
// unparseable.
func parseQuotaResetHintText(text string) (time.Time, bool) {
	m := quotaResetRe.FindStringSubmatch(text)
	if len(m) < 2 {
		return time.Time{}, false
	}
	t, perr := time.Parse(quotaResetTimeLayout, m[1])
	if perr != nil {
		return time.Time{}, false
	}
	return t, true
}

// ParseQuotaResetHint extracts a backend-supplied quota reset timestamp from an
// error when present. Newer OpenAI SDK errors keep the provider message in a
// structured field and no longer include it in Error(), so the structured error
// is inspected as well as the formatted text. Returns (zero time, false) when
// absent or unparseable.
func ParseQuotaResetHint(err error) (time.Time, bool) {
	if err == nil {
		return time.Time{}, false
	}
	if t, ok := parseQuotaResetHintText(err.Error()); ok {
		return t, true
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr != nil {
		if t, ok := parseQuotaResetHintText(apiErr.Message); ok {
			return t, true
		}
		if t, ok := parseQuotaResetHintText(apiErr.RawJSON()); ok {
			return t, true
		}
	}
	return time.Time{}, false
}
