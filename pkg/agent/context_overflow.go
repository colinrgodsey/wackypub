package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openai/openai-go/v3"
	"google.golang.org/genai"
)

func marshalRawJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

type compactionOverflowKey struct{}

type ContextOverflowInfo struct {
	ProviderTokens        int64
	ProviderContextWindow int64
	Estimate              int64
	Reason                string
	Budget                int
	LastArchivedTokens    int
	LastSeedBytes         int
	MaxTurns              int
	LastCompactedTurns    int
	LastTargetTurns       int
	ShrunkTurns           bool
	Scratchpads           map[string]string
}

type contextOverflowError struct {
	info *ContextOverflowInfo
	err  error
}

func (e *contextOverflowError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	if e.info != nil && e.info.Reason != "" {
		return e.info.Reason
	}
	return "context overflow"
}

func (e *contextOverflowError) Unwrap() error {
	return e.err
}

func isOverflowMarker(typ, code, message string) bool {
	typ = strings.ToLower(strings.TrimSpace(typ))
	code = strings.ToLower(strings.TrimSpace(code))
	message = strings.ToLower(message)
	return typ == "exceed_context_size_error" ||
		code == "exceed_context_size_error" ||
		code == "context_length_exceeded" ||
		strings.Contains(message, "maximum context length") ||
		strings.Contains(message, "context length exceeded") ||
		strings.Contains(message, "exceed context size") ||
		strings.Contains(message, "exceeds the available context size")
}

func buildOverflowInfo(payload map[string]any, reason, raw string) *ContextOverflowInfo {
	nPrompt := findJSONInt(payload, "n_prompt_tokens")
	nCtx := findJSONInt(payload, "n_ctx")
	providerTokens := nPrompt
	if providerTokens == 0 {
		providerTokens = nCtx
	}
	if reason == "" {
		reason = findJSONString(payload, "message")
	}
	if reason == "" {
		reason = raw
	}
	return &ContextOverflowInfo{
		ProviderTokens:        providerTokens,
		ProviderContextWindow: nCtx,
		Reason:                redactSecretValues(reason),
		Scratchpads:           map[string]string{},
	}
}

func detectContextOverflow(err error) (*ContextOverflowInfo, bool) {
	if err == nil {
		return nil, false
	}
	var tagged *contextOverflowError
	if errors.As(err, &tagged) && tagged != nil && tagged.info != nil {
		cp := *tagged.info
		cp.Scratchpads = map[string]string{}
		return &cp, true
	}
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr == nil || apiErr.StatusCode != 400 {
		return nil, false
	}
	raw := apiErr.RawJSON()
	var payload map[string]any
	_ = json.Unmarshal([]byte(raw), &payload)
	code := apiErr.Code
	if code == "" {
		code = findJSONString(payload, "code")
	}
	typ := apiErr.Type
	if typ == "" {
		typ = findJSONString(payload, "type")
	}
	message := apiErr.Message
	if message == "" {
		message = findJSONString(payload, "message")
	}
	if !isOverflowMarker(typ, code, message) {
		return nil, false
	}
	return buildOverflowInfo(payload, message, raw), true
}

