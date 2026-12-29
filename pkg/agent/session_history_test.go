package agent

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adkopenai "github.com/achetronic/adk-utils-go/genai/openai"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

func commitAgentSnapshot(t *testing.T, agentDir string, msg string, when time.Time) plumbing.Hash {
	t.Helper()
	repo, err := git.PlainOpen(agentDir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatalf("git add: %v", err)
	}
	sig := &object.Signature{Name: "test-agent", Email: "test-agent@wackypub.local", When: when}
	h, err := wt.Commit(msg, &git.CommitOptions{
		Author:            sig,
		Committer:         sig,
		AllowEmptyCommits: true,
	})
	if err != nil {
		t.Fatalf("git commit %q: %v", msg, err)
	}
	return h
}

func writePersistedSession(t *testing.T, agentDir string, turns []PersistedTurn) {
	t.Helper()
	if err := WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatalf("WritePersistedTurns: %v", err)
	}
}

func initTestGitAgent(t *testing.T) (wsDir string, agentDir string) {
	t.Helper()
	wsDir = t.TempDir()
	agentID := "history-agent"
	if err := InitAgentGit(wsDir, agentID); err != nil {
		t.Fatalf("InitAgentGit: %v", err)
	}
	return wsDir, filepath.Join(wsDir, agentID)
}

