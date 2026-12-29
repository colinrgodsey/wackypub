package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

const (
	// LoadOldSessionToolName is the built-in tool name for loading pre-compaction session history.
	LoadOldSessionToolName = "load_old_session"

	// Commit first-line labels matched when walking first-parent history for compactions.
	compactCommitFirstLine         = "compact"
	compactOverflowCommitFirstLine = "compact (overflow shorten)"

	// oldSessionCompactionReminder is appended to the post-compaction notice when
	// load_old_session is available and the notice is not switched off.
	oldSessionCompactionReminder = "The full session from before this compaction can be loaded with load_old_session."

	// oldSessionMaxLineRunes wraps very long lines in formatted session transcripts so
	// search_scratchpad and get_scratchpad return readable, short lines.
	oldSessionMaxLineRunes = 200

	// oldSessionGitCacheBytes caps go-git's in-memory object LRU cache when opening an
	// agent repository read-only, avoiding the 96 MiB default on large repositories.
	oldSessionGitCacheBytes = 2 * 1024 * 1024
)

// LoadOldSessionArgs are the arguments for the built-in load_old_session tool.
// Intentionally takes no agent name, path, or commit argument: it reads only
// session.jsonl from the calling agent's own git history.
type LoadOldSessionArgs struct {
	CompactionsAgo *int `json:"compactions_ago,omitempty" jsonschema_description:"How many compactions back to load (default: 1 = the most recent compaction, 2 = the one before, etc.)"`
}

// LoadOldSessionResult is the metadata returned by load_old_session. It never returns
// the session text itself; callers inspect the entry with search_scratchpad / get_scratchpad.
type LoadOldSessionResult struct {
	ScratchpadID     string `json:"scratchpad_id"`
	CompactionsAgo   int    `json:"compactions_ago"`
	TotalCompactions int    `json:"total_compactions"`
	CompactedAt      string `json:"compacted_at"`
	Turns            int    `json:"turns"`
	Lines            int    `json:"lines"`
	Size             int    `json:"size"`
}

type compactionCommitInfo struct {
	Hash       plumbing.Hash
	ParentHash plumbing.Hash
	HasParent  bool
	When       time.Time
	Kind       string
}

type oldSessionFormatMeta struct {
	CompactionsAgo   int
	TotalCompactions int
	CompactedAt      time.Time
	Kind             string
	DroppedCount     int
	KeptCount        int
}

// canLoadOldSession reports whether load_old_session should be offered for agentDir:
// the agent's own directory must have its own git repository (not an ancestor repo),
// and the agent must not be a bridged/remote agent in REMOTE_MANIFEST.
func canLoadOldSession(agentDir string) bool {
	if !IsWorkspaceGitRepo(agentDir) {
		return false
	}
	wsDir := filepath.Dir(agentDir)
	agentID := filepath.Base(agentDir)
	if wsDir != "" && agentID != "" {
		if manifest, err := LoadRemoteManifest(wsDir); err == nil && manifest != nil {
			if _, isRemote := manifest.Lookup(agentID); isRemote {
				return false
			}
		}
	}
	return true
}

// registerSessionHistoryTools registers load_old_session when the agent folder supports it.
func registerSessionHistoryTools(agentDir string, addTool func(tool.Tool)) error {
	if !canLoadOldSession(agentDir) {
		return nil
	}
	loadTool, err := functiontool.New(functiontool.Config{
		Name:        LoadOldSessionToolName,
		Description: "Load your own pre-compaction session history from git into a new readable scratchpad entry and return only its metadata (scratchpad_id, compacted_at, turns, lines, size, total_compactions). Use compactions_ago (default 1 = before the most recent compaction, 2 = the one before). Then inspect the returned scratchpad_id with search_scratchpad and get_scratchpad.",
	}, func(ctx agent.Context, args LoadOldSessionArgs) (LoadOldSessionResult, error) {
		ago := 1
		if args.CompactionsAgo != nil {
			ago = *args.CompactionsAgo
		}
		res, err := LoadOldSession(agentDir, ago)
		if err != nil {
			return LoadOldSessionResult{}, err
		}
		return *res, nil
	})
	if err != nil {
		return fmt.Errorf("failed to create %s tool: %w", LoadOldSessionToolName, err)
	}
	addTool(loadTool)
	return nil
}

