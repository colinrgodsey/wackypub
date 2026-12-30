package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

const DefaultCompactionPct = 50.0
const DefaultCompactionOverheadPct = 20.0

// maxCompactionOutputRetries bounds how many times a single backend/level is retried after
// producing degenerate output (empty, too short, or refusal-shaped) before the pass falls
// back to the next chain level or gives up and preserves the pre-existing MEMORY.md. Each
// retry is a fully independent generation attempt against a freshly re-seeded disposable
// session (see seedCompactionSession in CheckAndCompactSessionWithFallback) - never a
// continuation of the attempt that just produced the bad reply.
const maxCompactionOutputRetries = 2

// minMajorOutputChars is the length floor a major (full-rewrite) pass's output must clear to
// be considered usable. A major pass replaces MEMORY.md entirely, so a short reply here is
// not "a terse but valid summary" the way it would be for a minor append bullet - it is
// almost certainly a blown generation (truncation, a one-line non-answer) about to silently
// destroy everything the old MEMORY.md held. Deliberately not tied to the archived input's
// size: a genuinely quiet session can legitimately produce a short-ish but real consolidated
// document, and a size-relative check would either be too strict for that case or too loose
// to catch the actual failure mode this guards against.
const minMajorOutputChars = 50

// compactionRefusalPrefixes catches the other shape of degenerate major-pass output besides
// "too short": a model declining to perform the consolidation at all. Checked case-insensitively
// against the start of the trimmed output only, so legitimate content that happens to discuss
// a refusal mid-document is never misclassified.
var compactionRefusalPrefixes = []string{
	"i cannot", "i can't", "i am unable", "i'm unable", "i'm sorry", "i am sorry", "as an ai",
}

// budgetStopResponsePattern matches the whole budget-stop synthetic response
// (see BeforeModelCallbacks) and nothing else: the single-line bracketed
// message with its optional "Send another message ..." hint suffix. The
// body may not contain "]" or a line break, so a summary quoting the
// message at both the start and the end never matches end-to-end.
var budgetStopResponsePattern = regexp.MustCompile(`(?i)^\[accumulated tool context reached [^\]\r\n]* - stopping turn early to allow session compaction\.?(\s*send another message[^\]\r\n]*)?\]$`)

// rejectedOutputPreview returns the first 200 characters of a rejected
// compaction output for the degenerate-output warning, so the next case
// can be seen without rerunning the compaction.
func rejectedOutputPreview(addendum string) string {
	redacted := redactSecretValues(addendum)
	if r := []rune(redacted); len(r) > 200 {
		return string(r[:200])
	}
	return redacted
}

// validateCompactionOutput reports whether addendum is usable output for this pass, or an
// error describing why it is degenerate. A minor (append) pass's output is validated lightly -
// a short bullet like "* nothing new" is completely legitimate output, not a bug. A major
// (full-rewrite) pass's output must look like a real consolidated document: it replaces
// MEMORY.md wholesale, so a short or refusal-shaped reply there is exactly the
// major-compaction-pass-accepts-degenerate-output bug, not a terse-but-valid summary.
func validateCompactionOutput(addendum string, isMajor bool) error {
	trimmed := strings.TrimSpace(addendum)
	if trimmed == "" {
		return fmt.Errorf("empty output")
	}
	lower := strings.ToLower(trimmed)
	// Reject only when the output IS the budget-stop synthetic response and
	// nothing else. A real summary that quotes the message (e.g. an agent
	// that just worked on the budget-stop text itself) is usable output.
	if budgetStopResponsePattern.MatchString(trimmed) {
		return fmt.Errorf("budget-stop synthetic response is not a compaction summary")
	}
	if !isMajor {
		return nil
	}
	if len(trimmed) < minMajorOutputChars {
		return fmt.Errorf("major-pass output is only %d character(s) (minimum %d) - too short to be a real consolidated document", len(trimmed), minMajorOutputChars)
	}
	for _, prefix := range compactionRefusalPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return fmt.Errorf("major-pass output looks like a refusal (starts with %q)", prefix)
		}
	}
	return nil
}

// DefaultMajorCompactOverheadPct is major-compact-overhead-pct's fallback:
// deliberately larger than DefaultCompactionOverheadPct, because a major pass
// reads and rewrites the whole document in one generation rather than
// emitting a short append.
const DefaultMajorCompactOverheadPct = 40.0

// DefaultCompactMD holds examples/compaction/COMPACT-append.md's content, in the same
// append-only/compact-pct frontmatter + body shape a real <agentDir>/COMPACT.md
// has - parsed through the exact same ParseCompactConfig path, according to D44.
// No longer LoadCompactConfig's fallback (see DefaultCompactMDHybrid below) - stays
// embedded and available for anyone who copies examples/compaction/COMPACT-append.md
// in as their own COMPACT.md to opt back into plain append-only behavior.
//
// Set from main.go (D45), which embeds examples/compaction/COMPACT-append.md and assigns
// it here before cmd.Execute() runs - mirrors cmd.BundledA2ASkill/BundledWSSkill (D34),
// required because examples/ isn't reachable by a //go:embed directive living
// in pkg/agent (embed patterns can't use ".." to leave their own package
// directory, and a symlink pointing back into pkg/agent doesn't work either -
// confirmed live, embed refuses to read a symlink at all: "cannot embed
// irregular file"). Tests populate this themselves (see TestMain) rather than
// relying on main.go ever running.
var DefaultCompactMD string

// DefaultCompactMDHybrid holds examples/compaction/COMPACT-hybrid.md's content: the hybrid
// minor/major compaction directive, embedded and set the same way as DefaultCompactMD above
// (main.go, D45 pattern). This IS LoadCompactConfig's fallback when an agent has no
// COMPACT.md at all (Colin, 2026-10-24) - every agent gets the pass-mode-conditional
// template by default, not just agents that opt in by creating their own COMPACT.md. The
// other variants (DefaultCompactMD / examples/compaction/COMPACT-replace.md) stay available
// in examples/ for anyone who wants something else; copy one in as a real COMPACT.md.
var DefaultCompactMDHybrid string

type CompactFrontmatter struct {
	AppendOnly              *bool    `yaml:"append-only"`
	CompactPct              *float64 `yaml:"compact-pct"`
	CompactOverheadPct      *float64 `yaml:"compact-overhead-pct"`
	CompactionNotice        *string  `yaml:"compaction-notice"`
	MajorCompactEvery       *int     `yaml:"major-compact-every"`
	MajorCompactMemoryPct   *float64 `yaml:"major-compact-memory-pct"`
	MajorCompactOverheadPct *float64 `yaml:"major-compact-overhead-pct"`
}