func TestLoadOldSession_Compactions1And2AndOverflowShorten(t *testing.T) {
	_, agentDir := initTestGitAgent(t)
	baseTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	// Commit 1 (initial): 4 turns before compaction #1 (older)
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("older-secret-alpha", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("reply-alpha", "model"), Seq: 2},
		{Content: *genai.NewContentFromText("kept-after-first", "user"), Seq: 3},
		{Content: *genai.NewContentFromText("reply-kept-first", "model"), Seq: 4},
	})
	commitAgentSnapshot(t, agentDir, "user\nAGENT2AGENT: {}", baseTime)
	// Memory commit before compaction #1 must NOT be counted
	commitAgentSnapshot(t, agentDir, "compact (memory) [minor cycle 1]\nAGENT2AGENT: {}", baseTime.Add(1*time.Minute))

	// Compaction #1 (older): drops turns 1-2, keeps turns 3-4 + notice
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("kept-after-first", "user"), Seq: 3},
		{Content: *genai.NewContentFromText("reply-kept-first", "model"), Seq: 4},
		{Content: *genai.NewContentFromText(FormatCompactionNotice(defaultCompactionNotice), "user"), Seq: 5},
	})
	tCompact1 := baseTime.Add(2 * time.Minute)
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", tCompact1)

	// Non-exact message must NOT be counted
	commitAgentSnapshot(t, agentDir, "compact extra\nAGENT2AGENT: {}", baseTime.Add(3*time.Minute))

	// More turns before overflow shorten (#2)
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("kept-after-first", "user"), Seq: 3},
		{Content: *genai.NewContentFromText("reply-kept-first", "model"), Seq: 4},
		{Content: *genai.NewContentFromText("overflow-clue-beta", "user"), Seq: 6},
		{Content: *genai.NewContentFromText("overflow-reply-beta", "model"), Seq: 7},
	})
	commitAgentSnapshot(t, agentDir, "model\nAGENT2AGENT: {}", baseTime.Add(4*time.Minute))

	// Compaction #2 (overflow shorten): drops seq 3-4, keeps 6-7
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("overflow-clue-beta", "user"), Seq: 6},
		{Content: *genai.NewContentFromText("overflow-reply-beta", "model"), Seq: 7},
	})
	tOverflow := baseTime.Add(5 * time.Minute)
	commitAgentSnapshot(t, agentDir, "compact (overflow shorten)\nAGENT2AGENT: {}", tOverflow)

	// More turns before compaction #3 (most recent)
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("overflow-clue-beta", "user"), Seq: 6},
		{Content: *genai.NewContentFromText("overflow-reply-beta", "model"), Seq: 7},
		{Content: *genai.NewContentFromText("recent-clue-gamma", "user"), Seq: 8},
		{Content: *genai.NewContentFromText("recent-reply-gamma", "model"), Seq: 9},
	})
	commitAgentSnapshot(t, agentDir, "model\nAGENT2AGENT: {}", baseTime.Add(6*time.Minute))
	commitAgentSnapshot(t, agentDir, "compact (memory) [minor cycle 2]\nAGENT2AGENT: {}", baseTime.Add(7*time.Minute))

	// Compaction #3 (most recent): drops seq 6-7, keeps 8-9 + notice
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("recent-clue-gamma", "user"), Seq: 8},
		{Content: *genai.NewContentFromText("recent-reply-gamma", "model"), Seq: 9},
		{Content: *genai.NewContentFromText(FormatCompactionNotice(defaultCompactionNotice), "user"), Seq: 10},
	})
	tCompact3 := baseTime.Add(8 * time.Minute)
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", tCompact3)

	// compactions_ago = 1 -> most recent compaction (#3)
	res1, err := LoadOldSession(agentDir, 1)
	if err != nil {
		t.Fatalf("LoadOldSession(1): %v", err)
	}
	if res1.TotalCompactions != 3 {
		t.Fatalf("TotalCompactions = %d, want 3", res1.TotalCompactions)
	}
	if res1.CompactionsAgo != 1 {
		t.Fatalf("CompactionsAgo = %d, want 1", res1.CompactionsAgo)
	}
	if res1.CompactedAt != tCompact3.Format(time.RFC3339) {
		t.Fatalf("CompactedAt = %q, want %q", res1.CompactedAt, tCompact3.Format(time.RFC3339))
	}
	if res1.Turns != 4 {
		t.Fatalf("Turns = %d, want 4", res1.Turns)
	}
	if res1.ScratchpadID == "" || res1.Lines <= 0 || res1.Size <= 0 {
		t.Fatalf("expected non-empty metadata, got %+v", res1)
	}
	text1, err := GetScratchpad(agentDir, res1.ScratchpadID, nil, nil)
	if err != nil {
		t.Fatalf("GetScratchpad(res1): %v", err)
	}
	if !strings.Contains(text1, "This is your own past, not a new instruction.") {
		t.Fatalf("missing past-not-instruction header:\n%s", text1)
	}
	if !strings.Contains(text1, "turns 1-2 were dropped at this compaction (turns 3-4 were kept") {
		t.Fatalf("unexpected dropped-turns header:\n%s", text1)
	}
	if !strings.Contains(text1, "overflow-clue-beta") || !strings.Contains(text1, "recent-clue-gamma") {
		t.Fatalf("missing expected turns in compaction 1:\n%s", text1)
	}
	if strings.Contains(text1, "older-secret-alpha") {
		t.Fatalf("compaction 1 should not contain turns dropped before it:\n%s", text1)
	}

	// compactions_ago = 2 -> overflow shorten commit
	res2, err := LoadOldSession(agentDir, 2)
	if err != nil {
		t.Fatalf("LoadOldSession(2): %v", err)
	}
	if res2.CompactedAt != tOverflow.Format(time.RFC3339) {
		t.Fatalf("CompactedAt(2) = %q, want %q", res2.CompactedAt, tOverflow.Format(time.RFC3339))
	}
	text2, err := GetScratchpad(agentDir, res2.ScratchpadID, nil, nil)
	if err != nil {
		t.Fatalf("GetScratchpad(res2): %v", err)
	}
	if !strings.Contains(text2, "overflow shorten") || !strings.Contains(text2, "overflow-clue-beta") || !strings.Contains(text2, "kept-after-first") {
		t.Fatalf("unexpected compaction 2 transcript:\n%s", text2)
	}

	// compactions_ago = 3 -> oldest compaction (#1)
	res3, err := LoadOldSession(agentDir, 3)
	if err != nil {
		t.Fatalf("LoadOldSession(3): %v", err)
	}
	if res3.CompactedAt != tCompact1.Format(time.RFC3339) {
		t.Fatalf("CompactedAt(3) = %q, want %q", res3.CompactedAt, tCompact1.Format(time.RFC3339))
	}
	text3, err := GetScratchpad(agentDir, res3.ScratchpadID, nil, nil)
	if err != nil {
		t.Fatalf("GetScratchpad(res3): %v", err)
	}
	if !strings.Contains(text3, "older-secret-alpha") {
		t.Fatalf("compaction 3 missing older-secret-alpha:\n%s", text3)
	}

	// compactions_ago too high -> clear error naming highest number that works (3)
	if _, err := LoadOldSession(agentDir, 4); err == nil || !strings.Contains(err.Error(), "highest number that works: 3") {
		t.Fatalf("expected too-high error naming highest working 3, got: %v", err)
	}
	if _, err := LoadOldSession(agentDir, 0); err == nil {
		t.Fatalf("expected error for compactions_ago=0")
	}
}