func detectContextOverflowRaw(raw []byte, status int) (*ContextOverflowInfo, bool) {
	if status != 400 || len(raw) == 0 {
		return nil, false
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	code := findJSONString(payload, "code")
	typ := findJSONString(payload, "type")
	message := findJSONString(payload, "message")
	if message == "" {
		message = string(raw)
	}
	if !isOverflowMarker(typ, code, message) {
		return nil, false
	}
	return buildOverflowInfo(payload, findJSONString(payload, "message"), string(raw)), true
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

func effectiveOverflowWindow(runtimeCfg *RuntimeConfig, info *ContextOverflowInfo) int {
	win := 0
	if runtimeCfg != nil && runtimeCfg.ContextWindow > 0 {
		win = runtimeCfg.ContextWindow
	}
	if info != nil && info.ProviderContextWindow > 0 {
		pWin := int(info.ProviderContextWindow)
		if win <= 0 || pWin < win {
			win = pWin
		}
	}
	return win
}

func overflowSeedFloor(runtimeCfg *RuntimeConfig) int {
	if runtimeCfg == nil || runtimeCfg.ContextWindow <= 0 {
		return 1
	}
	base := int(float64(runtimeCfg.ContextWindow) * compactionSeedTokenFraction)
	floor := runtimeCfg.ContextWindow / 16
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
	win := effectiveOverflowWindow(runtimeCfg, info)
	if win <= 0 {
		return 0
	}
	base := int(float64(win) * compactionSeedTokenFraction)
	ratio := 2.0
	if info != nil && info.ProviderTokens > 0 && info.Estimate > 0 {
		ratio = float64(info.ProviderTokens) / float64(info.Estimate)
	}
	if ratio < 1 {
		ratio = 1
	}
	budget := int(float64(base) / ratio)
	floor := overflowSeedFloor(runtimeCfg)
	if floor > base {
		floor = base
	}
	if budget < floor {
		budget = floor
	}
	if budget > base {
		budget = base
	}
	if budget < 1 {
		budget = 1
	}
	return budget
}

const (
	maxProtectedTurnChars = 200000
	minRealKeepRunes      = 32
)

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

// snapCompactionBoundary ensures cut point k in [1, maxEnd] never splits a
// FunctionCall/FunctionResponse pair. If k splits a pair, it expands past the
// paired FunctionResponse when within maxEnd, otherwise steps back to the
// nearest valid boundary <= k. Returns 0 if no valid cut exists.
func snapCompactionBoundary(turns []*genai.Content, k, maxEnd int) int {
	if len(turns) == 0 || maxEnd <= 0 {
		return 0
	}
	if maxEnd > len(turns) {
		maxEnd = len(turns)
	}
	if k > maxEnd {
		k = maxEnd
	}
	if k < 1 {
		return 0
	}
	// If k splits a FunctionCall at k-1 from its FunctionResponse at k, include
	// the paired FunctionResponse(s) if they fit within maxEnd.
	if hasFunctionCall(turns[k-1]) || (k < len(turns) && hasFunctionResponse(turns[k])) {
		adv := k
		for adv < maxEnd && (hasFunctionCall(turns[adv-1]) || (adv < len(turns) && hasFunctionResponse(turns[adv]))) {
			adv++
		}
		if adv <= maxEnd && !hasFunctionCall(turns[adv-1]) && !(adv < len(turns) && hasFunctionResponse(turns[adv])) {
			return adv
		}
		return prevCompactionBoundary(turns, k)
	}
	return k
}

// prevCompactionBoundary returns the next smaller valid cut point k in [1, current-1]
// for turns[:k], cutting roughly in half while never splitting a tool call/response pair.
// Prefers boundaries ending on a model turn without a pending function call so remainingTurns
// starts on a fresh user turn, falling back to any non-pair-splitting boundary when needed.
// Returns 0 when no smaller valid cut point exists.
func prevCompactionBoundary(turns []*genai.Content, current int) int {
	if current <= 1 || len(turns) == 0 {
		return 0
	}
	if current > len(turns) {
		current = len(turns)
	}
	isSafeCut := func(k int) bool {
		if k < 1 || k >= current {
			return false
		}
		// Never leave an orphaned FunctionResponse at the start of remainingTurns,
		// and never archive a FunctionCall without its following FunctionResponse.
		if k < len(turns) && hasFunctionResponse(turns[k]) {
			return false
		}
		if hasFunctionCall(turns[k-1]) {
			return false
		}
		return true
	}
	isCleanModelCut := func(k int) bool {
		return isSafeCut(k) && turns[k-1] != nil && turns[k-1].Role == "model"
	}

	target := current / 2
	if target < 1 {
		target = 1
	}
	// First pass: prefer clean model-ending boundaries near target.
	for k := target; k >= 1; k-- {
		if isCleanModelCut(k) {
			return k
		}
	}
	for k := target + 1; k < current; k++ {
		if isCleanModelCut(k) {
			return k
		}
	}
	// Second pass: any boundary that preserves tool-call/response pairing.
	for k := target; k >= 1; k-- {
		if isSafeCut(k) {
			return k
		}
	}
	for k := target + 1; k < current; k++ {
		if isSafeCut(k) {
			return k
		}
	}
	return 0
}

func scratchpadCacheKey(kind, text string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + text))
	return kind + ":" + hex.EncodeToString(sum[:12])
}

func storeRawOverflowScratchpad(agentDir, kind, text string, info *ContextOverflowInfo) (string, error) {
	key := scratchpadCacheKey(kind, text)
	if info != nil {
		if info.Scratchpads == nil {
			info.Scratchpads = map[string]string{}
		}
		if id := info.Scratchpads[key]; id != "" {
			return id, nil
		}
	}
	entry, err := createScratchpadRaw(agentDir, text, "context-overflow-recovery")
	if err != nil {
		return "", err
	}
	if info != nil {
		info.Scratchpads[key] = entry.ID
	}
	return entry.ID, nil
}