type CompactConfig struct {
	AppendOnly         bool
	CompactPct         float64
	CompactOverheadPct float64
	CompactionNotice   string
	Prompt             string
	// Major-compact trigger conditions (they OR together): a major pass runs
	// every MajorCompactEveryth compaction cycle, or whenever MEMORY.md itself
	// crosses MajorCompactMemoryPct of the context window. 0 = off.
	MajorCompactEvery       int
	MajorCompactMemoryPct   float64
	MajorCompactOverheadPct float64
}

// defaultCompactionNotice is the fixed D46 notice text (Colin, 2026-10-24: one fixed string,
// no per-compaction-type frontmatter wording customization - the old wording was misleading).
// A COMPACT.md may still opt out entirely with an explicit compaction-notice: "" (see
// ParseCompactConfig); it may not supply different custom wording per compaction type.
const defaultCompactionNotice = "Some turns from earlier in this session were just archived. PERSISTENT_MEMORY above was just rewritten or appended to reflect everything known up to the start of the session - if what follows references something not covered there, it's no longer directly visible."

// ParseCompactConfig parses COMPACT.md's YAML frontmatter + body from an
// in-memory string - either read from an agent's own <agentDir>/COMPACT.md or
// the embedded DefaultCompactMD - mirroring ParseSkillFile/ParseSkillContent's
// split (D40). Fields left unset in the frontmatter keep cfg's zero-value
// defaults (AppendOnly=false, CompactPct=0) - callers seed cfg with real
// defaults before calling if that matters, the way LoadCompactConfig does.
func ParseCompactConfig(content string) (*CompactConfig, error) {
	cfg := &CompactConfig{
		AppendOnly:              true,
		CompactPct:              DefaultCompactionPct,
		CompactOverheadPct:      DefaultCompactionOverheadPct,
		CompactionNotice:        defaultCompactionNotice,
		MajorCompactOverheadPct: DefaultMajorCompactOverheadPct,
	}

	body := strings.TrimSpace(content)

	var fm CompactFrontmatter
	if strings.HasPrefix(body, "---") {
		parts := strings.SplitN(body[3:], "---", 2)
		if len(parts) == 2 {
			yamlText := parts[0]
			body = strings.TrimSpace(parts[1])
			if err := yaml.Unmarshal([]byte(yamlText), &fm); err != nil {
				return nil, fmt.Errorf("failed to parse YAML frontmatter: %w", err)
			}
		}
	}

	if fm.AppendOnly != nil {
		cfg.AppendOnly = *fm.AppendOnly
	}

	if fm.CompactPct != nil {
		pct := *fm.CompactPct
		if pct > 0 && pct <= 100 {
			cfg.CompactPct = pct
		}
	}

	if fm.CompactOverheadPct != nil {
		overhead := *fm.CompactOverheadPct
		if overhead >= 0 && overhead < 100 {
			cfg.CompactOverheadPct = overhead
		}
	}

	// Only an explicit empty override is honored (full opt-out, D46) - a non-empty custom
	// value is ignored in favor of the fixed defaultCompactionNotice, per Colin's 2026-10-24
	// decision that the wording is one fixed string with no per-compaction-type customization.
	if fm.CompactionNotice != nil && *fm.CompactionNotice == "" {
		cfg.CompactionNotice = ""
	}

	if fm.MajorCompactEvery != nil && *fm.MajorCompactEvery > 0 {
		cfg.MajorCompactEvery = *fm.MajorCompactEvery
	}

	if fm.MajorCompactMemoryPct != nil {
		pct := *fm.MajorCompactMemoryPct
		if pct > 0 && pct <= 100 {
			cfg.MajorCompactMemoryPct = pct
		}
	}

	if fm.MajorCompactOverheadPct != nil {
		overhead := *fm.MajorCompactOverheadPct
		if overhead >= 0 && overhead < 100 {
			cfg.MajorCompactOverheadPct = overhead
		}
	}

	cfg.Prompt = body

	return cfg, nil
}

// LoadCompactConfig loads per-agent COMPACT.md from <agentDir>/COMPACT.md if
// present according to D38. Falls back to the embedded hybrid default
// (DefaultCompactMDHybrid) if absent (Colin, 2026-10-24: every agent gets the
// pass-mode-conditional template by default now, not just agents that opt in
// by creating their own COMPACT.md). The plain append-only example
// (DefaultCompactMD) stays embedded and available - it's just not what an
// agent with no COMPACT.md gets anymore; copy examples/compaction/COMPACT-append.md
// in as a real COMPACT.md to get the old behavior back.
func LoadCompactConfig(agentDir string) (*CompactConfig, error) {
	if agentDir != "" {
		compactPath := filepath.Join(agentDir, "COMPACT.md")
		data, err := os.ReadFile(compactPath)
		if err == nil {
			return ParseCompactConfig(string(data))
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to read COMPACT.md at %s: %w", compactPath, err)
		}
	}
	return ParseCompactConfig(DefaultCompactMDHybrid)
}