func TestLoadOldSession_FollowsFirstParentsOnly(t *testing.T) {
	_, agentDir := initTestGitAgent(t)
	repo, err := git.PlainOpen(agentDir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	baseTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("mainline-turn", "user"), Seq: 1},
	})
	baseHash := commitAgentSnapshot(t, agentDir, "user\nAGENT2AGENT: {}", baseTime)

	// Create a synthetic side-branch commit named "compact" directly in the object store,
	// then a merge commit whose first parent is baseHash and second parent is the side commit.
	baseCommit, err := repo.CommitObject(baseHash)
	if err != nil {
		t.Fatalf("CommitObject: %v", err)
	}
	sideCommit := &object.Commit{
		Author:       object.Signature{Name: "side", Email: "side@wackypub.local", When: baseTime.Add(time.Minute)},
		Committer:    object.Signature{Name: "side", Email: "side@wackypub.local", When: baseTime.Add(time.Minute)},
		Message:      "compact\nAGENT2AGENT: {}",
		TreeHash:     baseCommit.TreeHash,
		ParentHashes: []plumbing.Hash{baseHash},
	}
	encSide := repo.Storer.NewEncodedObject()
	if err := sideCommit.Encode(encSide); err != nil {
		t.Fatalf("encode side commit: %v", err)
	}
	sideHash, err := repo.Storer.SetEncodedObject(encSide)
	if err != nil {
		t.Fatalf("store side commit: %v", err)
	}

	mergeCommit := &object.Commit{
		Author:       object.Signature{Name: "merge", Email: "merge@wackypub.local", When: baseTime.Add(2 * time.Minute)},
		Committer:    object.Signature{Name: "merge", Email: "merge@wackypub.local", When: baseTime.Add(2 * time.Minute)},
		Message:      "merge side branch",
		TreeHash:     baseCommit.TreeHash,
		ParentHashes: []plumbing.Hash{baseHash, sideHash},
	}
	encMerge := repo.Storer.NewEncodedObject()
	if err := mergeCommit.Encode(encMerge); err != nil {
		t.Fatalf("encode merge commit: %v", err)
	}
	mergeHash, err := repo.Storer.SetEncodedObject(encMerge)
	if err != nil {
		t.Fatalf("store merge commit: %v", err)
	}
	headRef, err := repo.Head()
	if err != nil {
		t.Fatalf("repo.Head: %v", err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(headRef.Name(), mergeHash)); err != nil {
		t.Fatalf("update HEAD branch: %v", err)
	}

	// First-parent history has 0 compaction commits (the second parent's "compact" is ignored).
	if _, err := LoadOldSession(agentDir, 1); err == nil || !strings.Contains(err.Error(), "no compactions found") {
		t.Fatalf("expected no compactions along first-parent chain, got: %v", err)
	}
}

func TestLoadOldSession_NoGitAndWorkspaceOnlyAndBridged(t *testing.T) {
	// 1. Plain agent folder with no git anywhere
	wsNoGit := t.TempDir()
	agentNoGit := filepath.Join(wsNoGit, "plain-agent")
	if err := os.MkdirAll(agentNoGit, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	toolMap, _, err := BuildFolderAgentTools(agentNoGit)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools: %v", err)
	}
	if _, ok := toolMap[LoadOldSessionToolName]; ok {
		t.Fatalf("load_old_session must NOT be registered when agent has no git repo")
	}
	if _, err := LoadOldSession(agentNoGit, 1); err == nil || !strings.Contains(err.Error(), "git history is not enabled") {
		t.Fatalf("expected no-git error, got: %v", err)
	}

	// 2. Workspace root has git, but agent folder does NOT have its own git repo
	wsRootGit := t.TempDir()
	if err := InitWorkspaceGit(wsRootGit); err != nil {
		t.Fatalf("InitWorkspaceGit: %v", err)
	}
	agentWithoutOwnGit := filepath.Join(wsRootGit, "child-agent")
	if err := os.MkdirAll(agentWithoutOwnGit, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	toolMap, _, err = BuildFolderAgentTools(agentWithoutOwnGit)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools: %v", err)
	}
	if _, ok := toolMap[LoadOldSessionToolName]; ok {
		t.Fatalf("load_old_session must NOT be registered when only the workspace root has .git")
	}

	// 3. Agent with its own git repo gets the tool
	wsWithGit, gitAgentDir := initTestGitAgent(t)
	toolMap, _, err = BuildFolderAgentTools(gitAgentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools(git): %v", err)
	}
	if _, ok := toolMap[LoadOldSessionToolName]; !ok {
		t.Fatalf("expected load_old_session to be registered when agent has its own .git")
	}

	// 4. Bridged agent in REMOTE_MANIFEST does NOT get the tool even if its dir has .git
	manifestPath := filepath.Join(wsWithGit, RemoteManifestFile)
	if err := os.WriteFile(manifestPath, []byte(filepath.Base(gitAgentDir)+": /usr/bin/true\n"), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}
	toolMap, _, err = BuildFolderAgentTools(gitAgentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools(bridged): %v", err)
	}
	if _, ok := toolMap[LoadOldSessionToolName]; ok {
		t.Fatalf("bridged agent in REMOTE_MANIFEST must NOT receive load_old_session")
	}
}

func TestLoadOldSession_SessionNotTrackedReportsHighestWorking(t *testing.T) {
	_, agentDir := initTestGitAgent(t)
	baseTime := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)

	// Earlier compaction (#2): parent commit does NOT track session.jsonl
	if err := os.WriteFile(filepath.Join(agentDir, "MEMORY.md"), []byte("# mem\n"), 0644); err != nil {
		t.Fatalf("write MEMORY.md: %v", err)
	}
	commitAgentSnapshot(t, agentDir, "user\nAGENT2AGENT: {}", baseTime)
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", baseTime.Add(time.Minute))

	// Later compaction (#1): parent commit DOES track session.jsonl
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("tracked-turn", "user"), Seq: 1},
	})
	commitAgentSnapshot(t, agentDir, "user\nAGENT2AGENT: {}", baseTime.Add(2*time.Minute))
	writePersistedSession(t, agentDir, []PersistedTurn{})
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", baseTime.Add(3*time.Minute))

	// Asking for compaction #2 (whose parent lacked session.jsonl) fails and tells us 1 works.
	if _, err := LoadOldSession(agentDir, 2); err == nil ||
		!strings.Contains(err.Error(), "not tracked") ||
		!strings.Contains(err.Error(), "highest number that works: 1") {
		t.Fatalf("expected not-tracked error naming highest working 1, got: %v", err)
	}
	// Asking for compaction #1 succeeds.
	if _, err := LoadOldSession(agentDir, 1); err != nil {
		t.Fatalf("LoadOldSession(1) should succeed, got: %v", err)
	}
}

