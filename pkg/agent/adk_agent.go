package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// DefaultMaxToolTurns is the default cap on consecutive tool-call turns
// within a single GenerateTurn call, used wherever a caller doesn't specify
// one explicitly (the --max-tool-turns CLI flag, AgentSDK.NewSDK, and
// BuildADKAgent/LoadFolderAgent's own <= 0 fallback).
const DefaultMaxToolTurns = 300

// MaxEgressTextPartBytes caps a single TEXT part of a model response at the
// moment it leaves the model layer (D101 P1.3). Intentionally the same size
// as the D101 P0.2 persist cap so a capped part looks byte-for-byte identical
// regardless of which guard fires.
const MaxEgressTextPartBytes = 256 * 1024

// capOversizedEgressResponse returns a shallow copy of llmResponse with every
// oversized TEXT part truncated to the D101 P0.2 head/banner/tail format, or
// nil when no intervention is needed. Only the terminal (non-partial,
// non-error) response is inspected: ADK persists just the non-partial events,
// and a model adapter's streaming accumulator builds the final aggregate
// independently of what a callback returns for partials, so the terminal
// response is the single effective clamp point. UsageMetadata and all other
// fields ride along on the shallow copy untouched; ADK re-wraps a non-nil
// callback return with the original event ID
// (internal/llminternal/base_flow.go:811-815).
// NOTE: If streaming mode (e.g. runconfig.StreamingModeSSE) is ever re-enabled,
// streaming aggregation assumptions must be validated since partial chunks
// (llmResponse.Partial == true) currently bypass clamping.
func capOversizedEgressResponse(llmResponse *model.LLMResponse, llmResponseError error) *model.LLMResponse {
	if llmResponse == nil || llmResponseError != nil || llmResponse.Partial || llmResponse.Content == nil {
		return nil
	}
	oversized := 0
	for _, p := range llmResponse.Content.Parts {
		if isTextPart(p) && len(p.Text) > MaxEgressTextPartBytes {
			oversized++
		}
	}
	if oversized == 0 {
		return nil
	}
	capped := *llmResponse
	content := *llmResponse.Content
	content.Parts = make([]*genai.Part, len(llmResponse.Content.Parts))
	for i, p := range llmResponse.Content.Parts {
		if isTextPart(p) && len(p.Text) > MaxEgressTextPartBytes {
			cloned := *p
			cloned.Text = truncatePersistTextPart(p.Text)
			content.Parts[i] = &cloned
		} else {
			content.Parts[i] = p
		}
	}
	capped.Content = &content
	fmt.Fprintf(os.Stderr, "Warning: capped %d oversized text part(s) in model response at the D101 egress cap (%d bytes).\n", oversized, MaxEgressTextPartBytes)
	return &capped
}

// failureBreakerThreshold is the number of consecutive identical tool failures
// tolerated before the turn is aborted (D101 P1.4).
const failureBreakerThreshold = 10

// DefaultRepeatCallLimit is the per-turn cap on consecutive identical tool
// calls (same tool, arguments and result) when runtime.json sets no
// repeatCallLimit. Polling is legitimate work: a wait loop checking a job
// every few seconds for a minute or more makes dozens of identical calls,
// so the default is deliberately high (30) - well above normal waits -
// while still ending a genuinely stuck turn. Set repeatCallLimit to 0 to
// switch repeat detection off, or to a smaller number to be stricter.
const DefaultRepeatCallLimit = 30

// effectiveRepeatCallLimit resolves the per-agent repeat limit: unset
// selects DefaultRepeatCallLimit, 0 disables detection, any other value is
// taken as the limit.
func effectiveRepeatCallLimit(runtimeCfg *RuntimeConfig) int {
	if runtimeCfg != nil && runtimeCfg.RepeatCallLimit != nil {
		return *runtimeCfg.RepeatCallLimit
	}
	return DefaultRepeatCallLimit
}

// repeatSignature fingerprints one tool call exactly: tool name, canonical
// arguments, and the exact result (or exact error text when the call
// failed). Any difference in any component is a different signature.
func repeatSignature(toolName string, args, result map[string]any, err error) string {
	if err != nil {
		return fmt.Sprintf("%s|%s|err:%s", toolName, canonicalArgsHash(args), err.Error())
	}
	b, merr := json.Marshal(result)
	if merr != nil {
		b = []byte(fmt.Sprintf("%v", result))
	}
	h := sha256.Sum256(b)
	return fmt.Sprintf("%s|%s|%x", toolName, canonicalArgsHash(args), h)
}

