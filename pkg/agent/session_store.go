package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"google.golang.org/genai"
)

const (
	SessionFileName = "session.jsonl"

	// MaxPersistTextPartBytes caps a single text part (head/tail truncation with a
	// visible banner, D101). Text truncation is deliberate and unchanged by the
	// turn-cap raise.
	MaxPersistTextPartBytes = 256 * 1024

	// MaxPersistTurnBytes is the hard cap on a marshaled turn written to
	// session.jsonl. Raised 512KiB -> 64MiB (tasks/wackypub/raise-persist-cap-images):
	// queued scratchpad images persist as base64 InlineData (file size x 4/3), and the
	// old cap silently dropped any image turn whose normalized image exceeded ~370KB
	// of JPEG - for downscaled photographs that was effectively every real image. 64MiB
	// marshaled covers a 48MiB source file (Colin: at least 40MiB). The cap is flat by
	// design: the kill mechanism is the whole-turn fallback, which drops every part
	// except the first text one - a per-kind cap would not change which content
	// survives, only which label the drop gets. Text parts are capped separately above.
	MaxPersistTurnBytes = 64 * 1024 * 1024

	// MaxSessionLineBytes is the longest line any session.jsonl reader must tolerate:
	// double the persist cap, so a legitimate max-size turn round-trips through the
	// read, replay, and seq-recovery scanners with margin. This is the second half of
	// the cap raise - before it, every reader was capped at 16MiB (32x the 512KiB cap,
	// same 32x relationship), and a 40MiB+ turn line would have been skipped by the
	// read path or marked unrecoverable by seq inference. Sized to the cap, not the
	// other way around.
	MaxSessionLineBytes = MaxPersistTurnBytes * 2

	PersistTruncationHead = 8192
	PersistTruncationTail = 8192
)

// ReadSessionTurns reads all turns from <agent_dir>/session.jsonl as plain content.
// It adapts ReadPersistedTurns rather than parsing the log a second time, so the two read
// paths cannot drift in buffer size, corrupt-line tolerance, or missing-file behavior.
func ReadSessionTurns(agentDir string) ([]*genai.Content, error) {
	persisted, err := ReadPersistedTurns(agentDir)
	if len(persisted) == 0 {
		return nil, err
	}
	turns := make([]*genai.Content, 0, len(persisted))
	for i := range persisted {
		c := persisted[i].Content
		turns = append(turns, &c)
	}
	return turns, err
}

// isTextPart reports whether p is a plain text part (as opposed to structured/binary
// tool calls, tool responses, or inline data which follow the existing D48 path).
func isTextPart(p *genai.Part) bool {
	return p != nil && p.Text != "" && p.FunctionCall == nil && p.FunctionResponse == nil && p.InlineData == nil && p.FileData == nil
}

// truncatePersistTextPart truncates a text part exceeding MaxPersistTextPartBytes to:
// head(8192 chars) + "\n[...truncated - original part was N chars...]\n" + tail(8192 chars).
func truncatePersistTextPart(text string) string {
	origLen := len(text)
	if origLen <= MaxPersistTextPartBytes {
		return text
	}
	head := text[:PersistTruncationHead]
	for len(head) > 0 && !utf8.RuneStart(text[len(head)]) {
		head = text[:len(head)-1]
	}
	tailStart := origLen - PersistTruncationTail
	for tailStart < origLen && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	tail := text[tailStart:]
	banner := fmt.Sprintf("\n[...truncated - original part was %d chars...]\n", origLen)
	return head + banner + tail
}

// PersistedTurn represents a serialized turn in session.jsonl with an optional
// monotonic sequence number. genai.Content is embedded rather than mirrored: the
// wire shape stays byte-identical for both shapes a reader can meet, a turn
// written before sequence numbers existed loads straight into a genai.Content, and
// no field-by-field translation layer is needed to move between the two.
type PersistedTurn struct {
	genai.Content
	Seq int64 `json:"seq,omitempty"`
}