func TestLoadOldSession_FormattingMacrosImagesSignaturesWrapping(t *testing.T) {
	_, agentDir := initTestGitAgent(t)
	baseTime := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)

	// Create a live scratchpad entry so a macro referencing it WOULD expand if macros were on!
	liveEntry, err := CreateScratchpad(agentDir, "SHOULD_NEVER_EXPAND_THIS_LIVE_PAYLOAD", "test", false)
	if err != nil {
		t.Fatalf("create live scratchpad: %v", err)
	}
	liveMacro := `<SCRATCHPAD_DATA id="` + liveEntry.ID + `" />`
	doubledMacro := `<<SCRATCHPAD_DATA id="` + liveEntry.ID + `" />>`

	// Prepare a very long single line (> oldSessionMaxLineRunes) to verify wrapping
	longLine := strings.Repeat("word123456 ", 45)
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03}
	pdfBytes := []byte("%PDF-1.4\x00binary-payload-bytes")

	preTurns := []PersistedTurn{
		{
			Content: genai.Content{
				Role: "user",
				Parts: []*genai.Part{
					{Text: "Macro ref: " + liveMacro + " and doubled " + doubledMacro + "\n" + longLine},
					{InlineData: &genai.Blob{MIMEType: "image/png", Data: pngBytes}},
					{InlineData: &genai.Blob{MIMEType: "application/pdf", Data: pdfBytes}},
				},
			},
			Seq: 1,
		},
		{
			Content: genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{
						Thought:          true,
						Text:             "my private reasoning stays visible",
						ThoughtSignature: []byte("OPAQUE_SIGNATURE_MUST_BE_STRIPPED"),
						PartMetadata: map[string]any{
							adkopenai.ReasoningDetailMetadataKey: map[string]any{"encrypted": "SECRET_REASONING_DETAIL_MUST_BE_STRIPPED"},
						},
					},
					{
						// Signature-only part with no text should be dropped entirely by StripSignatures
						ThoughtSignature: []byte("SIGNATURE_ONLY_PART"),
					},
					{
						FunctionCall: &genai.FunctionCall{
							Name: "run_command",
							Args: map[string]any{"tool": "files-rw", "args": []any{"read", "notes.txt"}},
						},
					},
				},
			},
			Seq: 2,
		},
		{
			Content: genai.Content{
				Role: "user",
				Parts: []*genai.Part{
					{
						FunctionResponse: &genai.FunctionResponse{
							Name: "run_command",
							Response: map[string]any{
								"output": "line-one\nline-two with null\x00byte and macro " + liveMacro,
							},
						},
					},
				},
			},
			Seq: 3,
		},
	}

	writePersistedSession(t, agentDir, preTurns)
	commitAgentSnapshot(t, agentDir, "model\nAGENT2AGENT: {}", baseTime)
	writePersistedSession(t, agentDir, []PersistedTurn{})
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", baseTime.Add(time.Minute))

	res, err := LoadOldSession(agentDir, 1)
	if err != nil {
		t.Fatalf("LoadOldSession: %v", err)
	}

	// Verify entry is readable via normal GetScratchpad and SearchScratchpad (not rejected as binary!)
	got, err := GetScratchpad(agentDir, res.ScratchpadID, nil, nil)
	if err != nil {
		t.Fatalf("GetScratchpad failed (stray control bytes or binary?): %v", err)
	}

	// 1. Macros stay verbatim as written (live macro NOT expanded, doubled macro NOT un-doubled)
	if !strings.Contains(got, liveMacro) {
		t.Fatalf("live macro did not stay verbatim:\n%s", got)
	}
	if !strings.Contains(got, doubledMacro) {
		t.Fatalf("doubled macro did not stay verbatim:\n%s", got)
	}
	if strings.Contains(got, "SHOULD_NEVER_EXPAND_THIS_LIVE_PAYLOAD") {
		t.Fatalf("live macro was expanded! output:\n%s", got)
	}

	// 2. Images and binaries become one-line summaries with type and size
	if !strings.Contains(got, "[image: image/png, 12 bytes]") {
		t.Fatalf("expected one-line PNG summary, got:\n%s", got)
	}
	if !strings.Contains(got, "[binary: application/pdf, 29 bytes]") {
		t.Fatalf("expected one-line PDF summary, got:\n%s", got)
	}

	// 3. Thinking stays; signatures and reasoning_details are stripped
	if !strings.Contains(got, "[thinking]\nmy private reasoning stays visible") {
		t.Fatalf("expected thinking text to remain:\n%s", got)
	}
	if strings.Contains(got, "OPAQUE_SIGNATURE_MUST_BE_STRIPPED") ||
		strings.Contains(got, "SECRET_REASONING_DETAIL_MUST_BE_STRIPPED") ||
		strings.Contains(got, "SIGNATURE_ONLY_PART") {
		t.Fatalf("signatures/reasoning_details leaked into transcript:\n%s", got)
	}

	// 4. Turn markers, tool call, tool result with real line breaks
	if !strings.Contains(got, "--- Turn 1 (user) ---") || !strings.Contains(got, "--- Turn 2 (model) ---") || !strings.Contains(got, "--- Turn 3 (user) ---") {
		t.Fatalf("missing turn markers:\n%s", got)
	}
	if !strings.Contains(got, "[tool_call: run_command]") || !strings.Contains(got, "[tool_result: run_command]") {
		t.Fatalf("missing tool call/result labels:\n%s", got)
	}
	if !strings.Contains(got, "line-one\nline-two with null\\x00byte") {
		t.Fatalf("expected real line breaks and sanitized NUL byte in tool result:\n%s", got)
	}

	// 5. Very long lines are wrapped
	for i, ln := range strings.Split(got, "\n") {
		if len([]rune(ln)) > oldSessionMaxLineRunes {
			t.Fatalf("line %d exceeds max width (%d > %d): %q", i+1, len([]rune(ln)), oldSessionMaxLineRunes, ln)
		}
	}

	// 6. SearchScratchpad works cleanly on the created entry
	searchRes, err := SearchScratchpad(agentDir, res.ScratchpadID, "line-two", nil, false, 10)
	if err != nil {
		t.Fatalf("SearchScratchpad: %v", err)
	}
	if searchRes.TotalMatches != 1 {
		t.Fatalf("expected 1 search match, got %d", searchRes.TotalMatches)
	}
}