// ReadMemoryFile reads the contents of <agent_dir>/MEMORY.md.
// If the file does not exist, returns empty string without error.
func ReadMemoryFile(agentDir string) (string, error) {
	memPath := filepath.Join(agentDir, "MEMORY.md")
	data, err := os.ReadFile(memPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to read MEMORY.md at %s: %w", memPath, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// WriteMemoryFile updates the contents of <agent_dir>/MEMORY.md.
func WriteMemoryFile(agentDir string, memoryContent string) error {
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		return fmt.Errorf("failed to create agent directory: %w", err)
	}
	memPath := filepath.Join(agentDir, "MEMORY.md")
	return os.WriteFile(memPath, []byte(strings.TrimSpace(memoryContent)+"\n"), 0644)
}

// FormatPersistentMemoryTurn constructs User Turn 1 wrapping MEMORY.md in <PERSISTENT_MEMORY> tags.
func FormatPersistentMemoryTurn(memoryContent string) string {
	return fmt.Sprintf("<PERSISTENT_MEMORY>\n%s\n</PERSISTENT_MEMORY>", strings.TrimSpace(memoryContent))
}

// FormatCompactionNotice wraps a compaction-notice string in <COMPACTION_NOTICE>
// tags, mirroring FormatPersistentMemoryTurn (D46).
func FormatCompactionNotice(notice string) string {
	return fmt.Sprintf("<COMPACTION_NOTICE>\n%s\n</COMPACTION_NOTICE>", strings.TrimSpace(notice))
}

// compactionSeedTokenFraction bounds the disposable compaction session's
// seeded tokens to half the context window (D101 P1.5). Without it, one
// megabyte-scale archived turn gets seeded verbatim into the compaction
// runner and the provider rejects the request with a context-exceeded error,
// wedging compaction - and therefore the whole session - permanently.
const compactionSeedTokenFraction = 0.5

// hasFunctionCall reports whether content contains any FunctionCall parts.
func hasFunctionCall(c *genai.Content) bool {
	if c == nil {
		return false
	}
	for _, p := range c.Parts {
		if p != nil && p.FunctionCall != nil {
			return true
		}
	}
	return false
}

// hasFunctionResponse reports whether content contains any FunctionResponse parts.
func hasFunctionResponse(c *genai.Content) bool {
	if c == nil {
		return false
	}
	for _, p := range c.Parts {
		if p != nil && p.FunctionResponse != nil {
			return true
		}
	}
	return false
}

// findToolPairings maps tool-call model turns to their corresponding tool-response
// user turns. Returns a slice where pairIndex[i] is the paired turn index, or -1 if
// turn i does not participate in a call/response pair.
func findToolPairings(turns []*genai.Content) []int {
	pairs := make([]int, len(turns))
	for i := range pairs {
		pairs[i] = -1
	}
	for i := 0; i < len(turns)-1; i++ {
		modelTurn := turns[i]
		if modelTurn == nil || modelTurn.Role != "model" || !hasFunctionCall(modelTurn) {
			continue
		}
		userTurn := turns[i+1]
		if userTurn != nil && userTurn.Role == "user" && hasFunctionResponse(userTurn) {
			pairs[i] = i + 1
			pairs[i+1] = i
		}
	}
	return pairs
}

// capSeedTokensForCompaction stubs oversized turns until the total seed estimate
// fits maxTokens (D101 P1.5).
//
// Pair-preserving invariant: A model turn containing FunctionCalls and its paired
// user turn containing FunctionResponses must be stubbed together as a unit. If one
// side of a call/response pair is stubbed (converting non-text tool calls/responses
// into text drop markers), the other side must also be stubbed into text drop markers
// so that neither orphaned FunctionCalls nor orphaned FunctionResponses ever appear
// in the compaction seed.
//
// Stubbing priority:
// 1. Pure text history turns (oldest to newest): least disruptive to tool state.
// 2. Tool call/response turn pairs (oldest to newest): stubbed together in pairs.
// 3. Turn 0 (persistent memory): stubbed only as a last resort.
//
// Token estimation maintains a running total adjusted by turn deltas (O(1)) rather
// than re-estimating the entire slice on every iteration. Never mutates input turns.
func capSeedTokensForCompaction(turns []*genai.Content, maxTokens int, includeThinking bool) []*genai.Content {
	if len(turns) == 0 || maxTokens <= 0 {
		return turns
	}
	runningTokens := EstimateTokens(turns, includeThinking)
	if runningTokens <= maxTokens {
		return turns
	}

	out := make([]*genai.Content, len(turns))
	copy(out, turns)

	pairs := findToolPairings(out)

	order := make([]int, 0, len(out))
	// 1. Pure text history turns (oldest to newest)
	for i := 1; i < len(out); i++ {
		if pairs[i] == -1 {
			order = append(order, i)
		}
	}
	// 2. Tool-pair turns (only add the lower index of each pair to process once)
	for i := 1; i < len(out); i++ {
		if pairs[i] != -1 && i < pairs[i] {
			order = append(order, i)
		}
	}
	// 3. Persistent memory turn 0 last
	order = append(order, 0)

	stubbedCount := 0
	for share := maxTokens / len(out); share >= 8; share /= 2 {
		for _, i := range order {
			j := pairs[i]
			if j != -1 {
				// Tool call/response pair: stub both together if either exceeds share
				t1Tokens := EstimateTokens([]*genai.Content{out[i]}, includeThinking)
				t2Tokens := EstimateTokens([]*genai.Content{out[j]}, includeThinking)
				if t1Tokens <= share && t2Tokens <= share {
					continue
				}

				newI := stubTurnForSeedShare(out[i], share)
				newITokens := EstimateTokens([]*genai.Content{newI}, includeThinking)
				out[i] = newI
				runningTokens += (newITokens - t1Tokens)

				newJ := stubTurnForSeedShare(out[j], share)
				newJTokens := EstimateTokens([]*genai.Content{newJ}, includeThinking)
				out[j] = newJ
				runningTokens += (newJTokens - t2Tokens)

				stubbedCount += 2
			} else {
				// Standalone turn (pure text or persistent memory)
				tTokens := EstimateTokens([]*genai.Content{out[i]}, includeThinking)
				if tTokens <= share {
					continue
				}
				newT := stubTurnForSeedShare(out[i], share)
				newTTokens := EstimateTokens([]*genai.Content{newT}, includeThinking)
				out[i] = newT
				runningTokens += (newTTokens - tTokens)
				stubbedCount++
			}

			if runningTokens <= maxTokens {
				fmt.Fprintf(os.Stderr, "Warning: compaction seed exceeded the %d token budget (D101 P1.5) - stubbed oversized turn(s) before invoking the compaction runner.\n", maxTokens)
				return out
			}
		}
	}

	if stubbedCount > 0 {
		fmt.Fprintf(os.Stderr, "Warning: compaction seed still exceeds the %d token budget after stubbing oversized turn(s) (D101 P1.5) - proceeding with minimal stubs.\n", maxTokens)
	} else {
		fmt.Fprintf(os.Stderr, "Warning: compaction seed exceeds the %d token budget but turn share is below minimal stub floor (D101 P1.5) - proceeding without stubbing.\n", maxTokens)
	}
	return out
}

// stubTurnForSeedShare returns a budget-fitting copy of a turn: TEXT parts are
// truncated to an equal share of the budget with the same head/banner/tail
// shape the D101 P0.2 persist cap writes, and non-text parts (tool calls,
// tool responses, inline data) are replaced by a single drop marker so the
// summarizing model can still see that they existed.
func stubTurnForSeedShare(t *genai.Content, maxTurnTokens int) *genai.Content {
	if t == nil {
		return t
	}
	textCount := 0
	for _, p := range t.Parts {
		if isTextPart(p) {
			textCount++
		}
	}
	origTokens := EstimateTokens([]*genai.Content{t}, true)
	nonText := len(t.Parts) - textCount
	if textCount == 0 || maxTurnTokens*4 < 32 {
		return &genai.Content{Role: t.Role, Parts: []*genai.Part{{Text: fmt.Sprintf("[...%d non-text part(s) dropped for compaction seed budget - original turn ~%d tokens...]", nonText, origTokens)}}}
	}

	per := maxTurnTokens * 4 / textCount
	stub := &genai.Content{Role: t.Role}
	dropped := 0
	for _, p := range t.Parts {
		if p == nil {
			continue
		}
		if !isTextPart(p) {
			dropped++
			continue
		}
		cloned := *p
		cloned.Text = truncateTurnTextToBudget(cloned.Text, per)
		stub.Parts = append(stub.Parts, &cloned)
	}
	if dropped > 0 {
		stub.Parts = append(stub.Parts, &genai.Part{Text: fmt.Sprintf("[...%d non-text part(s) dropped for compaction seed budget...]", dropped)})
	}
	return stub
}

// truncateTurnTextToBudget is the adaptive-head/tail twin of
// truncatePersistTextPart: identical banner format, head and tail sized to
// half of budgetChars each at valid rune boundaries.
func truncateTurnTextToBudget(text string, budgetChars int) string {
	if len(text) <= budgetChars {
		return text
	}
	half := budgetChars / 2
	if half < 16 {
		return fmt.Sprintf("[...part dropped for compaction seed budget - original part was %d chars...]", len(text))
	}
	head := text[:half]
	for len(head) > 0 && !utf8.RuneStart(text[len(head)]) {
		head = head[:len(head)-1]
	}
	tailStart := len(text) - half
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	banner := fmt.Sprintf("\n[...truncated - original part was %d chars...]\n", len(text))
	return head + banner + text[tailStart:]
}

// CheckAndCompactSession checks if the session exceeds contextWindow and performs compaction,
// preserving the exact session prefix to optimize prompt caching according to D38/D45.
// force skips the contextWindow/token-estimate gate checks below (D44) - still
// refuses on a genuinely empty session regardless, since forcing compaction with
// nothing to compact isn't a testing use case, it's a no-op either way.
//
// adkAgent is the calling FolderAgent's real ADK agent (fa.ADKAgent) - already
// carries the agent's system instruction and tool declarations, so routing the
// compaction call through it (via a disposable in-memory session + one
// runner.Run call, D45) sends a request whose shared prefix - system
// instruction, tools, memory turn, the archived turns - is structurally
// identical to a real generation call, unlike the hand-built request this
// used to send directly to an *model.LLM (no Tools, system prompt glued into the
// message - the cache-prefix identity fix).
//
// cfgOverride, when non-nil, replaces the agent's COMPACT.md configuration without
// reading or modifying it on disk (D83). When nil, LoadCompactConfig(agentDir) is used.
//
// toolDenials, when non-nil, is the counter a compaction-scoped agent's BeforeToolCallback
// increments per denied tool call (D50/CompactionToolDenials). CheckAndCompactSession owns
// its full lifecycle for this run: reset before the compaction runner executes, read once
// more for the post-compact hook payload. Pass nil for a no-tools compaction agent, where
// denials are structurally impossible.
//
// Hook lifecycle (pre-compact/post-compact/compact-failed) runs inside
// CheckAndCompactSessionWithFallback, which this wrapper delegates to with exactly one
// backend level; that function's doc carries the trigger and hook contract.
//
// This is the LOW-LEVEL single-backend entry. The runtime fallback chain is walked by
// CheckAndCompactSessionWithFallback; this wrapper keeps the pre-fallback API for direct
// callers (tests, the runtime-path override in CompactSession) by loading one level agent
// unconditionally.
func CheckAndCompactSession(ctx context.Context, agentDir string, runtimeCfg *RuntimeConfig, adkAgent agent.Agent, force bool, cfgOverride *CompactConfig, toolDenials *int64) (bool, error) {
	loadCompactionAgent := func(cfg *RuntimeConfig) (agent.Agent, *int64, error) {
		return adkAgent, toolDenials, nil
	}
	return CheckAndCompactSessionWithFallback(ctx, agentDir, runtimeCfg, loadCompactionAgent, force, false, cfgOverride)
}

func backendName(cfg *RuntimeConfig) string {
	if cfg == nil {
		return "<nil>"
	}
	return cfg.Endpoint + "/" + cfg.Model
}

// CheckAndCompactSessionWithFallback is CheckAndCompactSession with the runtime fallback
// chain walk: it builds the compaction agent per level from each level's cfg/model (mirroring
// runTurnWithRuntimeFallback's per-level rebuild for normal turns), descends on
// IsQualifyingFallbackError when NO summary text has been produced yet, skips backends
// marked failed-until-reset, records quota-reset hints, and reports the serving level's
// model in the post-compact hook payload.
//
// loadCompactionAgent(cfg) must return the deny-tools compaction agent (and its denial
// counter) for the given RuntimeConfig. The primary level is normally the caller's already-
// built fa.CompactionAgent; fallback levels call loadFolderAgentFromRuntime (or the caller's
// equivalent per-level loader) so the model constructor re-runs per provider.
//
// forceMajor (the CLI's --force-major) overrides the pass-mode decision outright: the pass
// runs as a major full-rewrite regardless of the cycle counter, including over the post-major
// minor guard. It changes nothing else - what is compacted, how the summary is validated, and
// how the pass is booked (compact-cycle advances and last-major-cycle is stamped exactly like
// a scheduled major).
//
// cfgOverride governs this pass outright - every field it sets, including the
// major-pass schedule, wins over the agent's COMPACT.md. Callers that get their
// configuration over the wire must seed the schedule themselves first, because the
// CompactConfigOverride message has no field for it: CompactSession does exactly that,
// so a one-off CLI override never silently turns a scheduled major into a minor.
//
// Hook lifecycle (pre-compact/post-compact/compact-failed): this is the single choke point
// every compaction trigger - the natural token-threshold check, an explicit force from a
// CLI/RPC call, and a mid-turn short-circuit - routes through, so hooking here once covers
// all of them. pre-compact and compact-failed run synchronously and never alter or abort
// compaction (hook failures are logged as warnings only); post-compact runs asynchronously
// so a slow hook script never taxes the next turn.
func CheckAndCompactSessionWithFallback(ctx context.Context, agentDir string, runtimeCfg *RuntimeConfig, loadCompactionAgent func(cfg *RuntimeConfig) (agent.Agent, *int64, error), force bool, forceMajor bool, cfgOverride *CompactConfig) (bool, error) {
	agentID := filepath.Base(agentDir)
	sessionPath := filepath.Join(agentDir, SessionFileName)
	trigger := "forced"
	if !force {
		trigger = "auto"
	}
	fail := func(stage string, err error) (bool, error) {
		runCompactionHookSync(context.Background(), agentDir, EventCompactFailed, CompactFailedPayload{
			AgentID:     agentID,
			SessionPath: sessionPath,
			Stage:       stage,
			Error:       err.Error(),
		})
		return false, err
	}

	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		return fail("read-session", err)
	}

	if len(turns) == 0 {
		return false, nil
	}
	overflow, _ := ctx.Value(compactionOverflowKey{}).(*ContextOverflowInfo)
	protectedStart := len(turns)
	if overflow != nil {
		protectedStart = overflowProtectedStart(turns)
	}

	var compactCfg *CompactConfig
	if cfgOverride != nil {
		compactCfg = cfgOverride
	} else {
		var err error
		compactCfg, err = LoadCompactConfig(agentDir)
		if err != nil {
			return fail("load-config", err)
		}
	}

	// Read and reconcile the memory file BEFORE the token gate: the gate must
	// use the pass that is about to run (a major pass reserves more
	// generation headroom), and the summary must be written against
	// reconciled state. A read failure on a session the gate would reject is
	// not a compaction failure, so it only becomes fatal once we have
	// committed to compacting.
	var existingMemory string
	memErr := func() error {
		var e error
		existingMemory, e = ReadMemoryFile(agentDir)
		return e
	}()
	isMajor := forceMajor
	if !isMajor && memErr == nil {
		isMajor = decideMemoryPass(existingMemory, compactCfg, runtimeCfg)
	}

	if !force {
		if runtimeCfg == nil || runtimeCfg.ContextWindow <= 0 {
			return false, nil
		}
		// Shares the ceiling with every other decision but keeps the raw session
		// estimate as the measure. The calibrated measure exists so the mid-turn stop
		// can face the provider's real ceiling; running it through this gate would
		// silently compact every session earlier, which is a policy change rather
		// than part of making the warning truthful.
		//
		// Note for any future caller passing force: false. This gate's ceiling moved
		// with the shared budget and is now stricter about what it lets through - on a
		// 500k window the trigger rose from 400,000 tokens to 485,952, because the
		// reserve and margin replace the flat 20% share. Production always sends
		// force: true, so nothing depends on this today.
		overheadPct := compactCfg.CompactOverheadPct
		if isMajor {
			overheadPct = compactCfg.MajorCompactOverheadPct
		}
		budget := contextBudget(runtimeCfg.ContextWindow, runtimeCfg.MaxOutputReserve, overheadPct)
		// The session estimate gates only compactions the session itself
		// needs, with one independent trigger: a memory file over
		// major-compact-memory-pct is consolidated even when the session is
		// small. major-compact-every is a mode selector, not a trigger, so it
		// must not bypass the gate.
		if !memoryExceedsPct(existingMemory, compactCfg, runtimeCfg) && EstimateTokens(turns, runtimeCfg.PreserveThinking) < budget {
			return false, nil
		}
	}

	if memErr != nil {
		return fail("read-memory", memErr)
	}

	// Calculate turns to compact based on compactCfg.CompactPct (D38/D63).
	// D63: Reinterpret CompactPct as a percentage of estimated session tokens (not turn count).
	pct := compactCfg.CompactPct
	if pct <= 0 || pct > 100 {
		pct = DefaultCompactionPct
	}

	preserveThinking := false
	if runtimeCfg != nil {
		preserveThinking = runtimeCfg.PreserveThinking
	}

	totalTokens := EstimateTokens(turns, preserveThinking)
	targetTokens := int(float64(totalTokens) * (pct / 100.0))

	numToCompact := 1
	if totalTokens > 0 && targetTokens > 0 {
		var accumulatedTokens int
		for i, t := range turns {
			turnTokens := EstimateTokens([]*genai.Content{t}, preserveThinking)
			accumulatedTokens += turnTokens
			numToCompact = i + 1
			if accumulatedTokens >= targetTokens {
				break
			}
		}
	}
	if numToCompact < 1 {
		numToCompact = 1
	}
	if numToCompact > len(turns) {
		numToCompact = len(turns)
	}

	// Extend the boundary forward until it lands on a model turn, so the
	// remaining session always starts with a fresh user turn right after the
	// injected memory block - never a dangling assistant response whose
	// prompting user turn was just archived away.
	for numToCompact < len(turns) && turns[numToCompact-1].Role != "model" {
		numToCompact++
	}

	var protectedShortened bool
	if overflow != nil {
		if protectedStart < len(turns) && numToCompact > protectedStart {
			numToCompact = protectedStart
		}
		if numToCompact > 0 {
			numToCompact = snapCompactionBoundary(turns, numToCompact, protectedStart)
		}
		overflow.LastTargetTurns = numToCompact
		overflow.ShrunkTurns = false
		if overflow.MaxTurns > 0 && numToCompact > overflow.MaxTurns {
			numToCompact = snapCompactionBoundary(turns, overflow.MaxTurns, protectedStart)
		}
		var sErr error
		protectedShortened, sErr = shortenProtectedTurns(agentDir, turns, protectedStart, overflow)
		if sErr != nil {
			return fail("scratchpad", sErr)
		}
	}

	compactTurns := turns[:numToCompact]
	remainingTurns := turns[numToCompact:]

	// If overflow recovery has no real archivable turns before protectedStart
	// (e.g. a fresh session or one giant tool response with no earlier turns),
	// never invoke the compaction LLM on an empty/memory-only seed. If protected
	// turns were shortened into raw scratchpads, persist the shortened turns
	// directly and leave MEMORY.md untouched; otherwise fail cleanly.
	if overflow != nil {
		hasArchivable := false
		for _, t := range compactTurns {
			if t != nil && !isPersistentMemoryTurn(t) {
				hasArchivable = true
				break
			}
		}
		if !hasArchivable {
			if !protectedShortened {
				return fail("seed-content", fmt.Errorf("no real content to archive for compaction"))
			}
			existing, readErr := ReadPersistedTurns(agentDir)
			if readErr != nil {
				return fail("read-session", fmt.Errorf("failed to read existing session for overflow shortening: %w", readErr))
			}
			numDropped := len(existing) - len(remainingTurns)
			if numDropped < 0 {
				numDropped = 0
			}
			var pTurns []PersistedTurn
			for i, t := range remainingTurns {
				if t == nil {
					continue
				}
				var seq int64
				idx := numDropped + i
				if idx >= 0 && idx < len(existing) && existing[idx].Seq > 0 {
					seq = existing[idx].Seq
				}
				pTurns = append(pTurns, PersistedTurn{
					Content: genai.Content{Role: t.Role, Parts: t.Parts},
					Seq:     seq,
				})
			}
			if err := WritePersistedTurns(agentDir, pTurns); err != nil {
				return fail("write-session", fmt.Errorf("failed to write shortened session turns: %w", err))
			}
			wsDir := filepath.Dir(agentDir)
			commitEventBestEffort(wsDir, agentID, "compact (overflow shorten)")
			if err := InvalidateLastUsage(agentDir); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to invalidate usage record after overflow shortening for agent %s: %v\n", agentID, err)
			}
			overflow.LastCompactedTurns = 0
			return true, nil
		}
	}

	// We have now committed to compacting. Fire pre-compact before the compaction runner
	// executes (observe-only - its return value is discarded, so nothing here can veto or
	// alter what is about to happen). The denial counter for whichever level actually runs
	// is reset inside the chain loop below, when that level's agent is loaded.
	runCompactionHookSync(ctx, agentDir, EventPreCompact, PreCompactPayload{
		AgentID:       agentID,
		SessionPath:   sessionPath,
		TurnCount:     len(turns),
		TokenEstimate: totalTokens,
		Trigger:       trigger,
	})

	// Reconcile claims before the summary call, so the summary is written
	// against true state: a reconciler that ran after the summary would just
	// re-inject the stale claims into the new file. Deterministic and
	// zero-token; a failure never blocks compaction.
	wsDir := filepath.Dir(agentDir)
	reconciled, rep, rerr := ReconcileMemoryClaims(existingMemory, wsDir, time.Now())
	nextCycle := memoryCycleOf(existingMemory) + 1
	if rerr == nil && reconciled != existingMemory {
		if werr := WriteMemoryFile(agentDir, reconciled); werr != nil {
			fmt.Fprintf(os.Stderr, "Warning: claims reconcile write failed for agent %s: %v\n", agentID, werr)
		} else {
			existingMemory = reconciled
		}
	} else if rerr != nil {
		fmt.Fprintf(os.Stderr, "Warning: claims reconcile failed for agent %s: %v\n", agentID, rerr)
	}
	if rep.Stale > 0 {
		fmt.Fprintf(os.Stderr, "Warning: %d stale claim(s) reconciled in MEMORY.md for agent %s: %v\n", rep.Stale, agentID, rep.StaleEvidence)
	}

	compactSessionID := agentID + "-compact"

	// Seed a fresh, disposable in-memory session with the exact turn shape
	// FileSessionService.Get builds for a real turn (D45): the persistent-memory
	// turn alone (no system prompt glued in - that lives on adkAgent's own
	// Instruction field), then the slice of session history being archived.
	// AppendEvent on an in-memory session is a pure in-memory write - nothing
	// here touches disk, and the whole session is discarded when this
	// function returns.
	memTurnText := FormatPersistentMemoryTurn(existingMemory)
	memTurn := genai.NewContentFromText(memTurnText, "user")
	seedContents := CleanSessionTurns(append([]*genai.Content{memTurn}, compactTurns...))

	// D101 P1.5: cap the disposable seed so a megabyte-scale archived turn
	// cannot blow the compaction runner itself up with a context-exceeded
	// provider error. Overflow retries carry real content: persistent memory is
	// never shortened, the largest tool results are shortened first, and each
	// retry must be smaller than the one before.
	if runtimeCfg != nil && runtimeCfg.ContextWindow > 0 {
		maxSeedTokens := int(float64(runtimeCfg.ContextWindow) * compactionSeedTokenFraction)
		if overflow != nil {
			if overflow.Budget > 0 {
				maxSeedTokens = overflow.Budget
			} else {
				maxSeedTokens = overflowSeedBudget(runtimeCfg, overflow)
			}
			if overflow.LastArchivedTokens > 0 && maxSeedTokens >= overflow.LastArchivedTokens {
				maxSeedTokens = overflow.LastArchivedTokens / 2
				if maxSeedTokens < 1 {
					maxSeedTokens = 1
				}
			}
			if maxSeedTokens <= 0 {
				maxSeedTokens = 1
			}
			for {
				archived := make([]*genai.Content, 0, len(compactTurns))
				for _, t := range compactTurns {
					if !isPersistentMemoryTurn(t) {
						archived = append(archived, t)
					}
				}
				candidate := append([]*genai.Content{memTurn}, CleanSessionTurns(archived)...)
				prepared, err := prepareOverflowSeed(agentDir, candidate, maxSeedTokens, preserveThinking, overflow)
				if err == nil {
					seedContents = prepared
					overflow.LastArchivedTokens = archivedSeedTokens(prepared, preserveThinking)
					overflow.LastSeedBytes = seedBytes(prepared)
					overflow.LastCompactedTurns = numToCompact
					if overflow.LastTargetTurns > 0 && numToCompact < overflow.LastTargetTurns {
						overflow.ShrunkTurns = true
					}
					break
				}
				prev := prevCompactionBoundary(turns, numToCompact)
				if prev > 0 {
					numToCompact = prev
					compactTurns = turns[:numToCompact]
					remainingTurns = turns[numToCompact:]
					overflow.ShrunkTurns = true
					continue
				}
				return fail("seed-content", err)
			}
		} else {
			seedContents = capSeedTokensForCompaction(seedContents, maxSeedTokens, preserveThinking)
		}
	}

	// seedCompactionSession creates a fresh disposable session under sessionID and seeds it
	// with the exact same turn shape every time. Called once per generation attempt (not once
	// up front) so a retry after degenerate output (see maxCompactionOutputRetries below)
	// starts from a genuinely clean slate - reusing one session across retries would leave
	// the previous attempt's own bad reply sitting in context, biasing the retry toward
	// repeating or extending the same degenerate pattern instead of giving the model an
	// independent try.
	sessionSvc := session.InMemoryService()
	seedCompactionSession := func(sessionID string) error {
		createResp, err := sessionSvc.Create(ctx, &session.CreateRequest{
			AppName:   "wackypub",
			UserID:    "user",
			SessionID: sessionID,
		})
		if err != nil {
			return fmt.Errorf("failed to create in-memory compaction session: %w", err)
		}
		for i, c := range seedContents {
			evt := session.NewEvent(ctx, fmt.Sprintf("compact_seed_%d", i))
			evt.Content = c
			if c.Role == "model" {
				evt.Author = agentID
			} else {
				evt.Author = "user"
			}
			if err := sessionSvc.AppendEvent(ctx, createResp.Session, evt); err != nil {
				return fmt.Errorf("failed to seed compaction session: %w", err)
			}
		}
		return nil
	}

	// Walk the runtime fallback chain EXACTLY like a normal turn: attempt the primary
	// level first; on a qualifying error that arrives BEFORE any summary text was
	// produced, descend to the next level by rebuilding the compaction-scoped agent from
	// that level's config (the model constructor re-runs per provider, so a degraded
	// primary cannot block compaction the way it could pre-fallback).
	//
	// Mid-stream rule (mirrors the turn path): once ANY summary text has been produced at
	// a level, a later error is FATAL - descending after text would interleave two
	// providers' summaries into the memory file (frankenstein memory). Compaction writes
	// MEMORY.md exactly once, after the winning level completes.
	//
	// Backends marked failed-until-reset by a prior turn's 429 are skipped like normal
	// turns skip them, and a 429 carrying a quota-reset hint records the window for the
	// next attempt. The post-compact hook payload names the model of the level that
	// actually served the summary.
	var lastErr error
	var servedModel string
	var addendum string
	// toolDenials is the denial counter of the level that ACTUALLY ran; the post-compact
	// payload (below) reads it from the same pointer the deny callback incremented.
	var servedDenials *int64
	chain := []*RuntimeConfig{runtimeCfg}
	if runtimeCfg != nil {
		chain = runtimeCfg.FallbackChain()
	}
	// Every COMPACT.md body is rendered as a Go template with .IsAppend/.IsMajor, not just
	// hybrid-configured ones: the pass-mode directive (what used to be a hardcoded Go
	// template appended to the base prompt) now lives entirely inside COMPACT.md itself,
	// fully user-configurable. A body with no {{ }} syntax (every COMPACT.md shipped before
	// this change, and any agent's own plain custom one) renders back byte-identical -
	// text/template passes plain text straight through - so this is a no-op for everyone who
	// hasn't opted into the hybrid template shape.
	directiveText, dErr := renderCompactionDirective(compactCfg.Prompt, isMajor)
	if dErr != nil {
		return fail("render-directive", dErr)
	}
	directive := genai.NewContentFromText(directiveText, "user")

	for level, levelCfg := range chain {
		if backendFailedUntilReset(levelCfg) {
			fmt.Fprintf(os.Stderr, "Warning: skipping backend %s for compaction: usage limit not yet reset\n", backendName(levelCfg))
			lastErr = fmt.Errorf("backend %s skipped: usage limit not yet reset", backendName(levelCfg))
			continue
		}

		compactionAgent, denials, err := loadCompactionAgent(levelCfg)
		if err != nil {
			lastErr = fmt.Errorf("failed to load compaction agent for %s: %w", backendName(levelCfg), err)
			if level+1 < len(chain) {
				fmt.Fprintf(os.Stderr, "Warning: backend %s load failed: %v; falling back\n", backendName(levelCfg), err)
				continue
			}
			return fail("load-agent", lastErr)
		}
		if denials != nil {
			atomic.StoreInt64(denials, 0)
		}

		r, err := runner.New(runner.Config{
			AppName:        "wackypub",
			Agent:          compactionAgent,
			SessionService: sessionSvc,
		})
		if err != nil {
			lastErr = fmt.Errorf("failed to create compaction runner for %s: %w", backendName(levelCfg), err)
			if level+1 < len(chain) {
				fmt.Fprintf(os.Stderr, "Warning: compaction runner for %s failed: %v; falling back\n", backendName(levelCfg), err)
				continue
			}
			return fail("create-runner", lastErr)
		}

		var levelAddendum string
		var degenerateErr error
		var qualifyingFallback bool
	attempts:
		for attempt := 0; attempt <= maxCompactionOutputRetries; attempt++ {
			attemptSessionID := fmt.Sprintf("%s-l%d-a%d", compactSessionID, level, attempt)
			if err := seedCompactionSession(attemptSessionID); err != nil {
				return fail("seed-session", err)
			}

			var attemptAddendum string
			var attemptErr error
			capture := &providerErrorCapture{}
			runCtx := context.WithValue(ctx, providerErrorCaptureKey{}, capture)
			for event, err := range r.Run(runCtx, "user", attemptSessionID, directive, agent.RunConfig{}) {
				if err != nil {
					if ovInfo, ok := detectContextOverflow(err); ok {
						err = &contextOverflowError{info: ovInfo, err: err}
					} else if ovInfo, ok := detectContextOverflowRaw(capture.raw(), capture.status()); ok {
						err = &contextOverflowError{info: ovInfo, err: err}
					} else if providerErrorReason(err) == "" {
						if reason := capture.reason(); reason != "" {
							err = fmt.Errorf("%s: %w", reason, err)
						}
					}
					attemptErr = err
					lastErr = err
					// Seed the failed-until window on a rate-limit failure: a compaction
					// attempt re-running a throttled backend costs the same 429 as a turn.
					markBackendFailedUntilIfRateLimit(levelCfg, err, level+1 < len(chain))
					if attemptAddendum == "" && IsQualifyingFallbackError(err) && level+1 < len(chain) {
						// Nothing emitted this attempt: re-run the summary from scratch on the
						// next backend is clean - no frankenstein memory risk. A transport
						// error is not a degenerate-output case to retry at this level; move
						// straight to the next backend instead of burning retries on it.
						fmt.Fprintf(os.Stderr, "Warning: compaction backend %s failed: %v; falling back to %s\n", backendName(levelCfg), err, backendName(chain[level+1]))
						qualifyingFallback = true
						break
					}
					// Text already produced (or non-qualifying, or chain exhausted): fatal.
					return fail("generation", fmt.Errorf("LLM compaction generation failed on %s: %w", backendName(levelCfg), err))
				}
				if event != nil {
					if text := ExtractTextFromEvent(event); text != "" {
						attemptAddendum = text
					}
				}
			}
			if ctx.Err() != nil {
				return fail("generation", ctx.Err())
			}
			if qualifyingFallback {
				break attempts
			}
			if attemptErr != nil {
				// Unreachable in practice (every non-fallback error path above already
				// returns), kept only so a future error path added above fails loud instead
				// of silently retrying a transport error as if it were degenerate output.
				return fail("generation", fmt.Errorf("LLM compaction generation failed on %s: %w", backendName(levelCfg), attemptErr))
			}

			// A clean completion (no transport error) that is still degenerate - empty,
			// too short, or refusal-shaped - is exactly the bug this guard exists for: a
			// blown summarization that would otherwise silently destroy MEMORY.md. Retry
			// the SAME backend/level with a fresh, independently-seeded session (never the
			// one that just produced the bad reply - see seedCompactionSession) before
			// giving up on this level.
			if valErr := validateCompactionOutput(attemptAddendum, isMajor); valErr != nil {
				degenerateErr = valErr
				fmt.Fprintf(os.Stderr, "Warning: compaction backend %s produced degenerate output on attempt %d/%d: %v\n  rejected output (first 200 chars): %q\n", backendName(levelCfg), attempt+1, maxCompactionOutputRetries+1, valErr, rejectedOutputPreview(attemptAddendum))
				continue
			}

			levelAddendum = attemptAddendum
			degenerateErr = nil
			break
		}
		if levelAddendum != "" {
			// This level succeeded; it is the one whose model we report.
			addendum = levelAddendum
			if levelCfg != nil {
				servedModel = levelCfg.Model
			}
			servedDenials = denials
			break
		}
		if degenerateErr != nil {
			// Every attempt at this level was degenerate. Never persist it (the caller never
			// sees a degenerate addendum - WriteMemoryFile is not reached), surface the exact
			// cause, and either fall back to the next backend or fail the whole pass -
			// preserving the pre-existing MEMORY.md in both cases, since neither path reaches
			// the write below.
			if level+1 == len(chain) {
				return fail("degenerate-output", fmt.Errorf("compaction backend %s produced only degenerate output after %d attempt(s): %w", backendName(levelCfg), maxCompactionOutputRetries+1, degenerateErr))
			}
			fmt.Fprintf(os.Stderr, "Warning: compaction backend %s exhausted retries with degenerate output; falling back to %s\n", backendName(levelCfg), backendName(chain[level+1]))
			continue
		}
		// levelAddendum == "" with neither a qualifying fallback nor a degenerate-output
		// cause recorded: the qualifying-fallback branch above already set qualifyingFallback
		// and fell through to the next level via the outer loop's natural continuation.
	}
	if addendum == "" && lastErr != nil {
		return fail("generation", fmt.Errorf("LLM compaction generation failed: %w", lastErr))
	}
	if addendum == "" && servedModel == "" {
		return fail("generation", fmt.Errorf("no runtime backend produced a compaction summary"))
	}

	addendum = strings.TrimSpace(addendum)
	if addendum != "" {
		var newMemory string
		commitLabel := "compact (memory)"
		switch {
		case isMajor:
			// Lossy full rewrite - the design retention decision: the agents
			// own git history is the archive, and this commit carries the
			// pre-rewrite content. The message doubles as the per-pass audit
			// log (size delta; the diff shows exactly what was dropped).
			newMemory = applyMajorRewrite(addendum, nextCycle)
			commitLabel = fmt.Sprintf("compact (memory) [major cycle %d, full rewrite: %d -> %d bytes]", nextCycle, len(existingMemory), len(newMemory))
		case compactCfg.AppendOnly:
			newMemory = applyMinorAppend(existingMemory, addendum, nextCycle)
			commitLabel = fmt.Sprintf("compact (memory) [minor cycle %d]", nextCycle)
		default:
			newMemory = addendum
		}

		if err := WriteMemoryFile(agentDir, newMemory); err != nil {
			return fail("write-memory", fmt.Errorf("failed to update MEMORY.md: %w", err))
		}

		commitEventBestEffort(wsDir, agentID, commitLabel)
	}

	// Flag the discontinuity to whatever generates the next real turn (D46):
	// a separate synthetic user turn, not spliced into the surviving boundary
	// turn's own text, so what the user/agent actually said stays intact.
	// Lands as its own turn in session.jsonl and gets folded into the
	// following real user turn by CleanSessionTurns the next time
	// anything reads the session (FileSessionService.Get, same as the memory
	// turn) - no special-casing needed. Skipped on an empty remaining session
	// (nothing to attach it in front of) or an explicit opt-out.
	notice := strings.TrimSpace(compactCfg.CompactionNotice)
	existing, readErr := ReadPersistedTurns(agentDir)
	if readErr != nil {
		return fail("read-session", fmt.Errorf("failed to read existing session for compaction: %w", readErr))
	}
	numCompacted := len(existing) - len(remainingTurns)
	if numCompacted < 0 {
		numCompacted = 0
	}

	var survivingTurns []PersistedTurn
	for i, t := range remainingTurns {
		if t == nil {
			continue
		}
		var seq int64
		idx := numCompacted + i
		if idx >= 0 && idx < len(existing) && existing[idx].Seq > 0 {
			seq = existing[idx].Seq
		}
		survivingTurns = append(survivingTurns, PersistedTurn{
			Content: genai.Content{Role: t.Role, Parts: t.Parts},
			Seq:     seq,
		})
	}

	var baselineSeq int64
	if len(survivingTurns) > 0 {
		baselineSeq = survivingTurns[0].Seq
	}

	summarySeq, err := NextSeq(agentDir)
	if err != nil {
		return fail("next-seq", fmt.Errorf("allocating sequence number for compaction: %w", err))
	}
	if baselineSeq == 0 {
		baselineSeq = summarySeq
	}

	// F2 fix (audit note sept-29): the notice goes at the TAIL, AFTER surviving turns,
	// so line order stays seq-monotonic (k..N, then N+1). The old head placement broke
	// the "last line holds max seq" inference invariant: a fresh process read seq N from
	// the tail and re-allocated N+1, duplicating the notice's seq and making watchers at
	// cursor N+1 permanently drop the next real turn (events.go strict since_seq >).
	var pTurns []PersistedTurn
	pTurns = append(pTurns, survivingTurns...)
	if len(remainingTurns) > 0 && notice != "" {
		if canLoadOldSession(agentDir) && !strings.Contains(notice, LoadOldSessionToolName) {
			notice = notice + "\n" + oldSessionCompactionReminder
		}
		noticeTurn := genai.NewContentFromText(FormatCompactionNotice(notice), "user")
		pTurns = append(pTurns, PersistedTurn{
			Content: genai.Content{Role: "user", Parts: noticeTurn.Parts},
			Seq:     summarySeq,
		})
	}

	if err := WritePersistedTurns(agentDir, pTurns); err != nil {
		return fail("write-session", fmt.Errorf("failed to update session.jsonl after compaction: %w", err))
	}

	commitEventBestEffort(wsDir, agentID, "compact")
	if err := InvalidateLastUsage(agentDir); err != nil {
		// A stale LastUsageRecord after compaction would mislead the next turn's usage-based
		// compaction decision (it describes the pre-compaction session), so log it loudly.
		fmt.Fprintf(os.Stderr, "Warning: failed to invalidate usage record after compaction for agent %s: %v\n", agentID, err)
	}

	// Report the model that ACTUALLY served the summary: the fallback-level model once the
	// chain walked, not always the primary (was runtimeCfg.Model pre-fallback).
	compactionModel := servedModel
	var denials int64
	if servedDenials != nil {
		denials = atomic.LoadInt64(servedDenials)
	}
	runPostCompactHookAsync(agentDir, PostCompactPayload{
		AgentID:         agentID,
		SessionPath:     sessionPath,
		TurnsArchived:   len(compactTurns),
		TokensBefore:    totalTokens,
		TokensAfter:     EstimateTokens(remainingTurns, preserveThinking),
		CompactionModel: compactionModel,
		ToolDenials:     denials,
	})

	return true, nil
}