// PersistReport describes what sanitizeContentForPersist changed between the in-memory
// content and the line actually persisted. DroppedParts/DroppedBytes cover parts removed
// by the whole-turn fallback (inline images etc.); TruncatedBytes covers text removed by
// per-part truncation or the hard clamp. Callers must surface a non-zero report: a
// persist drop must never be silent. The pre-raise bug was the platform reporting a
// queued image as delivered when only a drop banner reached the session file.
type PersistReport struct {
	DroppedParts   int
	DroppedBytes   int64
	TruncatedBytes int64
}

// Dropped reports whether any part was removed from the persisted turn.
func (r PersistReport) Dropped() bool { return r.DroppedParts > 0 }

// partBytes estimates a part's in-memory footprint for drop reporting.
func partBytes(p *genai.Part) int64 {
	if p == nil {
		return 0
	}
	var n int64
	if p.InlineData != nil {
		n += int64(len(p.InlineData.Data))
	}
	if p.Text != "" {
		n += int64(len(p.Text))
	}
	return n
}

// logPersistReport is the stderr half of loud persist: every non-zero report must
// reach the operator log with the size and the cap that caused it.
func logPersistReport(agentID, eventLabel string, report PersistReport) {
	if report.DroppedParts > 0 {
		fmt.Fprintf(os.Stderr, "Warning: persist DROPPED %d part(s) (%d bytes) from %s turn for agent %s: the marshaled turn exceeded the %d-byte persist cap; the persisted turn carries the drop banner.\n", report.DroppedParts, report.DroppedBytes, eventLabel, agentID, MaxPersistTurnBytes)
	}
	if report.TruncatedBytes > 0 {
		fmt.Fprintf(os.Stderr, "Warning: persist truncated %d text bytes from %s turn for agent %s (per-part and clamp caps)\n", report.TruncatedBytes, eventLabel, agentID)
	}
}

// sanitizeContentForPersist caps oversized text parts and enforces the MaxPersistTurnBytes
// hard cap before session.jsonl serialization (D101), reporting every change.
func sanitizeContentForPersist(content *genai.Content) ([]byte, PersistReport, error) {
	return sanitizeContentForPersistWithSeq(content, 0)
}