// noteRepeatCall records one completed tool call in the tracker's repeat
// streak. When the streak reaches the note threshold it annotates the
// result map in place with a short neutral "note" field and reports true;
// the callback then returns nil, nil so later callbacks (tool-call
// visibility) still run and the finished call is reported. Failed calls
// never get a note - the error must reach the model untouched. When the
// streak reaches the limit it trips the tracker and the next
// BeforeModelCallbacks ends the turn. A different signature resets the
// streak.
func noteRepeatCall(tracker *TurnUsageTracker, toolName string, args, result map[string]any, err error, limit int) bool {
	if tracker == nil || limit <= 0 {
		return false
	}
	sig := repeatSignature(toolName, args, result, err)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.RepeatTripped {
		return false
	}
	if sig == tracker.RepeatSignature {
		tracker.RepeatCount++
	} else {
		tracker.RepeatSignature = sig
		tracker.RepeatCount = 1
		tracker.RepeatNoted = false
	}
	if tracker.RepeatCount >= limit {
		tracker.RepeatTripped = true
		tracker.RepeatMessage = fmt.Sprintf("the same tool call was repeated %d times in a row with the same result", tracker.RepeatCount)
		return false
	}
	if err != nil || result == nil {
		return false
	}
	noteThreshold := limit / 2
	if noteThreshold < 2 {
		noteThreshold = 2
	}
	if tracker.RepeatCount == noteThreshold && !tracker.RepeatNoted {
		tracker.RepeatNoted = true
		result["note"] = fmt.Sprintf("this call gave the same result %d times in a row", tracker.RepeatCount)
		return true
	}
	return false
}

// failureSnippet collapses whitespace and rune-safely shortens an error to a
// single-line snippet suitable for user-visible abort messages.
func failureSnippet(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200]) + "..."
	}
	return s
}

var (
	uuidRegex   = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	hexRegex    = regexp.MustCompile(`(?i)(?:0x[0-9a-f]+|\b[0-9a-f]{8,}\b)`)
	pathRegex   = regexp.MustCompile(`/(?:[a-zA-Z0-9_.-]+/)+[a-zA-Z0-9_.-]*`)
	digitsRegex = regexp.MustCompile(`[0-9]+`)
)