// filterCompactionTools omits load_old_session from the tool declarations offered during
// compaction runs so the summarizing model is never tempted to invoke it.
func filterCompactionTools(tools []tool.Tool) []tool.Tool {
	out := make([]tool.Tool, 0, len(tools))
	for _, t := range tools {
		if t != nil && t.Name() == LoadOldSessionToolName {
			continue
		}
		out = append(out, t)
	}
	return out
}

// resolveAgentDotGitDir resolves <agentDir>/.git (directory or gitdir file) without
// walking up to any ancestor directory.
func resolveAgentDotGitDir(agentDir string) (string, error) {
	gitPath := filepath.Join(agentDir, ".git")
	st, err := os.Stat(gitPath)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return gitPath, nil
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is neither a directory nor a regular file", gitPath)
	}
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return "", fmt.Errorf("failed to read %s: %w", gitPath, err)
	}
	line := strings.TrimSpace(firstCommitLine(string(data)))
	const prefix = "gitdir:"
	if !strings.HasPrefix(line, prefix) {
		return "", fmt.Errorf("invalid .git file at %s", gitPath)
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if target == "" {
		return "", fmt.Errorf("empty gitdir in %s", gitPath)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(agentDir, target)
	}
	return filepath.Clean(target), nil
}

// openAgentGitRepoReadOnly opens the agent's own git repository using go-git with a
// bounded LRU cache and reusable pack descriptors. Never touches the working tree or index.
func openAgentGitRepoReadOnly(agentDir string) (*git.Repository, io.Closer, error) {
	if !IsWorkspaceGitRepo(agentDir) {
		return nil, nil, fmt.Errorf("git history is not enabled for this agent folder")
	}
	dotGitDir, err := resolveAgentDotGitDir(agentDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve agent git directory: %w", err)
	}
	storer := filesystem.NewStorageWithOptions(
		osfs.New(dotGitDir),
		cache.NewObjectLRU(oldSessionGitCacheBytes),
		filesystem.Options{KeepDescriptors: true},
	)
	repo, err := git.Open(storer, osfs.New(agentDir))
	if err != nil {
		_ = storer.Close()
		return nil, nil, fmt.Errorf("failed to open agent git repository: %w", err)
	}
	return repo, storer, nil
}

func firstCommitLine(msg string) string {
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	return strings.TrimRight(msg, "\r")
}

func isCompactionCommitFirstLine(line string) bool {
	return line == compactCommitFirstLine || line == compactOverflowCommitFirstLine
}

// findCompactionCommits walks first-parent commit history from HEAD and returns every
// commit whose first message line matches "compact" or "compact (overflow shorten)",
// ordered newest-first (index 0 = compactions_ago 1). Only commit objects are decoded.
func findCompactionCommits(repo *git.Repository) ([]compactionCommitInfo, error) {
	ref, err := repo.Head()
	if err != nil {
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to resolve HEAD: %w", err)
	}

	var out []compactionCommitInfo
	hash := ref.Hash()
	for !hash.IsZero() {
		commit, err := repo.CommitObject(hash)
		if err != nil {
			return nil, fmt.Errorf("failed to read commit %s: %w", hash.String()[:7], err)
		}
		line := firstCommitLine(commit.Message)
		if isCompactionCommitFirstLine(line) {
			when := commit.Committer.When
			if when.IsZero() {
				when = commit.Author.When
			}
			info := compactionCommitInfo{
				Hash: commit.Hash,
				When: when.UTC(),
				Kind: line,
			}
			if len(commit.ParentHashes) > 0 {
				info.ParentHash = commit.ParentHashes[0]
				info.HasParent = true
			}
			out = append(out, info)
		}
		if len(commit.ParentHashes) == 0 {
			break
		}
		hash = commit.ParentHashes[0]
	}
	return out, nil
}