func sanitizeContentForPersistWithSeq(content *genai.Content, seq int64) ([]byte, PersistReport, error) {
	var report PersistReport
	if content == nil {
		return []byte("null"), report, nil
	}

	toPersist := *content
	if len(content.Parts) > 0 {
		toPersist.Parts = make([]*genai.Part, len(content.Parts))
		for i, p := range content.Parts {
			if isTextPart(p) && len(p.Text) > MaxPersistTextPartBytes {
				cloned := *p
				cloned.Text = truncatePersistTextPart(p.Text)
				report.TruncatedBytes += int64(len(p.Text) - len(cloned.Text))
				toPersist.Parts[i] = &cloned
			} else {
				toPersist.Parts[i] = p
			}
		}
	}

	marshalTurn := func(role string, parts []*genai.Part) ([]byte, error) {
		if seq > 0 {
			return json.Marshal(&PersistedTurn{Content: genai.Content{Role: role, Parts: parts}, Seq: seq})
		}
		return json.Marshal(&genai.Content{Role: role, Parts: parts})
	}

	data, err := marshalTurn(toPersist.Role, toPersist.Parts)
	if err != nil {
		return nil, report, fmt.Errorf("failed to marshal content: %w", err)
	}

	// Whole-content fallback: if marshaled JSON still exceeds MaxPersistTurnBytes (64MiB),
	// retain only the first text part (capped as above) plus a banner noting the drop.
	if len(data) > MaxPersistTurnBytes {
		var firstTextPart *genai.Part
		for _, p := range toPersist.Parts {
			if isTextPart(p) {
				firstTextPart = p
				break
			}
		}

		// Account every part the fallback removes. A nil firstTextPart (an image-only
		// turn) means everything is dropped - the exact queued-image shape.
		for _, p := range toPersist.Parts {
			if p == firstTextPart {
				continue
			}
			report.DroppedParts++
			report.DroppedBytes += partBytes(p)
		}
		var fallbackParts []*genai.Part
		if firstTextPart != nil {
			if len(firstTextPart.Text) > MaxPersistTextPartBytes {
				cloned := *firstTextPart
				cloned.Text = truncatePersistTextPart(firstTextPart.Text)
				report.TruncatedBytes += int64(len(firstTextPart.Text) - len(cloned.Text))
				firstTextPart = &cloned
			}
			fallbackParts = append(fallbackParts, firstTextPart)
			dropBanner := fmt.Sprintf("\n[...remaining content dropped - marshaled turn exceeded %d bytes limit...]\n", MaxPersistTurnBytes)
			fallbackParts = append(fallbackParts, &genai.Part{Text: dropBanner})
			toPersist.Parts = fallbackParts
		}

		data, err = marshalTurn(toPersist.Role, toPersist.Parts)
		if err != nil {
			return nil, report, fmt.Errorf("failed to marshal fallback content: %w", err)
		}

		// Hard invariant guarantee: no marshaled turn may exceed MaxPersistTurnBytes (64MiB).
		if len(data) > MaxPersistTurnBytes {
			if len(fallbackParts) > 0 && fallbackParts[0] != nil {
				cloned := *fallbackParts[0]
				origLen := len(cloned.Text)
				if len(cloned.Text) > PersistTruncationHead+PersistTruncationTail {
					head := cloned.Text[:PersistTruncationHead]
					tail := cloned.Text[len(cloned.Text)-PersistTruncationTail:]
					cloned.Text = head + "\n[...truncated to fit turn limit...]\n" + tail
					report.TruncatedBytes += int64(origLen - len(cloned.Text))
				}
				fallbackParts[0] = &cloned
				toPersist.Parts = fallbackParts
				data, err = marshalTurn(toPersist.Role, toPersist.Parts)
				if err != nil {
					return nil, report, fmt.Errorf("failed to marshal clamped content: %w", err)
				}
			}
		}

		if len(data) > MaxPersistTurnBytes {
			for _, p := range toPersist.Parts {
				report.TruncatedBytes += partBytes(p)
			}
			finalBanner := fmt.Sprintf("[...turn truncated - content exceeded %d bytes limit...]", MaxPersistTurnBytes)
			toPersist.Parts = []*genai.Part{{Text: finalBanner}}
			data, err = marshalTurn(toPersist.Role, toPersist.Parts)
			if err != nil {
				return nil, report, fmt.Errorf("failed to marshal minimal content: %w", err)
			}
		}
	}

	return data, report, nil
}

// AppendSessionContentGetSeq appends a genai.Content turn to <agent_dir>/session.jsonl,
// allocating a new strictly monotonic sequence number stamped on the persisted turn,
// and returns the allocated sequence number.
//
// Under the D118 amendment next-seq is inferred from the LAST LINE of session.jsonl, so
// correctness requires the session lock to be held across BOTH the inference and the append:
// the tail only advances when the stamped turn is written, and the lock is what serializes
// writers against each other. NextSeq skips re-acquiring when the lock is already held, so
// callers that already hold it (the whole-turn lock in generation) are unaffected.
func AppendSessionContentGetSeq(agentDir string, content *genai.Content) (int64, PersistReport, error) {
	if !IsSessionLockedByCurrentProcess(agentDir) {
		lock, err := AcquireSessionLock(agentDir)
		if err != nil {
			return 0, PersistReport{}, fmt.Errorf("acquiring session lock for append: %w", err)
		}
		defer lock.Release()
	}
	seq, err := NextSeq(agentDir)
	if err != nil {
		return 0, PersistReport{}, fmt.Errorf("allocating sequence number for turn: %w", err)
	}
	report, err := AppendSessionContentWithSeq(agentDir, content, seq)
	if err != nil {
		return 0, report, err
	}
	return seq, report, nil
}

// AppendSessionContent appends a genai.Content turn to <agent_dir>/session.jsonl,
// allocating a new strictly monotonic sequence number stamped on the persisted turn.
func AppendSessionContent(agentDir string, content *genai.Content) (PersistReport, error) {
	_, report, err := AppendSessionContentGetSeq(agentDir, content)
	return report, err
}