func TestLoadOldSession_DotEnvUnreachableAndWorktreeIndexUnchanged(t *testing.T) {
	_, agentDir := initTestGitAgent(t)
	baseTime := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)

	const envSecret = "DOTENV_SUPER_SECRET_TOKEN_987654321"
	if err := os.WriteFile(filepath.Join(agentDir, ".env"), []byte("API_SECRET="+envSecret+"\n"), 0600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("ordinary-session-turn", "user"), Seq: 1},
	})
	commitAgentSnapshot(t, agentDir, "user\nAGENT2AGENT: {}", baseTime)
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("post-compact-turn", "user"), Seq: 2},
	})
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", baseTime.Add(time.Minute))

	// Check tool declaration schema has ONLY compactions_ago (no agent, path, or commit argument)
	toolMap, decls, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools: %v", err)
	}
	if _, ok := toolMap[LoadOldSessionToolName]; !ok {
		t.Fatalf("missing %s tool", LoadOldSessionToolName)
	}
	var foundDecl *genai.FunctionDeclaration
	for _, d := range decls {
		if d != nil && d.Name == LoadOldSessionToolName {
			foundDecl = d
			break
		}
	}
	if foundDecl == nil {
		t.Fatalf("missing FunctionDeclaration for %s", LoadOldSessionToolName)
	}
	declJSON, err := json.Marshal(foundDecl)
	if err != nil {
		t.Fatalf("marshal decl: %v", err)
	}
	var declObj map[string]any
	if err := json.Unmarshal(declJSON, &declObj); err != nil {
		t.Fatalf("unmarshal decl: %v", err)
	}
	// Check parameters/parametersJsonSchema properties contain only compactions_ago
	var propNames []string
	for _, key := range []string{"parameters", "parametersJsonSchema"} {
		if params, ok := declObj[key].(map[string]any); ok {
			if props, ok := params["properties"].(map[string]any); ok {
				for name := range props {
					propNames = append(propNames, name)
				}
			}
		}
	}
	if len(propNames) != 1 || propNames[0] != "compactions_ago" {
		t.Fatalf("expected load_old_session schema to expose ONLY compactions_ago, got %v (decl: %s)", propNames, string(declJSON))
	}

	// Create BOTH a staged index change AND an unstaged working tree edit before running LoadOldSession
	stagedFile := filepath.Join(agentDir, "WORKBOOK.md")
	if err := os.WriteFile(stagedFile, []byte("staged-content-v1\n"), 0644); err != nil {
		t.Fatalf("write staged file: %v", err)
	}
	repo, err := git.PlainOpen(agentDir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("WORKBOOK.md"); err != nil {
		t.Fatalf("git add WORKBOOK.md: %v", err)
	}
	// Now modify WORKBOOK.md in working tree so staged != worktree, and modify session.jsonl unstaged
	if err := os.WriteFile(stagedFile, []byte("unstaged-edit-v2\n"), 0644); err != nil {
		t.Fatalf("write unstaged edit: %v", err)
	}
	dirtySession := `{"role":"user","parts":[{"text":"dirty-uncommitted-turn"}]}` + "\n"
	if err := os.WriteFile(filepath.Join(agentDir, SessionFileName), []byte(dirtySession), 0644); err != nil {
		t.Fatalf("write dirty session: %v", err)
	}

	indexBefore, err := os.ReadFile(filepath.Join(agentDir, ".git", "index"))
	if err != nil {
		t.Fatalf("read .git/index before: %v", err)
	}
	headBefore, err := GetWorkspaceHeadCommit(agentDir)
	if err != nil {
		t.Fatalf("HEAD before: %v", err)
	}

	res, err := LoadOldSession(agentDir, 1)
	if err != nil {
		t.Fatalf("LoadOldSession: %v", err)
	}

	// Verify nothing from .env appears in result JSON or scratchpad content
	resJSON, _ := json.Marshal(res)
	if strings.Contains(string(resJSON), envSecret) {
		t.Fatalf(".env secret leaked into tool result")
	}
	spText, err := GetScratchpad(agentDir, res.ScratchpadID, nil, nil)
	if err != nil {
		t.Fatalf("GetScratchpad: %v", err)
	}
	if strings.Contains(spText, envSecret) {
		t.Fatalf(".env secret leaked into scratchpad content")
	}

	// Verify HEAD, .git/index, staged file, and dirty session.jsonl are completely unchanged!
	headAfter, err := GetWorkspaceHeadCommit(agentDir)
	if err != nil {
		t.Fatalf("HEAD after: %v", err)
	}
	if headAfter != headBefore {
		t.Fatalf("HEAD changed: %s -> %s", headBefore, headAfter)
	}
	indexAfter, err := os.ReadFile(filepath.Join(agentDir, ".git", "index"))
	if err != nil {
		t.Fatalf("read .git/index after: %v", err)
	}
	if string(indexBefore) != string(indexAfter) {
		t.Fatalf(".git/index was modified by LoadOldSession")
	}
	gotWorkbook, _ := os.ReadFile(stagedFile)
	if string(gotWorkbook) != "unstaged-edit-v2\n" {
		t.Fatalf("working tree WORKBOOK.md was modified: %q", string(gotWorkbook))
	}
	gotSession, _ := os.ReadFile(filepath.Join(agentDir, SessionFileName))
	if string(gotSession) != dirtySession {
		t.Fatalf("working tree session.jsonl was modified: %q", string(gotSession))
	}
}