// commitHasSessionFile reports whether commitHash's root tree contains a regular
// session.jsonl file, without reading the blob bytes.
func commitHasSessionFile(repo *git.Repository, commitHash plumbing.Hash) (bool, error) {
	commit, err := repo.CommitObject(commitHash)
	if err != nil {
		return false, err
	}
	tree, err := commit.Tree()
	if err != nil {
		return false, err
	}
	entry, err := tree.FindEntry(SessionFileName)
	if err != nil {
		if errors.Is(err, object.ErrEntryNotFound) {
			return false, nil
		}
		return false, err
	}
	return entry.Mode == filemode.Regular || entry.Mode == filemode.Executable, nil
}

// readSessionFileFromCommit reads ONLY session.jsonl (regular file) from commitHash's
// root tree. No other file (such as .env) is ever opened or inspected.
func readSessionFileFromCommit(repo *git.Repository, commitHash plumbing.Hash) ([]byte, bool, error) {
	commit, err := repo.CommitObject(commitHash)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read commit %s: %w", commitHash.String()[:7], err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, false, fmt.Errorf("failed to read tree for commit %s: %w", commitHash.String()[:7], err)
	}
	entry, err := tree.FindEntry(SessionFileName)
	if err != nil {
		if errors.Is(err, object.ErrEntryNotFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to look up %s in commit %s: %w", SessionFileName, commitHash.String()[:7], err)
	}
	if entry.Mode != filemode.Regular && entry.Mode != filemode.Executable {
		return nil, false, nil
	}
	blob, err := repo.BlobObject(entry.Hash)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read %s blob in commit %s: %w", SessionFileName, commitHash.String()[:7], err)
	}
	r, err := blob.Reader()
	if err != nil {
		return nil, false, fmt.Errorf("failed to open %s blob in commit %s: %w", SessionFileName, commitHash.String()[:7], err)
	}
	data, readErr := io.ReadAll(r)
	closeErr := r.Close()
	if readErr != nil {
		return nil, false, fmt.Errorf("failed to read %s content in commit %s: %w", SessionFileName, commitHash.String()[:7], readErr)
	}
	if closeErr != nil {
		return nil, false, fmt.Errorf("failed to close %s blob reader in commit %s: %w", SessionFileName, commitHash.String()[:7], closeErr)
	}
	return data, true, nil
}

// highestWorkingCompaction finds the largest 1-based compactions_ago index whose first
// parent exists and contains a regular session.jsonl file.
func highestWorkingCompaction(repo *git.Repository, compactions []compactionCommitInfo) int {
	for i := len(compactions) - 1; i >= 0; i-- {
		if !compactions[i].HasParent {
			continue
		}
		ok, err := commitHasSessionFile(repo, compactions[i].ParentHash)
		if err == nil && ok {
			return i + 1
		}
	}
	return 0
}