// normalizeError normalizes error text by collapsing volatile runtime tokens (UUIDs, hex strings,
// absolute paths, and digit runs) into placeholder tokens and canonicalizing whitespace.
// This serves as the secondary signal in breaker fingerprinting: errors with varying
// runtime tokens (e.g. timestamps, request IDs, PIDs, temp paths) normalize to the
// same signature so loop patterns are reliably caught.
func normalizeError(msg string) string {
	s := uuidRegex.ReplaceAllString(msg, "<UUID>")
	s = hexRegex.ReplaceAllString(s, "<HEX>")
	s = pathRegex.ReplaceAllString(s, "<PATH>")
	s = digitsRegex.ReplaceAllString(s, "<NUM>")
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// canonicalArgsHash computes a SHA-256 hash of the canonical JSON representation
// of the tool arguments. json.Marshal deterministically sorts map keys lexicographically.
// This serves as the primary key in breaker fingerprinting so that retries with
// distinct arguments do not trip the breaker.
func canonicalArgsHash(args map[string]any) string {
	if len(args) == 0 {
		h := sha256.Sum256([]byte("{}"))
		return hex.EncodeToString(h[:])
	}
	b, err := json.Marshal(args)
	if err != nil {
		b = []byte(fmt.Sprintf("%v", args))
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// computeFailureSignature builds the composite fingerprint per spec:
// Primary key: tool name + sha256(canonical args)
// Secondary signal: normalized error text (collapsing numbers, hex, UUIDs, paths)
// Reasoning:
//  1. Primary key ensures that genuine retries varying arguments (e.g. searching
//     different paths or running different commands) never trip the breaker, even
//     if the underlying system returns identical generic errors ("no such file or directory").
//  2. Secondary signal ensures that varying runtime artifacts (timestamps, pids,
//     durations, uuids) do not disguise repeated identical failures and evade the breaker,
//     while still distinguishing between completely different categories of error.
func computeFailureSignature(toolName string, args map[string]any, err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%s|%s|%s", toolName, canonicalArgsHash(args), normalizeError(err.Error()))
}

// isSchemaValidationError reports whether err is an argument/schema validation
// failure emitted by jsonschema-go or ADK's argument converter. These errors
// indicate the model generated arguments violating the tool's parameter schema
// (e.g. missing required properties or wrong types), which the model will
// deterministically repeat.
func isSchemaValidationError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	// jsonschema-go emits "required: missing properties: %q" or "dependentRequired: missing properties"
	if strings.Contains(lower, "missing properties") {
		return true
	}
	if strings.Contains(lower, "jsonschema") || strings.Contains(lower, "schema validation") {
		return true
	}
	// Scoped argument requirement validation (avoids bare "is required" which matches ADK internal errors)
	if (strings.Contains(lower, "argument") || strings.Contains(lower, "parameter") || strings.Contains(lower, "properties")) &&
		(strings.Contains(lower, "is required") || strings.Contains(lower, "missing required")) {
		return true
	}
	return false
}

// recordConsecutiveToolFailure feeds one tool failure into the turn-scoped
// circuit breaker (D101 P1.4). A schema-validation-shaped error aborts immediately (K=1) -
// the model will deterministically repeat it. Any other failure aborts only after
// failureBreakerThreshold consecutive identical failures (same tool, same canonical args,
// same normalized error) (K=3), so transient errors and varied retries still get their
// chances. Detection lives here, in the ADK tool-error callback, not in individual tool
// implementations. Access to tracker is mutex-synchronized for thread safety under ADK's
// concurrent tool execution goroutines.
func recordConsecutiveToolFailure(tracker *TurnUsageTracker, toolName string, args map[string]any, err error) {
	if tracker == nil || err == nil {
		return
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	if tracker.FailureBreakerTripped {
		return
	}

	sig := computeFailureSignature(toolName, args, err)
	if isSchemaValidationError(err) {
		// D110: route schema-validation errors through the same K=failureBreakerThreshold
		// counter as general failures, instead of aborting immediately. The previous
		// K=1 behavior aborted turns on planning-phase skeleton tool calls (just the
		// tool name, no args) which the model could not recover from. K=10 still
		// catches a model genuinely stuck on the same broken call.
		tracker.ConsecutiveFailureSignature = sig
		tracker.ConsecutiveFailureCount++
		if tracker.ConsecutiveFailureCount >= failureBreakerThreshold {
			tracker.FailureBreakerTripped = true
			tracker.FailureBreakerMessage = fmt.Sprintf("Tool %q failed schema validation %d consecutive times - aborting turn.", toolName, tracker.ConsecutiveFailureCount)
			fmt.Fprintf(os.Stderr, "Warning: %s\n", tracker.FailureBreakerMessage)
			return
		}
		fmt.Fprintf(os.Stderr, "Warning: Tool %q failed schema validation (attempt %d/%d) - continuing.\n", toolName, tracker.ConsecutiveFailureCount, failureBreakerThreshold)
		return
	}
	if sig == tracker.ConsecutiveFailureSignature {
		tracker.ConsecutiveFailureCount++
	} else {
		tracker.ConsecutiveFailureSignature = sig
		tracker.ConsecutiveFailureCount = 1
	}
	if tracker.ConsecutiveFailureCount >= failureBreakerThreshold {
		tracker.FailureBreakerTripped = true
		tracker.FailureBreakerMessage = fmt.Sprintf("Tool %q failed %d consecutive times with an identical error (%s) - aborting turn instead of retrying.", toolName, tracker.ConsecutiveFailureCount, failureSnippet(err))
		fmt.Fprintf(os.Stderr, "Warning: %s\n", tracker.FailureBreakerMessage)
	}
}

// resetConsecutiveToolFailure clears consecutive failure tracking on a successful tool execution (D101 P1.4).
func resetConsecutiveToolFailure(tracker *TurnUsageTracker) {
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.ConsecutiveFailureSignature = ""
	tracker.ConsecutiveFailureCount = 0
}

// CreateGeminiModel instantiates a native Gemini LLM model using Google ADK model package.
func CreateGeminiModel(ctx context.Context, modelName string, apiKey string) (model.LLM, error) {
	return createGeminiModel(ctx, modelName, apiKey, nil)
}

func createGeminiModel(ctx context.Context, modelName string, apiKey string, dotEnv map[string]string) (model.LLM, error) {
	if modelName == "" {
		modelName = "gemini-2.5-flash"
	}

	clientCfg := geminiClientConfig(apiKey, dotEnv)
	if clientCfg.APIKey == "" && geminiAPIKeyUnset(dotEnv) {
		return nil, fmt.Errorf("api key is required for Google AI backend")
	}
	llmModel, err := gemini.NewModel(ctx, modelName, clientCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize ADK Gemini model %q: %w", modelName, err)
	}

	return llmModel, nil
}

func geminiAPIKeyUnset(dotEnv map[string]string) bool {
	return dotEnv["GOOGLE_API_KEY"] == dotEnvUnsetValue || dotEnv["GEMINI_API_KEY"] == dotEnvUnsetValue
}

func geminiClientConfig(apiKey string, dotEnv map[string]string) *genai.ClientConfig {
	if apiKey == "" {
		googleKey := envValueWithOverlays([]map[string]string{dotEnv}, "GOOGLE_API_KEY")
		geminiKey := envValueWithOverlays([]map[string]string{dotEnv}, "GEMINI_API_KEY")
		if googleKey != "" {
			apiKey = googleKey
		} else {
			apiKey = geminiKey
		}
	}
	clientCfg := &genai.ClientConfig{}
	if apiKey != "" {
		clientCfg.APIKey = apiKey
	}
	return clientCfg
}

// convertThinkingLevel maps a string effort level ("low", "medium", "high", "minimal") to genai.ThinkingLevel.
func convertThinkingLevel(level string) genai.ThinkingLevel {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "MINIMAL":
		return genai.ThinkingLevelMinimal
	case "LOW":
		return genai.ThinkingLevelLow
	case "MEDIUM":
		return genai.ThinkingLevelMedium
	case "HIGH", "MAX":
		return genai.ThinkingLevelHigh
	default:
		return genai.ThinkingLevelUnspecified
	}
}

func getGeminiThinkingConfig(cfg *RuntimeConfig) (*genai.ThinkingConfig, error) {
	if cfg == nil || cfg.Provider != "gemini" {
		return nil, nil
	}

	budget := cfg.GeminiThinkingBudget
	if budget == nil {
		budget = cfg.ThinkingBudgetTokens
	}

	level := cfg.GeminiThinkingLevel
	if level == "" {
		level = cfg.ThinkingEffort
	}

	// Gemini's API rejects a request that sets both - "You can only set only
	// one of thinking budget and thinking level." Fail loudly here instead
	// of silently picking one: a runtime.json with both set is a config
	// mistake worth surfacing, not something to guess through.
	if budget != nil && level != "" {
		return nil, fmt.Errorf("runtime.json sets both geminiThinkingBudget/thinkingBudgetTokens and geminiThinkingLevel/thinkingEffort - Gemini only accepts one, set only one of them")
	}

	if budget == nil && level == "" && cfg.GeminiIncludeThoughts == nil {
		return nil, nil
	}

	include := true
	if cfg.GeminiIncludeThoughts != nil {
		include = *cfg.GeminiIncludeThoughts
	}

	tc := &genai.ThinkingConfig{
		IncludeThoughts: include,
	}
	if budget != nil {
		b := int32(*budget)
		tc.ThinkingBudget = &b
	}
	if level != "" {
		tc.ThinkingLevel = convertThinkingLevel(level)
	}
	return tc, nil
}

// TurnUsageTracker tracks real provider token usage and model call counts across model calls within an agent turn (D68, D77).
// All field mutations and reads during agent execution are synchronized via mu for thread safety under concurrent ADK tool execution.
type TurnUsageTracker struct {
	mu sync.Mutex

	ModelCalls                int
	LastPromptTokens          int32
	LastCandidatesTokens      int32
	LastTotalTokens           int32
	LastUsageMetadata         *genai.GenerateContentResponseUsageMetadata
	StoppedEarlyForCompaction bool
	Overflow                  *ContextOverflowInfo
	DisableAutoContinuation   bool
	MaxToolTurnsHit           bool
	TurnStartedAt             time.Time

	// Exact-repeat tracking: consecutive calls with the same tool, arguments
	// and result. Distinct from the failure breaker, which only covers errors.
	RepeatSignature string
	RepeatCount     int
	RepeatNoted     bool
	RepeatTripped   bool
	RepeatMessage   string

	// Consecutive-identical-failure circuit breaker state (D101 P1.4), reset per turn.
	ConsecutiveFailureSignature string
	ConsecutiveFailureCount     int
	FailureBreakerTripped       bool
	FailureBreakerMessage       string
}

// BreakerState returns a thread-safe snapshot of the circuit breaker fields.
func (t *TurnUsageTracker) BreakerState() (tripped bool, message string, count int, signature string) {
	if t == nil {
		return false, "", 0, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.FailureBreakerTripped, t.FailureBreakerMessage, t.ConsecutiveFailureCount, t.ConsecutiveFailureSignature
}

// LastUsage returns a locked snapshot of the last provider-reported prompt,
// candidates and total token counts, for callers that must not read the
// fields directly while a turn may be running.
func (t *TurnUsageTracker) LastUsage() (promptTokens, candidatesTokens, totalTokens int32) {
	if t == nil {
		return 0, 0, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.LastPromptTokens, t.LastCandidatesTokens, t.LastTotalTokens
}

// Reset clears turn usage and call count before starting a new turn or compaction pass.
func (t *TurnUsageTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ModelCalls = 0
	t.LastPromptTokens = 0
	t.LastCandidatesTokens = 0
	t.LastTotalTokens = 0
	t.LastUsageMetadata = nil
	t.StoppedEarlyForCompaction = false
	t.Overflow = nil
	t.MaxToolTurnsHit = false
	t.TurnStartedAt = time.Now()
	t.ConsecutiveFailureSignature = ""
	t.ConsecutiveFailureCount = 0
	t.FailureBreakerTripped = false
	t.FailureBreakerMessage = ""
	t.RepeatSignature = ""
	t.RepeatCount = 0
	t.RepeatNoted = false
	t.RepeatTripped = false
	t.RepeatMessage = ""
}

// BuildADKAgentWithConfigAndTracker constructs a Google ADK LLMAgent for an agent directory, applying RuntimeConfig settings and tracking turn usage.
func BuildADKAgentWithConfigAndTracker(agentID string, renderedPrompt string, maxToolTurns int, runtimeCfg *RuntimeConfig, llmModel model.LLM, agentDir string, tracker *TurnUsageTracker, tools ...tool.Tool) (agent.Agent, error) {
	return buildADKAgentWithConfigAndTracker(agentID, renderedPrompt, maxToolTurns, runtimeCfg, llmModel, agentDir, tracker, nil, nil, nil, false, tools...)
}

// BuildADKAgentWithConfigAndTrackerWithSink is the normal builder with tool-call visibility:
// BeforeToolCallback announces (tool_call) and AfterToolCallback reports (tool_call_update)
// for every real tool invocation, writing redacted summaries into the sink.
func BuildADKAgentWithConfigAndTrackerWithSink(agentID string, renderedPrompt string, maxToolTurns int, runtimeCfg *RuntimeConfig, llmModel model.LLM, agentDir string, tracker *TurnUsageTracker, sink *ToolEventSink, tools ...tool.Tool) (agent.Agent, error) {
	return buildADKAgentWithConfigAndTracker(agentID, renderedPrompt, maxToolTurns, runtimeCfg, llmModel, agentDir, tracker, sink, nil, nil, false, tools...)
}

func BuildADKAgentWithConfigAndTrackerForCompaction(agentID string, renderedPrompt string, maxToolTurns int, runtimeCfg *RuntimeConfig, llmModel model.LLM, agentDir string, tracker *TurnUsageTracker, deniedCalls *int64, tools ...tool.Tool) (agent.Agent, error) {
	return buildADKAgentWithConfigAndTracker(agentID, renderedPrompt, maxToolTurns, runtimeCfg, llmModel, agentDir, tracker, nil, []llmagent.BeforeToolCallback{
		func(ctx agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
			if deniedCalls != nil {
				atomic.AddInt64(deniedCalls, 1)
			}
			return map[string]any{"result": "denied: tools are unavailable during compaction"}, nil
		},
	}, nil, true, tools...)
}

// BuildADKAgentWithConfigAndTrackerForCompactionWithSink is the compaction variant with a
// ToolEventSink: the deny callback emits a tool_call announce + denied update so compaction
// and aside turns are protocol-visible exactly like real invocations (uniformity over
// special-casing; aside rides the same path, denied-only).
func BuildADKAgentWithConfigAndTrackerForCompactionWithSink(agentID string, renderedPrompt string, maxToolTurns int, runtimeCfg *RuntimeConfig, llmModel model.LLM, agentDir string, tracker *TurnUsageTracker, deniedCalls *int64, sink *ToolEventSink, tools ...tool.Tool) (agent.Agent, error) {
	// Deliberately pass nil sink to the internal builder: its generic visibility machinery
	// would double-emit (visibilityBefore/After around the deny callback on top of the deny
	// closure's own announce+update). The deny closure is the sole emitter for this path.
	return buildADKAgentWithConfigAndTracker(agentID, renderedPrompt, maxToolTurns, runtimeCfg, llmModel, agentDir, tracker, nil, []llmagent.BeforeToolCallback{
		func(ctx agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
			if sink != nil {
				name := ""
				if t != nil {
					name = t.Name()
				}
				callID := sink.Announce(name, buildArgsSummary(args), true)
				sink.Update(callID, name, string(ToolEventStatusDenied), 0, "denied: tools are unavailable during compaction", "")
			}
			if deniedCalls != nil {
				atomic.AddInt64(deniedCalls, 1)
			}
			return map[string]any{"result": "denied: tools are unavailable during compaction"}, nil
		},
	}, nil, true, tools...)
}

// toolInvocationSig returns a stable signature for a tool invocation so the announce (Before
// callback) and the outcome (After callback) pair correctly even when base_flow interleaves
// several tool calls from one model response. encoding/json sorts map keys, so Marshal(args)
// is canonical for the args component.
func toolInvocationSig(name string, args map[string]any) string {
	data, err := json.Marshal(args)
	if err != nil {
		data = []byte("<unmarshalable>")
	}
	h := fnv.New32a()
	// hash.Hash.Write cannot fail, so there is nothing to check on this trio.
	_, _ = h.Write([]byte(name))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(data)
	return fmt.Sprintf("%s:%08x", name, h.Sum32())
}

func buildADKAgentWithConfigAndTracker(agentID string, renderedPrompt string, maxToolTurns int, runtimeCfg *RuntimeConfig, llmModel model.LLM, agentDir string, tracker *TurnUsageTracker, sink *ToolEventSink, beforeToolCallbacks []llmagent.BeforeToolCallback, afterToolCallbacks []llmagent.AfterToolCallback, isCompaction bool, tools ...tool.Tool) (agent.Agent, error) {
	if maxToolTurns <= 0 {
		maxToolTurns = DefaultMaxToolTurns
	}

	if tracker == nil {
		tracker = &TurnUsageTracker{}
	}

	thinkingConfig, err := getGeminiThinkingConfig(runtimeCfg)
	if err != nil {
		return nil, fmt.Errorf("invalid thinking config for agent %q: %w", agentID, err)
	}

	// Always keep the consecutive-failure reset wired to AfterToolCallback (D101 P1.4:
	// a successful tool run clears the failure breaker even when no visibility sink is used).
	repeatLimit := effectiveRepeatCallLimit(runtimeCfg)
	afterToolCallbacks = append([]llmagent.AfterToolCallback{func(ctx agent.Context, t tool.Tool, args, result map[string]any, err error) (map[string]any, error) {
		if err == nil && tracker != nil {
			resetConsecutiveToolFailure(tracker)
		}
		if !isCompaction && tracker != nil && repeatLimit > 0 && t != nil {
			// Annotate in place and return nil, nil: a non-nil return would
			// stop the callback chain and hide the finished call from the
			// visibility callbacks that run after this one.
			_ = noteRepeatCall(tracker, t.Name(), args, result, err, repeatLimit)
		}
		return nil, nil
	}}, afterToolCallbacks...)

	// Tool-call visibility (D112): when a sink is provided, every real tool invocation emits
	// a tool_call announce (BeforeToolCallback) before execution and a tool_call_update
	// (AfterToolCallback) after outcome. Only redacted summaries travel; full args/results
	// stay on disk. Note the pairing: a single pending slot is NOT enough - base_flow can
	// interleave multiple tool invocations from one model response (batch functionCalls in a
	// single part set, or long-running/asynchronous tools), so a plain last-write-wins slot
	// attributes completions to the wrong call (empty or swapped call_id). Each Before pushes
	// its call_id onto a FIFO keyed by the invocation signature (name + canonical args); the
	// matching After pops the front. FIFO pairing stays correct for same-signature fan-out.
	if sink != nil {
		var pendingMu sync.Mutex
		pendingBySig := make(map[string][]string)
		visibilityBefore := llmagent.BeforeToolCallback(func(ctx agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
			name := ""
			if t != nil {
				name = t.Name()
			}
			callID := sink.Announce(name, buildArgsSummary(args), false)
			sig := toolInvocationSig(name, args)
			pendingMu.Lock()
			pendingBySig[sig] = append(pendingBySig[sig], callID)
			pendingMu.Unlock()
			return nil, nil
		})
		visibilityAfter := llmagent.AfterToolCallback(func(ctx agent.Context, t tool.Tool, args, result map[string]any, err error) (map[string]any, error) {
			name := ""
			if t != nil {
				name = t.Name()
			}
			sig := toolInvocationSig(name, args)
			pendingMu.Lock()
			queue := pendingBySig[sig]
			var callID string
			if len(queue) > 0 {
				callID = queue[0]
				if len(queue) == 1 {
					delete(pendingBySig, sig)
				} else {
					pendingBySig[sig] = queue[1:]
				}
			}
			pendingMu.Unlock()
			status := string(ToolEventStatusCompleted)
			var resultBytes int64
			var resultHead string
			if err != nil {
				status = string(ToolEventStatusError)
				// B1+B3: rune-safe + value-level redaction on the error head too (errors can
				// echo command lines or token-bearing tool output).
				resultHead = truncateRunesSafe(redactSecretValues(err.Error()), 256)
			} else {
				resultBytes, resultHead = buildResultSummary(result)
			}
			sink.Update(callID, name, status, resultBytes, resultHead, "")
			return nil, nil
		})
		beforeToolCallbacks = append(beforeToolCallbacks, visibilityBefore)
		afterToolCallbacks = append(afterToolCallbacks, visibilityAfter)
	}
	cfg := llmagent.Config{
		Name:                agentID,
		Description:         fmt.Sprintf("Agent %s", agentID),
		Instruction:         renderedPrompt,
		Model:               llmModel,
		Tools:               tools,
		BeforeToolCallbacks: beforeToolCallbacks,
		AfterModelCallbacks: []llmagent.AfterModelCallback{
			func(ctx agent.Context, llmResponse *model.LLMResponse, llmResponseError error) (*model.LLMResponse, error) {
				if tracker != nil {
					tracker.mu.Lock()
					if llmResponse != nil && llmResponse.UsageMetadata != nil {
						tracker.LastPromptTokens = llmResponse.UsageMetadata.PromptTokenCount
						tracker.LastCandidatesTokens = llmResponse.UsageMetadata.CandidatesTokenCount
						tracker.LastTotalTokens = llmResponse.UsageMetadata.TotalTokenCount
						if tracker.LastTotalTokens == 0 {
							tracker.LastTotalTokens = llmResponse.UsageMetadata.PromptTokenCount + llmResponse.UsageMetadata.CandidatesTokenCount
						}
						tracker.LastUsageMetadata = llmResponse.UsageMetadata
					}
					tracker.mu.Unlock()
				}
				if capped := capOversizedEgressResponse(llmResponse, llmResponseError); capped != nil {
					return capped, nil
				}
				return nil, nil
			},
		},
		OnToolErrorCallbacks: []llmagent.OnToolErrorCallback{
			func(ctx agent.Context, t tool.Tool, args map[string]any, err error) (map[string]any, error) {
				if err != nil {
					name := ""
					if t != nil {
						name = t.Name()
					}
					recordConsecutiveToolFailure(tracker, name, args, err)
				}
				return nil, nil
			},
		},
		AfterToolCallbacks: afterToolCallbacks,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{
			func(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
				// Circuit breaker check (D101 P1.4): takes precedence over the D88 mid-turn token
				// threshold check and model-call limits. If repeated identical failures or a schema
				// violation occurred, abort immediately rather than spending budget on compaction.
				var calls int
				var lastPrompt int32
				var disableAuto bool
				if tracker != nil {
					tracker.mu.Lock()
					if tracker.FailureBreakerTripped {
						msg := tracker.FailureBreakerMessage
						tracker.mu.Unlock()
						return &model.LLMResponse{
							Content: &genai.Content{
								Role:  "model",
								Parts: []*genai.Part{{Text: "[" + msg + "]"}},
							},
						}, nil
					}
					tracker.ModelCalls++
					if tracker.TurnStartedAt.IsZero() {
						tracker.TurnStartedAt = time.Now()
					}
					calls = tracker.ModelCalls
					lastPrompt = tracker.LastPromptTokens
					disableAuto = tracker.DisableAutoContinuation
					tracker.mu.Unlock()
				}

				if thinkingConfig != nil {
					if req.Config == nil {
						req.Config = &genai.GenerateContentConfig{}
					}
					if req.Config.ThinkingConfig == nil {
						req.Config.ThinkingConfig = thinkingConfig
					}
				}
				// Repeat stop: the same call with the same result kept recurring.
				// Stop before the next model call, like the tool-turn limit, so
				// the session stays intact and the caller sees the reason.
				if !isCompaction && tracker != nil && tracker.RepeatTripped {
					return &model.LLMResponse{
						Content: &genai.Content{
							Role: "model",
							Parts: []*genai.Part{
								{Text: fmt.Sprintf("[Stopped: %s - send another message to continue.]", tracker.RepeatMessage)},
							},
						},
					}, nil
				}
				// Mid-turn context budget check (D63, D68, D88)
				// If accumulated tool context reaches or exceeds contextWindow threshold on subsequent tool turns (ModelCalls > 1),
				// short-circuit early with a synthetic response so the next top-level turn gets a chance to trigger compaction.
				// A compaction is never stopped by the ordinary-turn limit it exists
				// to fix: its seed is large by nature, and answering with the
				// budget-stop text makes the summary unusable. Its own limits
				// (tool denials, ADK request cap, seed caps) stay in force.
				if !isCompaction && calls > 1 && runtimeCfg != nil && runtimeCfg.ContextWindow > 0 {
					overheadPct := DefaultCompactionOverheadPct
					if agentDir != "" {
						if compactCfg, err := LoadCompactConfig(agentDir); err == nil && compactCfg != nil {
							if compactCfg.CompactOverheadPct >= 0 && compactCfg.CompactOverheadPct < 100 {
								overheadPct = compactCfg.CompactOverheadPct
							}
						}
					}
					budget := contextBudget(runtimeCfg.ContextWindow, runtimeCfg.MaxOutputReserve, overheadPct)
					used, usedSource := contextUsedForAgent(int64(lastPrompt), req.Contents, runtimeCfg.PreserveThinking, agentDir, runtimeCfg.Model)

					if exceedsBudget(used, budget) {
						if tracker != nil {
							tracker.mu.Lock()
							tracker.StoppedEarlyForCompaction = true
							tracker.mu.Unlock()
						}
						fmt.Fprintf(os.Stderr, "Warning: agent %q accumulated ~%d tokens (%s) in mid-turn tool context, reaching the %d token budget for a %d contextWindow - stopping early for compaction.\n", agentID, used, usedSource, budget, runtimeCfg.ContextWindow)
						var continueHint string
						if disableAuto {
							continueHint = " Send another message (e.g. \"continue\") to proceed."
						}
						return &model.LLMResponse{
							Content: &genai.Content{
								Role: "model",
								Parts: []*genai.Part{
									{Text: fmt.Sprintf("[Accumulated tool context reached ~%d tokens (measured by %s; exceeding %d budget threshold for %d contextWindow) - stopping turn early to allow session compaction.%s]", used, usedSource, budget, runtimeCfg.ContextWindow, continueHint)},
								},
							},
						}, nil
					}
				}

				// Check for deferred image response from get_scratchpad per D49, D88
				if hasDef, deferredIDs := hasDeferredScratchpadResponse(req.Contents); hasDef {
					var continueHint string
					if disableAuto {
						continueHint = " Send another message to continue."
					}
					idList := strings.Join(deferredIDs, ", ")
					return &model.LLMResponse{
						Content: &genai.Content{
							Role: "model",
							Parts: []*genai.Part{
								{Text: fmt.Sprintf("Image from scratchpad %s has been queued. It will be available in your next turn.%s", idList, continueHint)},
							},
						},
					}, nil
				}

				// First model call is initial prompt; subsequent model calls are tool loop turns.
				// Stop short rather than error: the caller (human or controlling agent) gets a
				// clear, successful turn back with a hint to send another message to continue,
				// instead of losing whatever the tool loop already accomplished.
				if calls > maxToolTurns+1 {
					if tracker != nil {
						tracker.mu.Lock()
						tracker.MaxToolTurnsHit = true
						tracker.mu.Unlock()
					}
					fmt.Fprintf(os.Stderr, "Warning: agent %q reached the maximum tool-call turn limit (%d) for this generation - stopping early. Send another message (e.g. \"continue\") to let it keep going.\n", agentID, maxToolTurns)
					return &model.LLMResponse{
						Content: &genai.Content{
							Role: "model",
							Parts: []*genai.Part{
								{Text: fmt.Sprintf("[Reached the maximum of %d consecutive tool calls for this turn - stopping here. Send another message (e.g. \"continue\") to keep going.]", maxToolTurns)},
							},
						},
					}, nil
				}
				return nil, nil
			},
		},
	}

	ag, err := llmagent.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build ADK agent %q: %w", agentID, err)
	}

	return ag, nil
}

// BuildADKAgentWithConfig constructs a Google ADK LLMAgent for an agent directory, applying RuntimeConfig settings.
func BuildADKAgentWithConfig(agentID string, renderedPrompt string, maxToolTurns int, runtimeCfg *RuntimeConfig, llmModel model.LLM, tools ...tool.Tool) (agent.Agent, error) {
	return BuildADKAgentWithConfigAndTracker(agentID, renderedPrompt, maxToolTurns, runtimeCfg, llmModel, "", nil, tools...)
}

// BuildADKAgent constructs a Google ADK LLMAgent for an agent directory.
// Name is agentID (unique within workspace), renderedPrompt is AGENTS.md system prompt, maxToolTurns caps tool executions.
func BuildADKAgent(agentID string, renderedPrompt string, maxToolTurns int, llmModel model.LLM, tools ...tool.Tool) (agent.Agent, error) {
	return BuildADKAgentWithConfig(agentID, renderedPrompt, maxToolTurns, nil, llmModel, tools...)
}

// ExtractTextFromEvent parses plain text output from an ADK session event,
// excluding reasoning/thinking parts - mirrors ContentText's behavior.
func ExtractTextFromEvent(event *session.Event) string {
	if event == nil || event.Content == nil {
		return ""
	}
	var text string
	for _, part := range event.Content.Parts {
		if part != nil && part.Text != "" && !part.Thought {
			text += part.Text
		}
	}
	return text
}

// hasDeferredScratchpadResponse inspects request contents to detect if the most recent turn
// includes a get_scratchpad function response flagged with deferred: true per D49.
func hasDeferredScratchpadResponse(contents []*genai.Content) (bool, []string) {
	if len(contents) == 0 {
		return false, nil
	}
	last := contents[len(contents)-1]
	if last == nil {
		return false, nil
	}
	var deferredIDs []string
	hasDeferred := false
	for _, p := range last.Parts {
		if p != nil && p.FunctionResponse != nil && (p.FunctionResponse.Name == "get_scratchpad" || p.FunctionResponse.Name == "load_skill_extra") {
			respMap := p.FunctionResponse.Response
			if respMap != nil {
				if def, ok := respMap["deferred"].(bool); ok && def {
					hasDeferred = true
					if spID, ok := respMap["scratchpad_id"].(string); ok && spID != "" {
						deferredIDs = append(deferredIDs, spID)
					}
				}
			}
		}
	}
	return hasDeferred, deferredIDs
}