type loadOldSessionCompactionStub struct {
	calls              int32
	tryCallOnFirstTurn bool
	sawDenial          bool
	firstToolsJSON     []byte
}

func (m *loadOldSessionCompactionStub) Name() string { return "load-old-session-compaction-stub" }

func (m *loadOldSessionCompactionStub) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		n := atomic.AddInt32(&m.calls, 1)
		if n == 1 && req.Config != nil {
			m.firstToolsJSON, _ = json.Marshal(req.Config.Tools)
		}
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				if p != nil && p.FunctionResponse != nil {
					if v, ok := p.FunctionResponse.Response["result"].(string); ok && strings.Contains(v, "denied: tools are unavailable during compaction") {
						m.sawDenial = true
					}
				}
			}
		}
		if n == 1 && m.tryCallOnFirstTurn {
			yield(&model.LLMResponse{
				Content: &genai.Content{
					Role: "model",
					Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{Name: LoadOldSessionToolName, Args: map[string]any{"compactions_ago": 1}}},
					},
				},
			}, nil)
			return
		}
		yield(&model.LLMResponse{
			Content: &genai.Content{
				Role:  "model",
				Parts: []*genai.Part{{Text: "Summary completed cleanly with load_old_session denied."}},
			},
		}, nil)
	}
}

func TestLoadOldSession_CompactionPreservesToolsAndDeniesCallAndReminderBehavior(t *testing.T) {
	// 1. With git repo: normal and compaction requests carry identical tool declarations
	// (including load_old_session, preserving D45 cache-prefix identity), while calling
	// load_old_session during compaction is denied by the compaction callback and creates
	// no scratchpad entry. Also checks the reminder line on default, custom, off, and non-git.
	_, agentDir := initTestGitAgent(t)
	baseTime := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("turn one", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("reply one", "model"), Seq: 2},
		{Content: *genai.NewContentFromText("turn two", "user"), Seq: 3},
		{Content: *genai.NewContentFromText("reply two", "model"), Seq: 4},
	})
	commitAgentSnapshot(t, agentDir, "user\nAGENT2AGENT: {}", baseTime)
	// Seed one prior compaction so load_old_session WOULD succeed if it were not denied
	commitAgentSnapshot(t, agentDir, "compact\nAGENT2AGENT: {}", baseTime.Add(time.Minute))
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("turn one", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("reply one", "model"), Seq: 2},
		{Content: *genai.NewContentFromText("turn two", "user"), Seq: 3},
		{Content: *genai.NewContentFromText("reply two", "model"), Seq: 4},
	})
	commitAgentSnapshot(t, agentDir, "model\nAGENT2AGENT: {}", baseTime.Add(2*time.Minute))

	toolMap, _, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools: %v", err)
	}
	loadTool, ok := toolMap[LoadOldSessionToolName]
	if !ok {
		t.Fatalf("expected load_old_session in toolMap for normal turns")
	}
	var toolsList []tool.Tool
	for _, tl := range toolMap {
		toolsList = append(toolsList, tl)
	}
	sort.Slice(toolsList, func(i, j int) bool { return toolsList[i].Name() < toolsList[j].Name() })

	// Capture the exact tool declarations sent on a normal turn.
	runtimeCfg := &RuntimeConfig{ContextWindow: 100000}
	normalStub := &loadOldSessionCompactionStub{}
	normalAgent, err := BuildADKAgentWithConfig("agent", "system", DefaultMaxToolTurns, runtimeCfg, normalStub, toolsList...)
	if err != nil {
		t.Fatalf("build normal agent: %v", err)
	}
	sessSvc := session.InMemoryService()
	createdSess, err := sessSvc.Create(context.Background(), &session.CreateRequest{
		AppName:   "wackypub",
		UserID:    "user",
		SessionID: "normal-tools-check",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	normalRunner, err := runner.New(runner.Config{AppName: "wackypub", Agent: normalAgent, SessionService: sessSvc})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	for _, err := range normalRunner.Run(context.Background(), "user", createdSess.Session.ID(), genai.NewContentFromText("hi", "user"), agent.RunConfig{}) {
		if err != nil {
			t.Fatalf("normal run: %v", err)
		}
	}

	// Now run compaction with the same toolsList: declarations must be byte-identical to
	// the normal request, and an attempted call to load_old_session must be denied.
	compactStub := &loadOldSessionCompactionStub{tryCallOnFirstTurn: true}
	compacted, denials, err := compactionRunWithToolDenied(t, agentDir, runtimeCfg, compactStub, toolsList...)
	if err != nil {
		t.Fatalf("compaction failed: %v", err)
	}
	if !compacted {
		t.Fatalf("expected compaction to occur")
	}
	if !strings.Contains(string(normalStub.firstToolsJSON), LoadOldSessionToolName) {
		t.Fatalf("normal request tools missing %s: %s", LoadOldSessionToolName, string(normalStub.firstToolsJSON))
	}
	if !reflect.DeepEqual(normalStub.firstToolsJSON, compactStub.firstToolsJSON) {
		t.Fatalf("compaction tool declarations differ from normal turn (breaks D45 cache prefix):\nnormal:  %s\ncompact: %s",
			string(normalStub.firstToolsJSON), string(compactStub.firstToolsJSON))
	}
	if denials != 1 || !compactStub.sawDenial {
		t.Fatalf("expected load_old_session call during compaction to be denied (denials=%d, sawDenial=%v)", denials, compactStub.sawDenial)
	}
	items, count, _, err := ListScratchpads(agentDir)
	if err != nil {
		t.Fatalf("ListScratchpads: %v", err)
	}
	if count != 0 || len(items) != 0 {
		t.Fatalf("load_old_session must not create a scratchpad entry during compaction; got %d entries", count)
	}

	// Verify the reminder line was appended to the default compaction notice
	afterTurns, err := ReadPersistedTurns(agentDir)
	if err != nil {
		t.Fatalf("ReadPersistedTurns: %v", err)
	}
	lastText := afterTurns[len(afterTurns)-1].Parts[0].Text
	if !strings.Contains(lastText, oldSessionCompactionReminder) {
		t.Fatalf("expected compaction notice to include reminder line, got:\n%s", lastText)
	}

	// 2. Custom notice text also gets the extra line
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("c1", "user"), Seq: 10},
		{Content: *genai.NewContentFromText("r1", "model"), Seq: 11},
		{Content: *genai.NewContentFromText("c2", "user"), Seq: 12},
		{Content: *genai.NewContentFromText("r2", "model"), Seq: 13},
	})
	customStub := &loadOldSessionCompactionStub{calls: 1} // skip tool call, emit summary directly
	var d2 int64
	ca2, err := BuildADKAgentWithConfigAndTrackerForCompaction("agent", "system", DefaultMaxToolTurns, runtimeCfg, customStub, agentDir, nil, &d2, loadTool)
	if err != nil {
		t.Fatalf("build compaction agent: %v", err)
	}
	customCfg := &CompactConfig{AppendOnly: true, CompactPct: 50, CompactionNotice: "Custom agent notice.", Prompt: "Summarize."}
	if _, err := CheckAndCompactSession(context.Background(), agentDir, runtimeCfg, ca2, true, customCfg, &d2); err != nil {
		t.Fatalf("custom notice compaction failed: %v", err)
	}
	afterCustom, _ := ReadPersistedTurns(agentDir)
	customNoticeText := afterCustom[len(afterCustom)-1].Parts[0].Text
	if !strings.Contains(customNoticeText, "Custom agent notice.") || !strings.Contains(customNoticeText, oldSessionCompactionReminder) {
		t.Fatalf("custom notice should preserve custom text AND append reminder, got:\n%s", customNoticeText)
	}

	// 3. Switched-off notice (empty string) stays off
	writePersistedSession(t, agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("s1", "user"), Seq: 20},
		{Content: *genai.NewContentFromText("sr1", "model"), Seq: 21},
		{Content: *genai.NewContentFromText("s2", "user"), Seq: 22},
		{Content: *genai.NewContentFromText("sr2", "model"), Seq: 23},
	})
	offStub := &loadOldSessionCompactionStub{calls: 1}
	ca3, err := BuildADKAgentWithConfigAndTrackerForCompaction("agent", "system", DefaultMaxToolTurns, runtimeCfg, offStub, agentDir, nil, nil, loadTool)
	if err != nil {
		t.Fatalf("build compaction agent: %v", err)
	}
	offCfg := &CompactConfig{AppendOnly: true, CompactPct: 50, CompactionNotice: "", Prompt: "Summarize."}
	if _, err := CheckAndCompactSession(context.Background(), agentDir, runtimeCfg, ca3, true, offCfg, nil); err != nil {
		t.Fatalf("off-notice compaction failed: %v", err)
	}
	afterOff, _ := ReadPersistedTurns(agentDir)
	for _, turn := range afterOff {
		for _, p := range turn.Parts {
			if p != nil && strings.Contains(p.Text, "<COMPACTION_NOTICE>") {
				t.Fatalf("expected no compaction notice when switched off, got:\n%s", p.Text)
			}
		}
	}

	// 4. Agent WITHOUT git repo does NOT get the reminder line
	noGitDir := t.TempDir()
	writePersistedSession(t, noGitDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("ng1", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("ngr1", "model"), Seq: 2},
		{Content: *genai.NewContentFromText("ng2", "user"), Seq: 3},
		{Content: *genai.NewContentFromText("ngr2", "model"), Seq: 4},
	})
	noGitStub := &loadOldSessionCompactionStub{calls: 1}
	caNoGit, err := BuildADKAgentWithConfigAndTrackerForCompaction("agent", "system", DefaultMaxToolTurns, runtimeCfg, noGitStub, noGitDir, nil, nil)
	if err != nil {
		t.Fatalf("build no-git compaction agent: %v", err)
	}
	if _, err := CheckAndCompactSession(context.Background(), noGitDir, runtimeCfg, caNoGit, true, nil, nil); err != nil {
		t.Fatalf("no-git compaction failed: %v", err)
	}
	afterNoGit, _ := ReadPersistedTurns(noGitDir)
	noGitNotice := afterNoGit[len(afterNoGit)-1].Parts[0].Text
	if !strings.Contains(noGitNotice, "<COMPACTION_NOTICE>") {
		t.Fatalf("expected normal compaction notice for non-git agent, got:\n%s", noGitNotice)
	}
	if strings.Contains(noGitNotice, LoadOldSessionToolName) {
		t.Fatalf("non-git agent notice must NOT mention load_old_session, got:\n%s", noGitNotice)
	}
}