// LoadOldSession loads the pre-compaction session.jsonl from compactionsAgo compactions
// back in agentDir's own git history, formats it as readable text, stores it in a new
// scratchpad entry with macro expansion disabled, and returns metadata only.
func LoadOldSession(agentDir string, compactionsAgo int) (*LoadOldSessionResult, error) {
	if compactionsAgo < 1 {
		return nil, fmt.Errorf("compactions_ago must be at least 1 (got %d)", compactionsAgo)
	}

	repo, closer, err := openAgentGitRepoReadOnly(agentDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer.Close() }()

	compactions, err := findCompactionCommits(repo)
	if err != nil {
		return nil, err
	}
	total := len(compactions)
	if total == 0 {
		return nil, fmt.Errorf("no compactions found in git history")
	}
	if compactionsAgo > total {
		highest := highestWorkingCompaction(repo, compactions)
		if highest == 0 {
			return nil, fmt.Errorf("compactions_ago=%d is too high: there are %d compaction(s) in git history, and none have %s tracked in their parent commit", compactionsAgo, total, SessionFileName)
		}
		return nil, fmt.Errorf("compactions_ago=%d is too high: there are %d compaction(s) in git history (highest number that works: %d)", compactionsAgo, total, highest)
	}

	target := compactions[compactionsAgo-1]
	if !target.HasParent {
		highest := highestWorkingCompaction(repo, compactions)
		if highest == 0 {
			return nil, fmt.Errorf("compaction %d has no parent commit containing %s, and no other compaction has a loadable %s", compactionsAgo, SessionFileName, SessionFileName)
		}
		return nil, fmt.Errorf("compaction %d has no parent commit containing %s (highest number that works: %d)", compactionsAgo, SessionFileName, highest)
	}

	preData, found, err := readSessionFileFromCommit(repo, target.ParentHash)
	if err != nil {
		return nil, err
	}
	if !found {
		highest := highestWorkingCompaction(repo, compactions)
		if highest == 0 {
			return nil, fmt.Errorf("%s is not tracked in the parent commit of compaction %d, and no other compaction has %s tracked", SessionFileName, compactionsAgo, SessionFileName)
		}
		return nil, fmt.Errorf("%s is not tracked in the parent commit of compaction %d (highest number that works: %d)", SessionFileName, compactionsAgo, highest)
	}

	preTurns := parsePersistedTurnsFromBytes(preData)

	var postTurns []PersistedTurn
	postData, postFound, err := readSessionFileFromCommit(repo, target.Hash)
	if err == nil && postFound {
		postTurns = parsePersistedTurnsFromBytes(postData)
	}

	dropped, kept := detectDroppedTurnRange(preTurns, postTurns)
	formatted := formatOldSessionTranscript(preTurns, oldSessionFormatMeta{
		CompactionsAgo:   compactionsAgo,
		TotalCompactions: total,
		CompactedAt:      target.When,
		Kind:             target.Kind,
		DroppedCount:     dropped,
		KeptCount:        kept,
	})

	// Store with macros switched off so <SCRATCHPAD_DATA ... /> macros recorded in the
	// old session stay verbatim as written.
	entry, err := CreateScratchpad(agentDir, formatted, LoadOldSessionToolName, false)
	if err != nil {
		return nil, fmt.Errorf("failed to store old session in scratchpad: %w", err)
	}

	return &LoadOldSessionResult{
		ScratchpadID:     entry.ID,
		CompactionsAgo:   compactionsAgo,
		TotalCompactions: total,
		CompactedAt:      target.When.UTC().Format(time.RFC3339),
		Turns:            len(preTurns),
		Lines:            entry.Lines,
		Size:             entry.Size,
	}, nil
}

// parsePersistedTurnsFromBytes decodes session.jsonl lines using the same schema and
// corrupt-line tolerance as ReadPersistedTurns.
func parsePersistedTurnsFromBytes(data []byte) []PersistedTurn {
	var turns []PersistedTurn
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), MaxSessionLineBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var pt PersistedTurn
		if err := json.Unmarshal([]byte(line), &pt); err != nil {
			continue
		}
		turns = append(turns, pt)
	}
	return turns
}

func isCompactionNoticeTurn(pt PersistedTurn) bool {
	if pt.Role != "user" {
		return false
	}
	for _, p := range pt.Parts {
		if p != nil && strings.Contains(p.Text, "<COMPACTION_NOTICE>") {
			return true
		}
	}
	return false
}