func shortenProtectedTurns(agentDir string, turns []*genai.Content, start int, info *ContextOverflowInfo) (bool, error) {
	if info == nil || start >= len(turns) {
		return false, nil
	}
	if info.Scratchpads == nil {
		info.Scratchpads = map[string]string{}
	}
	changed := false
	for i := start; i < len(turns); i++ {
		if turns[i] == nil {
			continue
		}
		for _, p := range turns[i].Parts {
			if p == nil {
				continue
			}
			if isTextPart(p) {
				if len(p.Text) <= maxProtectedTurnChars {
					continue
				}
				id, err := storeRawOverflowScratchpad(agentDir, "protected-text", p.Text, info)
				if err != nil {
					return changed, err
				}
				runes := []rune(p.Text)
				head := string(runes[:1000])
				tail := string(runes[len(runes)-1000:])
				cut := len(runes) - 2000
				p.Text = head + fmt.Sprintf("\n\n[... %d chars cut; full text in scratchpad %s ...]\n\n", cut, id) + tail
				changed = true
				continue
			}
			if p.FunctionResponse != nil {
				did, err := shortenStructuredJSON(agentDir, &p.FunctionResponse.Response, "protected-response", info)
				if err != nil {
					return changed, err
				}
				if did {
					changed = true
				}
			}
			if p.FunctionCall != nil {
				did, err := shortenStructuredJSON(agentDir, &p.FunctionCall.Args, "protected-args", info)
				if err != nil {
					return changed, err
				}
				if did {
					changed = true
				}
			}
		}
	}
	return changed, nil
}