func TestLoadOldSession_SymlinkSessionRefusedAndConcurrentCallsSafe(t *testing.T) {
	// 1. Symlink session.jsonl -> .env in git tree must be refused and never leak .env.
	_, symDir := initTestGitAgent(t)
	baseTime := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	if err := os.WriteFile(filepath.Join(symDir, ".env"), []byte("SECRET=SYMLINK_LEAK_GUARD\n"), 0600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	if err := os.Symlink(".env", filepath.Join(symDir, SessionFileName)); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	commitAgentSnapshot(t, symDir, "user\nAGENT2AGENT: {}", baseTime)
	_ = os.Remove(filepath.Join(symDir, SessionFileName))
	writePersistedSession(t, symDir, []PersistedTurn{})
	commitAgentSnapshot(t, symDir, "compact\nAGENT2AGENT: {}", baseTime.Add(time.Minute))

	if _, err := LoadOldSession(symDir, 1); err == nil {
		t.Fatalf("expected symlink session.jsonl in commit to be refused")
	}

	// 2. Concurrent LoadOldSession calls are race-free and produce distinct scratchpad IDs.
	_, concDir := initTestGitAgent(t)
	writePersistedSession(t, concDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("concurrent-turn-1", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("concurrent-reply-1", "model"), Seq: 2},
	})
	commitAgentSnapshot(t, concDir, "model\nAGENT2AGENT: {}", baseTime)
	writePersistedSession(t, concDir, []PersistedTurn{})
	commitAgentSnapshot(t, concDir, "compact\nAGENT2AGENT: {}", baseTime.Add(time.Minute))

	const workers = 6
	ids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := LoadOldSession(concDir, 1)
			if err != nil {
				errs[idx] = err
				return
			}
			ids[idx] = res.ScratchpadID
		}(i)
	}
	wg.Wait()
	seen := make(map[string]bool)
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if ids[i] == "" || seen[ids[i]] {
			t.Fatalf("expected unique non-empty scratchpad IDs, got %v", ids)
		}
		seen[ids[i]] = true
	}
}