// AppendSessionContentWithSeq appends a genai.Content turn to <agent_dir>/session.jsonl
// with an explicit sequence number.
func AppendSessionContentWithSeq(agentDir string, content *genai.Content, seq int64) (PersistReport, error) {
	sessionPath := filepath.Join(agentDir, SessionFileName)

	data, report, err := sanitizeContentForPersistWithSeq(content, seq)
	if err != nil {
		return report, err
	}
	data = append(data, '\n')

	// O_RDWR required for ReadAt (used to check the last byte below).
	// O_APPEND ensures writes are still atomically forced to end-of-file.
	file, err := os.OpenFile(sessionPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		return report, fmt.Errorf("failed to open %s for writing: %w", SessionFileName, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return report, fmt.Errorf("failed to stat %s: %w", SessionFileName, err)
	}
	if info.Size() > 0 {
		lastByte := make([]byte, 1)
		if _, err := file.ReadAt(lastByte, info.Size()-1); err != nil {
			return report, fmt.Errorf("failed to read last byte of %s: %w", SessionFileName, err)
		}
		if lastByte[0] != '\n' {
			if _, err := file.Write([]byte{'\n'}); err != nil {
				return report, fmt.Errorf("failed to write healing newline to %s: %w", SessionFileName, err)
			}
		}
	}

	if _, err := file.Write(data); err != nil {
		return report, fmt.Errorf("failed to write content to %s: %w", SessionFileName, err)
	}

	NotifySessionActivity(agentDir)
	return report, nil
}

// AppendSessionTurn is a convenience wrapper that appends a simple text turn.
func AppendSessionTurn(agentDir string, role string, text string) error {
	_, err := AppendSessionContent(agentDir, genai.NewContentFromText(text, genai.Role(role)))
	return err
}

// AppendSessionTurnGetSeq is a convenience wrapper that appends a simple text turn
// and returns the allocated sequence number.
func AppendSessionTurnGetSeq(agentDir string, role string, text string) (int64, error) {
	seq, _, err := AppendSessionContentGetSeq(agentDir, genai.NewContentFromText(text, genai.Role(role)))
	return seq, err
}

// ReadPersistedTurns reads all turns from <agent_dir>/session.jsonl as PersistedTurn objects.
func ReadPersistedTurns(agentDir string) ([]PersistedTurn, error) {
	sessionPath := filepath.Join(agentDir, SessionFileName)

	file, err := os.Open(sessionPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to open session file at %s: %w", sessionPath, err)
	}
	defer file.Close()

	var turns []PersistedTurn
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), MaxSessionLineBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var turn PersistedTurn
		if err := json.Unmarshal(line, &turn); err != nil {
			continue
		}
		turns = append(turns, turn)
	}

	if err := scanner.Err(); err != nil {
		return turns, fmt.Errorf("error reading session file at %s: %w", sessionPath, err)
	}

	return turns, nil
}

// WritePersistedTurns overwrites <agent_dir>/session.jsonl with a list of PersistedTurns.
// The rewrite is ATOMIC: turns are marshaled to a temp file in the same directory, fsynced,
// then os.Rename'd over session.jsonl. A crash, disk-full error, or SIGKILL mid-rewrite leaves
// the original session history intact (Missed Gap 1 from notes/sept-29-wackypub-code-audit;
// the old in-place os.Create truncated the history before writing). Callers are expected to
// hold the session lock (compaction / signature-stripping / compact paths all do), which
// serializes rewrites against concurrent writers.
func WritePersistedTurns(agentDir string, turns []PersistedTurn) error {
	sessionPath := filepath.Join(agentDir, "session.jsonl")

	file, err := os.CreateTemp(agentDir, ".session.jsonl.tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp session file: %w", err)
	}
	tmpPath := file.Name()
	defer func() {
		file.Close()
		// Best-effort cleanup of the temp file on every exit path (including errors);
		// after a successful rename the tmp path no longer exists so Remove is a no-op.
		os.Remove(tmpPath)
	}()

	writer := bufio.NewWriter(file)
	for _, t := range turns {
		data, err := json.Marshal(&t)
		if err != nil {
			return fmt.Errorf("failed to marshal turn to session.jsonl (rewrite aborted, original intact): %w", err)
		}
		if _, err := writer.Write(data); err != nil {
			return fmt.Errorf("failed writing turn to session.jsonl: %w", err)
		}
		if err := writer.WriteByte('\n'); err != nil {
			return fmt.Errorf("failed writing newline to session.jsonl: %w", err)
		}
	}

	if err := writer.Flush(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("failed to sync temp session file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to close temp session file: %w", err)
	}
	if err := os.Rename(tmpPath, sessionPath); err != nil {
		return fmt.Errorf("failed to rename temp session file over session.jsonl: %w", err)
	}
	NotifySessionActivity(agentDir)
	return nil
}