func shortenStructuredJSON(agentDir string, target *map[string]any, kind string, info *ContextOverflowInfo) (bool, error) {
	if target == nil || len(*target) == 0 {
		return false, nil
	}
	data, err := marshalRawJSON(*target)
	if err != nil || len(data) <= maxProtectedTurnChars {
		return false, nil
	}
	id, err := storeRawOverflowScratchpad(agentDir, kind, string(data), info)
	if err != nil {
		return false, err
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
	return true, nil
}

func cloneJSONMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

func cloneContent(in *genai.Content) *genai.Content {
	if in == nil {
		return nil
	}
	out := &genai.Content{Role: in.Role}
	for _, p := range in.Parts {
		if p == nil {
			continue
		}
		np := *p
		if p.FunctionCall != nil {
			fc := *p.FunctionCall
			fc.Args = cloneJSONMap(p.FunctionCall.Args)
			np.FunctionCall = &fc
		}
		if p.FunctionResponse != nil {
			fr := *p.FunctionResponse
			fr.Response = cloneJSONMap(p.FunctionResponse.Response)
			np.FunctionResponse = &fr
		}
		if p.InlineData != nil {
			id := *p.InlineData
			id.Data = append([]byte(nil), p.InlineData.Data...)
			np.InlineData = &id
		}
		out.Parts = append(out.Parts, &np)
	}
	return out
}

func isPersistentMemoryTurn(t *genai.Content) bool {
	return t != nil && strings.Contains(ContentText(t), "<PERSISTENT_MEMORY>")
}

func isRealNonMarkerText(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || trimmed == "[cut]" || trimmed == "[drop]" {
		return false
	}
	if strings.HasPrefix(trimmed, "[...") && strings.HasSuffix(trimmed, "...]") && !strings.Contains(trimmed, "\n") {
		return false
	}
	if strings.HasPrefix(trimmed, "...[") && strings.HasSuffix(trimmed, "]...") && !strings.Contains(trimmed, "\n") {
		return false
	}
	return true
}

// seedHasRealContent verifies that the archived turns in the compaction seed
// (excluding persistent memory and compaction notices) carry actual content,
// never purely marker/stub turns.
func seedHasRealContent(turns []*genai.Content) bool {
	for _, t := range turns {
		if t == nil || isPersistentMemoryTurn(t) {
			continue
		}
		if strings.Contains(ContentText(t), "<COMPACTION_NOTICE>") {
			continue
		}
		for _, p := range t.Parts {
			if p == nil {
				continue
			}
			if isTextPart(p) && isRealNonMarkerText(p.Text) {
				return true
			}
			if p.FunctionResponse != nil && len(p.FunctionResponse.Response) > 0 {
				if trunc, ok := p.FunctionResponse.Response["truncated"].(string); ok {
					if isRealNonMarkerText(trunc) {
						return true
					}
				} else {
					return true
				}
			}
			if p.FunctionCall != nil && len(p.FunctionCall.Args) > 0 {
				if trunc, ok := p.FunctionCall.Args["truncated"].(string); ok {
					if isRealNonMarkerText(trunc) {
						return true
					}
				} else {
					return true
				}
			}
		}
	}
	return false
}

func seedBytes(turns []*genai.Content) int {
	data, err := json.Marshal(turns)
	if err != nil {
		return 0
	}
	return len(data)
}

func partJSONBytes(p *genai.Part) int {
	data, err := json.Marshal(p)
	if err != nil {
		return 0
	}
	return len(data)
}

type seedCandidate struct {
	key      string
	turn     int
	part     int
	kind     string // "response", "args", "text"
	priority int    // 0 = tool results, 1 = tool args, 2 = text
	size     int
}

type candidateShortenState struct {
	origRaw   string
	origRunes []rune
	keepRunes int
	id        string
	exhausted bool
}

func seedCandidates(turns []*genai.Content, states map[string]*candidateShortenState) []seedCandidate {
	var cands []seedCandidate
	for i, t := range turns {
		if t == nil || isPersistentMemoryTurn(t) {
			continue
		}
		for j, p := range t.Parts {
			if p == nil {
				continue
			}
			baseKey := fmt.Sprintf("%d/%d", i, j)
			if p.FunctionResponse != nil {
				k := baseKey + "/response"
				if st := states[k]; st != nil && st.exhausted {
					continue
				}
				data, _ := json.Marshal(p.FunctionResponse.Response)
				cands = append(cands, seedCandidate{key: k, turn: i, part: j, kind: "response", priority: 0, size: len(data)})
			}
			if p.FunctionCall != nil && len(p.FunctionCall.Args) > 0 {
				k := baseKey + "/args"
				if st := states[k]; st != nil && st.exhausted {
					continue
				}
				data, _ := json.Marshal(p.FunctionCall.Args)
				cands = append(cands, seedCandidate{key: k, turn: i, part: j, kind: "args", priority: 1, size: len(data)})
			}
			if isTextPart(p) {
				k := baseKey + "/text"
				if st := states[k]; st != nil && st.exhausted {
					continue
				}
				cands = append(cands, seedCandidate{key: k, turn: i, part: j, kind: "text", priority: 2, size: len(p.Text)})
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].priority != cands[j].priority {
			return cands[i].priority < cands[j].priority
		}
		if cands[i].size != cands[j].size {
			return cands[i].size > cands[j].size
		}
		return cands[i].key < cands[j].key
	})
	return cands
}

func shortenRunesKeepEnds(origRunes []rune, keep int, id string) (string, int) {
	if len(origRunes) <= keep {
		return string(origRunes), 0
	}
	head := keep / 2
	tail := keep - head
	if head < 1 {
		head = 1
	}
	if tail < 1 {
		tail = 1
	}
	if head+tail >= len(origRunes) {
		return string(origRunes), 0
	}
	cut := len(origRunes) - head - tail
	marker := fmt.Sprintf("\n...[%d chars cut; full text in scratchpad %s]...\n", cut, id)
	return string(origRunes[:head]) + marker + string(origRunes[len(origRunes)-tail:]), cut
}

func shortenSeedCandidate(agentDir string, turns []*genai.Content, c seedCandidate, info *ContextOverflowInfo, states map[string]*candidateShortenState) (bool, error) {
	t := turns[c.turn]
	if t == nil || c.part >= len(t.Parts) {
		return false, nil
	}
	p := t.Parts[c.part]
	if p == nil {
		return false, nil
	}

	st := states[c.key]
	if st == nil {
		var origRaw string
		switch c.kind {
		case "text":
			origRaw = p.Text
		case "response":
			if p.FunctionResponse == nil {
				return false, nil
			}
			data, _ := marshalRawJSON(p.FunctionResponse.Response)
			origRaw = string(data)
		case "args":
			if p.FunctionCall == nil {
				return false, nil
			}
			data, _ := marshalRawJSON(p.FunctionCall.Args)
			origRaw = string(data)
		}
		origRunes := []rune(origRaw)
		st = &candidateShortenState{
			origRaw:   origRaw,
			origRunes: origRunes,
			keepRunes: len(origRunes),
		}
		states[c.key] = st
	}
	if st.exhausted || st.keepRunes <= minRealKeepRunes {
		st.exhausted = true
		return false, nil
	}

	beforeBytes := partJSONBytes(p)
	nextKeep := st.keepRunes / 2
	if nextKeep < minRealKeepRunes {
		nextKeep = minRealKeepRunes
	}
	if nextKeep >= st.keepRunes {
		st.exhausted = true
		return false, nil
	}

	// Ensure raw original is persisted before producing the shortened placeholder,
	// only when a shortened version can plausibly shrink this part.
	tryBuild := func(keep int, id string) (*genai.Part, string, int, int) {
		shortened, cut := shortenRunesKeepEnds(st.origRunes, keep, id)
		if cut <= 0 {
			return nil, "", 0, beforeBytes
		}
		np := *p
		switch c.kind {
		case "text":
			np.Text = shortened
		case "response":
			fr := *p.FunctionResponse
			fr.Response = map[string]any{
				"truncated":     shortened,
				"scratchpad_id": id,
				"cut_chars":     cut,
			}
			np.FunctionResponse = &fr
		case "args":
			fc := *p.FunctionCall
			fc.Args = map[string]any{
				"truncated":     shortened,
				"scratchpad_id": id,
				"cut_chars":     cut,
			}
			np.FunctionCall = &fc
		}
		return &np, shortened, cut, partJSONBytes(&np)
	}

	// Quick dry-run with a placeholder 8-char ID before touching disk so we never
	// create scratchpad entries for short strings that cannot actually shrink.
	_, _, _, estBytes := tryBuild(nextKeep, "xxxxxxxx")
	if estBytes >= beforeBytes && nextKeep > minRealKeepRunes {
		nextKeep = minRealKeepRunes
		_, _, _, estBytes = tryBuild(nextKeep, "xxxxxxxx")
	}
	if estBytes >= beforeBytes {
		st.exhausted = true
		return false, nil
	}

	if st.id == "" {
		id, err := storeRawOverflowScratchpad(agentDir, "seed-"+c.kind, st.origRaw, info)
		if err != nil {
			return false, err
		}
		st.id = id
	}

	updated, _, _, afterBytes := tryBuild(nextKeep, st.id)
	if updated == nil || afterBytes >= beforeBytes {
		st.exhausted = true
		return false, nil
	}

	t.Parts[c.part] = updated
	st.keepRunes = nextKeep
	if st.keepRunes <= minRealKeepRunes {
		st.exhausted = true
	}
	return true, nil
}

func archivedSeedTokens(turns []*genai.Content, preserveThinking bool) int {
	var archived []*genai.Content
	for _, t := range turns {
		if t != nil && !isPersistentMemoryTurn(t) {
			archived = append(archived, t)
		}
	}
	return EstimateTokens(archived, preserveThinking)
}

func prepareOverflowSeed(agentDir string, turns []*genai.Content, maxArchivedTokens int, preserveThinking bool, info *ContextOverflowInfo) ([]*genai.Content, error) {
	if len(turns) == 0 {
		return nil, fmt.Errorf("empty compaction seed")
	}
	cloned := make([]*genai.Content, len(turns))
	for i, t := range turns {
		cloned[i] = cloneContent(t)
	}
	if !seedHasRealContent(cloned) {
		return nil, fmt.Errorf("compaction seed has no real content")
	}
	states := map[string]*candidateShortenState{}
	maxSteps := len(cloned)*32 + 1000
	for step := 0; step < maxSteps; step++ {
		tokens := archivedSeedTokens(cloned, preserveThinking)
		curBytes := seedBytes(cloned)
		tooBig := maxArchivedTokens > 0 && tokens > maxArchivedTokens
		notShrunk := info != nil && info.LastSeedBytes > 0 && curBytes >= info.LastSeedBytes
		if !tooBig && !notShrunk {
			if !seedHasRealContent(cloned) {
				return nil, fmt.Errorf("compaction seed has no real content")
			}
			return cloned, nil
		}
		shortened := false
		for _, c := range seedCandidates(cloned, states) {
			progress, err := shortenSeedCandidate(agentDir, cloned, c, info, states)
			if err != nil {
				return nil, err
			}
			if progress {
				shortened = true
				break
			}
		}
		if !shortened {
			return nil, fmt.Errorf("no real content fits the compaction seed budget")
		}
	}
	return nil, fmt.Errorf("no real content fits the compaction seed budget")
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

func providerErrorReason(err error) string {
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr == nil {
		return ""
	}
	reason := strings.TrimSpace(apiErr.Message)
	if reason == "" {
		reason = extractProviderErrorMessage([]byte(apiErr.RawJSON()))
	}
	if reason == "" {
		return ""
	}
	return truncateRunesSafe(redactSecretValues(reason), 500)
}