// detectDroppedTurnRange compares the pre-compaction turns with the post-compaction turns
// to report how many leading turns were dropped and how many were kept.
func detectDroppedTurnRange(pre, post []PersistedTurn) (dropped int, kept int) {
	if len(pre) == 0 {
		return 0, 0
	}
	// Strip the synthetic trailing <COMPACTION_NOTICE> turn appended during compaction
	// (when it was not already the last turn of pre).
	postCore := post
	if len(postCore) > 0 && isCompactionNoticeTurn(postCore[len(postCore)-1]) {
		lastPost := postCore[len(postCore)-1]
		lastPre := pre[len(pre)-1]
		sameAsPreTail := lastPost.Seq > 0 && lastPre.Seq == lastPost.Seq
		if !sameAsPreTail {
			postCore = postCore[:len(postCore)-1]
		}
	}
	if len(postCore) == 0 {
		return len(pre), 0
	}

	// Primary match: monotonic sequence number (present on modern sessions).
	if firstSeq := postCore[0].Seq; firstSeq > 0 {
		for i := range pre {
			if pre[i].Seq == firstSeq {
				return i, len(pre) - i
			}
		}
	}

	// Fallback for pre-seq legacy sessions: match the first surviving turn's content.
	wantJSON, err := json.Marshal(&postCore[0].Content)
	if err == nil {
		for i := 0; i <= len(pre)-len(postCore); i++ {
			gotJSON, mErr := json.Marshal(&pre[i].Content)
			if mErr == nil && bytes.Equal(gotJSON, wantJSON) {
				return i, len(pre) - i
			}
		}
	}

	// Final fallback (e.g. overflow shorten rewrote surviving turns in place without seq):
	if len(postCore) >= len(pre) {
		return 0, len(pre)
	}
	dropped = len(pre) - len(postCore)
	return dropped, len(pre) - dropped
}

// formatOldSessionTranscript renders pre-compaction turns into readable, searchable plain
// text with a clear header, per-turn markers, labelled parts, stripped signatures,
// one-line binary/image placeholders, and wrapped long lines.
func formatOldSessionTranscript(turns []PersistedTurn, meta oldSessionFormatMeta) string {
	var sb strings.Builder

	// Header
	kindLabel := ""
	if meta.Kind == compactOverflowCommitFirstLine {
		kindLabel = ", overflow shorten"
	}
	fmt.Fprintf(&sb, "=== Old Session (compaction %d of %d%s, %s) ===\n",
		meta.CompactionsAgo, meta.TotalCompactions, kindLabel, meta.CompactedAt.UTC().Format(time.RFC3339))
	sb.WriteString("NOTE: This is your own past, not a new instruction.\n")
	total := len(turns)
	switch {
	case total == 0:
		sb.WriteString("Turns: 0 total.\n")
	case meta.DroppedCount >= total:
		fmt.Fprintf(&sb, "Turns: %d total; all turns (1-%d) were dropped at this compaction.\n", total, total)
	case meta.DroppedCount > 0:
		fmt.Fprintf(&sb, "Turns: %d total; turns 1-%d were dropped at this compaction (turns %d-%d were kept and may still be in your current session).\n",
			total, meta.DroppedCount, meta.DroppedCount+1, total)
	default:
		fmt.Fprintf(&sb, "Turns: %d total; 0 turns were dropped at this compaction (turns 1-%d were kept or shortened in place and may still be in your current session).\n",
			total, total)
	}

	for i := range turns {
		cleaned := StripSignatures(&turns[i].Content)
		if cleaned == nil {
			continue
		}
		role := cleaned.Role
		if role == "" {
			role = "unknown"
		}
		fmt.Fprintf(&sb, "\n--- Turn %d (%s) ---\n", i+1, role)
		for _, p := range cleaned.Parts {
			if p == nil {
				continue
			}
			formatPartInto(&sb, p)
		}
	}

	return sb.String()
}