// WriteSessionTurns overwrites <agent_dir>/session.jsonl with a new list of turns,
// preserving existing sequence numbers where possible.
func WriteSessionTurns(agentDir string, turns []*genai.Content) error {
	existing, readErr := ReadPersistedTurns(agentDir)
	if readErr != nil {
		return fmt.Errorf("reading existing session for rewrite: %w", readErr)
	}
	var pTurns []PersistedTurn
	for i, t := range turns {
		if t == nil {
			continue
		}
		var seq int64
		if i < len(existing) && existing[i].Seq > 0 {
			seq = existing[i].Seq
		}
		pTurns = append(pTurns, PersistedTurn{
			Content: genai.Content{Role: t.Role, Parts: t.Parts},
			Seq:     seq,
		})
	}
	return WritePersistedTurns(agentDir, pTurns)
}

// ContentText extracts the concatenated final-answer text from a genai.Content's parts,
// excluding any parts marked as Thought (reasoning/thinking output).
func ContentText(c *genai.Content) string {
	if c == nil {
		return ""
	}
	var text string
	for _, p := range c.Parts {
		if p != nil && p.Text != "" && !p.Thought {
			text += p.Text
		}
	}
	return text
}

// EstimateTokens calculates an approximate token count for session turns.
// includeThinking should match RuntimeConfig.PreserveThinking: when true,
// Thought-marked part text is counted too, since it's actually replayed to
// the model on every subsequent request for backends that preserve thinking.
// Accounts for text, tool calls, tool responses, and inline images.
// isBase64Byte reports whether b can appear in a base64 run.
func isBase64Byte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '+' || b == '/' || b == '='
}

// isMostlyUnreadable reports whether text is mostly not readable: invalid UTF-8, replacement
// characters, or long base64 runs. Providers tokenize such payloads at roughly one token per
// character, not four, so EstimateTokens must price them accordingly. Normal prose and code
// never trip these thresholds and keep the traditional estimate.
func isMostlyUnreadable(s string) bool {
	if s == "" {
		return false
	}
	n := len(s)
	// Long base64 runs: a payload that is mostly base64 is binary data wearing text clothes.
	// Repetitive runs of one or a few characters (a ruler of Xs, a hex dump of zeroes) are not
	// encoded binary and providers tokenize them efficiently, so a run only counts when it uses
	// a diverse alphabet the way real base64 does.
	base64Chars := 0
	for i := 0; i < n; {
		if isBase64Byte(s[i]) {
			j := i
			var seen [256]bool
			distinct := 0
			for j < n && isBase64Byte(s[j]) {
				if !seen[s[j]] {
					seen[s[j]] = true
					distinct++
				}
				j++
			}
			if j-i >= 128 && distinct >= 16 {
				base64Chars += j - i
			}
			i = j
		} else {
			i++
		}
	}
	if n >= 256 && base64Chars*2 >= n {
		return true
	}
	// Invalid UTF-8 bytes and replacement characters.
	runes := 0
	bad := 0
	rest := s
	for len(rest) > 0 {
		r, size := utf8.DecodeRuneInString(rest)
		runes++
		if r == utf8.RuneError {
			bad++
		}
		rest = rest[size:]
	}
	return runes > 0 && bad*2 >= runes
}

func EstimateTokens(turns []*genai.Content, includeThinking bool) int {
	totalTokens := 0
	for _, t := range turns {
		if t == nil {
			continue
		}
		chars := 0
		unreadableChars := 0
		// addText keeps the traditional four-characters-per-token estimate for readable text
		// and prices mostly unreadable text at one token per character.
		addText := func(s string) {
			if s == "" {
				return
			}
			if isMostlyUnreadable(s) {
				// One token per CHARACTER, not per byte: 2000 U+FFFD runes are 6000 bytes but
				// must price at about 2000 tokens.
				unreadableChars += utf8.RuneCountInString(s)
			} else {
				chars += len(s)
			}
		}
		for _, p := range t.Parts {
			if p == nil {
				continue
			}
			if p.Text != "" {
				if includeThinking || !p.Thought {
					addText(p.Text)
				}
			}
			if p.FunctionCall != nil {
				addText(p.FunctionCall.Name)
				if p.FunctionCall.Args != nil {
					// re-marshalling a value read straight back off a persisted turn, so
					// unsupported types cannot reach here and a failure is not reachable.
					b, _ := json.Marshal(p.FunctionCall.Args)
					addText(string(b))
				}
			}
			if p.FunctionResponse != nil {
				addText(p.FunctionResponse.Name)
				if p.FunctionResponse.Response != nil {
					// re-marshalling a value read straight back off a persisted turn, so
					// unsupported types cannot reach here and a failure is not reachable.
					b, _ := json.Marshal(p.FunctionResponse.Response)
					addText(string(b))
				}
			}
			if p.InlineData != nil && len(p.InlineData.Data) > 0 {
				rawLen := len(p.InlineData.Data)
				b64Len := (rawLen + 2) / 3 * 4
				totalTokens += b64Len / 150
			}
		}
		if chars > 0 {
			totalTokens += (chars + 3) / 4
		}
		totalTokens += unreadableChars
	}
	return totalTokens
}