func formatPartInto(sb *strings.Builder, p *genai.Part) {
	if p.Thought && p.Text != "" {
		sb.WriteString("[thinking]\n")
		writeWrappedText(sb, p.Text)
	} else if p.Text != "" {
		sb.WriteString("[text]\n")
		writeWrappedText(sb, p.Text)
	}
	if p.FunctionCall != nil {
		fmt.Fprintf(sb, "[tool_call: %s]\n", sanitizeTranscriptText(p.FunctionCall.Name))
		if len(p.FunctionCall.Args) > 0 {
			writeFormattedMap(sb, p.FunctionCall.Args)
		}
	}
	if p.FunctionResponse != nil {
		fmt.Fprintf(sb, "[tool_result: %s]\n", sanitizeTranscriptText(p.FunctionResponse.Name))
		if len(p.FunctionResponse.Response) > 0 {
			writeFormattedMap(sb, p.FunctionResponse.Response)
		}
	}
	if p.InlineData != nil {
		mimeType := strings.TrimSpace(p.InlineData.MIMEType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		kind := "binary"
		if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
			kind = "image"
		}
		fmt.Fprintf(sb, "[%s: %s, %d bytes]\n", kind, sanitizeTranscriptText(mimeType), len(p.InlineData.Data))
	}
	if p.FileData != nil {
		mimeType := strings.TrimSpace(p.FileData.MIMEType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		kind := "binary"
		if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
			kind = "image"
		}
		fmt.Fprintf(sb, "[%s: %s, uri=%s]\n", kind, sanitizeTranscriptText(mimeType), sanitizeTranscriptText(p.FileData.FileURI))
	}
}

// writeFormattedMap renders tool call arguments and tool responses with real line breaks
// for string fields (instead of JSON-escaped \n) so search_scratchpad finds short lines.
func writeFormattedMap(sb *strings.Builder, m map[string]any) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := m[k]
		safeKey := sanitizeTranscriptText(k)
		if s, ok := v.(string); ok {
			if strings.Contains(s, "\n") || utf8.RuneCountInString(s) > oldSessionMaxLineRunes-len(safeKey)-4 {
				fmt.Fprintf(sb, "%s:\n", safeKey)
				writeWrappedText(sb, s)
			} else {
				writeWrappedText(sb, fmt.Sprintf("%s: %s", safeKey, s))
			}
			continue
		}
		encoded, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			writeWrappedText(sb, fmt.Sprintf("%s: %v", safeKey, v))
			continue
		}
		encStr := string(encoded)
		if strings.Contains(encStr, "\n") {
			fmt.Fprintf(sb, "%s:\n", safeKey)
			writeWrappedText(sb, encStr)
		} else {
			writeWrappedText(sb, fmt.Sprintf("%s: %s", safeKey, encStr))
		}
	}
}

// sanitizeTranscriptText ensures the text is valid UTF-8 and contains no control bytes
// <= 0x08 (such as NUL), which DetectBinaryData treats as binary and refuses to read via
// get_scratchpad / search_scratchpad.
func sanitizeTranscriptText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var needs bool
	for i := 0; i < len(s); i++ {
		if s[i] <= 8 {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		if r >= 0 && r <= 8 {
			fmt.Fprintf(&sb, "\\x%02x", r)
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// writeWrappedText writes sanitized text preserving real line breaks and wrapping any
// individual line longer than oldSessionMaxLineRunes on rune boundaries.
func writeWrappedText(sb *strings.Builder, text string) {
	clean := sanitizeTranscriptText(strings.ReplaceAll(text, "\r\n", "\n"))
	lines := strings.Split(clean, "\n")
	// Avoid duplicating a trailing blank line when text already ended in \n.
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		writeWrappedLine(sb, line, oldSessionMaxLineRunes)
	}
}

func writeWrappedLine(sb *strings.Builder, line string, maxRunes int) {
	if maxRunes <= 0 || utf8.RuneCountInString(line) <= maxRunes {
		sb.WriteString(line)
		sb.WriteByte('\n')
		return
	}
	runes := []rune(line)
	for len(runes) > maxRunes {
		cut := maxRunes
		// Prefer breaking on whitespace in the last quarter of the line so words stay intact.
		minSoft := maxRunes * 3 / 4
		for i := maxRunes; i >= minSoft; i-- {
			if unicode.IsSpace(runes[i-1]) {
				cut = i
				break
			}
		}
		sb.WriteString(strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace))
		sb.WriteByte('\n')
		runes = runes[cut:]
		for len(runes) > 0 && unicode.IsSpace(runes[0]) {
			runes = runes[1:]
		}
	}
	sb.WriteString(string(runes))
	sb.WriteByte('\n')
}