// CleanSessionTurns sanitizes a sequence of conversation turns for model requests by:
// 1. Removing dangling FunctionResponse parts (responses without a matching FunctionCall in the preceding model turn).
// 2. Pruning empty turns (turns with zero parts remaining after filtering).
// 3. Merging consecutive "user"-role turns into a single user turn per run, concatenating their parts in order.
//
// session.jsonl intentionally allows consecutive user turns to accumulate —
// multiple `add` calls without an intervening `generate`, and, on every
// generation, the injected system-prompt+memory turn landing immediately
// before whatever the first real turn happens to be (itself usually "user").
// That's fine for storage, but many OpenAI-compatible chat templates reject
// or silently mishandle non-alternating roles. Furthermore, LLM backends
// (OpenAI, Anthropic, Gemini) reject requests with a 400 Bad Request error if
// a FunctionResponse appears without a matching FunctionCall in the immediately
// preceding assistant message (e.g. if compaction cut history mid-exchange).
// This normalizes the sequence right before it's sent to a model, without touching
// what's stored on disk; callers should apply it to the Contents slice built for
// a model.LLMRequest, not to what gets persisted via AppendSessionContent/WriteSessionTurns.
func CleanSessionTurns(contents []*genai.Content) []*genai.Content {
	if len(contents) == 0 {
		return nil
	}

	// 1. Merge consecutive user turns first so that related user turns
	// (e.g. text + responses or multiple user turns between model turns)
	// are grouped together before validating against the preceding model turn.
	mergedUserTurns := make([]*genai.Content, 0, len(contents))
	for _, c := range contents {
		if c == nil || len(c.Parts) == 0 {
			continue
		}
		if n := len(mergedUserTurns); n > 0 && mergedUserTurns[n-1].Role == "user" && c.Role == "user" {
			combinedParts := make([]*genai.Part, 0, len(mergedUserTurns[n-1].Parts)+len(c.Parts))
			combinedParts = append(combinedParts, mergedUserTurns[n-1].Parts...)
			combinedParts = append(combinedParts, c.Parts...)
			mergedUserTurns[n-1] = &genai.Content{Role: "user", Parts: combinedParts}
			continue
		}
		partsCopy := make([]*genai.Part, len(c.Parts))
		copy(partsCopy, c.Parts)
		mergedUserTurns = append(mergedUserTurns, &genai.Content{
			Role:  c.Role,
			Parts: partsCopy,
		})
	}

	// 2. Validate and filter parts, deferring the previous model turn until we
	// know which of its FunctionCalls received a FunctionResponse in the user
	// turn that follows it:
	//   - a FunctionResponse without a matching FunctionCall is dropped;
	//   - a FunctionCall that is never answered is dropped from its model turn,
	//     and a model turn left with zero parts is dropped entirely;
	//   - turns whose parts are all dropped are pruned, then user turns that
	//     become adjacent are merged back together.
	cleaned := make([]*genai.Content, 0, len(mergedUserTurns))
	var pendingModel *genai.Content
	var pendingConsumed []bool

	// flushPending commits the previous model turn. Calls the following user
	// turn answered stay (they are emitted with their responses); calls it left
	// unanswered are stripped so the next model request carries no dangling
	// assistant tool_call (OpenAI-compatible backends reject those with a 400).
	// A model turn whose parts all vanish (e.g. it contained only one call and
	// that call was never answered) is pruned.
	flushPending := func() {
		if pendingModel == nil {
			return
		}
		hadCalls := false
		for _, p := range pendingModel.Parts {
			if p != nil && p.FunctionCall != nil {
				hadCalls = true
				break
			}
		}
		if !hadCalls {
			cleaned = append(cleaned, pendingModel)
			pendingModel = nil
			return
		}
		kept := make([]*genai.Part, 0, len(pendingModel.Parts))
		// pendingConsumed is indexed by part index (matching how responses mark
		// consumption above), so walk parts by index rather than by call count.
		for idx, p := range pendingModel.Parts {
			if p == nil {
				continue
			}
			if p.FunctionCall != nil && !pendingConsumed[idx] {
				continue // unanswered call: strip it
			}
			kept = append(kept, p)
		}
		if len(kept) > 0 {
			cleaned = append(cleaned, &genai.Content{Role: "model", Parts: kept})
		}
		pendingModel = nil
	}

	for _, turn := range mergedUserTurns {
		if turn.Role == "model" {
			flushPending()
			pendingModel = turn
			pendingConsumed = make([]bool, len(turn.Parts))
			continue
		}

		// user turn: validate each FunctionResponse against the preceding model turn.
		validParts := make([]*genai.Part, 0, len(turn.Parts))
		for _, p := range turn.Parts {
			if p == nil {
				continue
			}
			if p.FunctionResponse == nil {
				validParts = append(validParts, p)
				continue
			}
			resp := p.FunctionResponse
			matched := -1
			if pendingModel != nil {
				if resp.ID != "" {
					for idx, cp := range pendingModel.Parts {
						if cp == nil || cp.FunctionCall == nil || pendingConsumed[idx] {
							continue
						}
						if cp.FunctionCall.ID == resp.ID && (resp.Name == "" || cp.FunctionCall.Name == "" || cp.FunctionCall.Name == resp.Name) {
							matched = idx
							break
						}
					}
				}
				if matched == -1 {
					for idx, cp := range pendingModel.Parts {
						if cp == nil || cp.FunctionCall == nil || pendingConsumed[idx] {
							continue
						}
						if cp.FunctionCall.Name == resp.Name {
							matched = idx
							break
						}
					}
				}
			}
			if matched == -1 {
				continue // dangling response: no matching call
			}
			pendingConsumed[matched] = true
			matchedCall := pendingModel.Parts[matched].FunctionCall
			// Ensure the wire tool_call_id matches between call and response.
			if resp.ID == "" && matchedCall.ID != "" {
				resp.ID = matchedCall.ID
			} else if resp.ID != "" && matchedCall.ID == "" {
				matchedCall.ID = resp.ID
			}
			validParts = append(validParts, p)
		}
		flushPending()

		// If all parts in this turn were stripped, drop the turn entirely.
		if len(validParts) == 0 {
			continue
		}
		// If dropping an earlier turn caused two user turns to become adjacent, merge them.
		if n := len(cleaned); n > 0 && cleaned[n-1].Role == "user" && turn.Role == "user" {
			combined := make([]*genai.Part, 0, len(cleaned[n-1].Parts)+len(validParts))
			combined = append(combined, cleaned[n-1].Parts...)
			combined = append(combined, validParts...)
			cleaned[n-1] = &genai.Content{Role: "user", Parts: combined}
			continue
		}
		cleaned = append(cleaned, &genai.Content{
			Role:  turn.Role,
			Parts: validParts,
		})
	}
	flushPending()

	return cleaned
}
