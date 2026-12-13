package agent

import (
	"os"
	"path/filepath"
	"testing"

	adkopenai "github.com/achetronic/adk-utils-go/genai/openai"
	"google.golang.org/genai"
)

func TestStripSessionThinking(t *testing.T) {
	tempDir := t.TempDir()

	turns := []*genai.Content{
		genai.NewContentFromText("hello", "user"),
		{Role: "model", Parts: []*genai.Part{
			reasoningDetailPart("let me think about it", nil),
			{FunctionCall: &genai.FunctionCall{Name: "run_command", Args: map[string]any{"command": "ls"}},
				ThoughtSignature: []byte("sig-2")},
			{Text: "ran it"},
		}},
		{Role: "user", Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "run_command", Response: map[string]any{"output": "ok"}}},
			{Text: "thanks"},
		}},
		{Role: "model", Parts: []*genai.Part{{Text: "loop loop loop", Thought: true}}},
		{Role: "model", Parts: []*genai.Part{
			{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte("img")},
				ThoughtSignature: []byte("sig-3")},
			{Text: "here is the image"},
		}},
	}
	if err := WriteSessionTurns(tempDir, turns); err != nil {
		t.Fatalf("failed to write session turns: %v", err)
	}
	sessionPath := filepath.Join(tempDir, SessionFileName)
	orig, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("failed to read original session: %v", err)
	}

	modified, backupPath, err := StripSessionThinking(tempDir)
	if err != nil {
		t.Fatalf("StripSessionThinking failed: %v", err)
	}
	if modified != 3 {
		t.Errorf("expected 3 turns modified, got %d", modified)
	}
	if backupPath == "" {
		t.Fatalf("expected a backup path, got none")
	}
	if b, err := os.ReadFile(backupPath); err != nil || string(b) != string(orig) {
		t.Errorf("backup %q does not match the original session", backupPath)
	}

	reread, err := ReadSessionTurns(tempDir)
	if err != nil {
		t.Fatalf("failed to re-read session: %v", err)
	}
	if len(reread) != len(turns) {
		t.Fatalf("expected %d turns (thinking-only turn kept), got %d", len(turns), len(reread))
	}
	for i, tr := range reread {
		for _, p := range tr.Parts {
			if p.Thought {
				t.Errorf("turn %d still has a Thought part: %+v", i, p)
			}
			if len(p.ThoughtSignature) > 0 {
				t.Errorf("turn %d still carries a ThoughtSignature", i)
			}
			if _, ok := p.PartMetadata[adkopenai.ReasoningDetailMetadataKey]; ok {
				t.Errorf("turn %d still carries reasoning_details", i)
			}
		}
	}
	if reread[1].Parts[0].FunctionCall == nil || reread[1].Parts[0].FunctionCall.Name != "run_command" {
		t.Errorf("expected the tool call to survive, got %+v", reread[1].Parts)
	}
	if reread[2].Parts[0].FunctionResponse == nil {
		t.Errorf("expected the tool result to survive, got %+v", reread[2].Parts)
	}
	if len(reread[3].Parts) != 0 {
		t.Errorf("expected the thinking-only turn to be kept empty, got %+v", reread[3].Parts)
	}
	if reread[4].Parts[0].InlineData == nil {
		t.Errorf("expected the media part to survive, got %+v", reread[4].Parts)
	}

	// Replay proxy: the stripped session must clean without losing the tool pairing.
	var sawFC, sawFR bool
	for _, c := range CleanSessionTurns(reread) {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				sawFC = true
			}
			if p.FunctionResponse != nil {
				sawFR = true
			}
		}
	}
	if !sawFC || !sawFR {
		t.Errorf("replay lost the tool pairing: sawFC=%v sawFR=%v", sawFC, sawFR)
	}
}

func TestStripSessionThinking_NoThinkingUnchanged(t *testing.T) {
	tempDir := t.TempDir()
	turns := []*genai.Content{
		genai.NewContentFromText("hello", "user"),
		{Role: "model", Parts: []*genai.Part{
			{Text: "hi"},
			{FunctionCall: &genai.FunctionCall{Name: "run_command", Args: map[string]any{"command": "ls"}}},
		}},
	}
	if err := WriteSessionTurns(tempDir, turns); err != nil {
		t.Fatalf("failed to write session turns: %v", err)
	}
	sessionPath := filepath.Join(tempDir, SessionFileName)
	before, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("failed to read session: %v", err)
	}

	modified, backupPath, err := StripSessionThinking(tempDir)
	if err != nil {
		t.Fatalf("StripSessionThinking failed: %v", err)
	}
	if modified != 0 || backupPath != "" {
		t.Errorf("expected 0 modified and no backup, got %d, %q", modified, backupPath)
	}
	after, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("failed to re-read session: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("expected the session file to be byte-identical")
	}
	if matches, _ := filepath.Glob(filepath.Join(tempDir, "session.jsonl.bak-*")); len(matches) != 0 {
		t.Errorf("unexpected backup files: %v", matches)
	}
}

func TestStripSessionThinking_SignatureOnlyTurns(t *testing.T) {
	tempDir := t.TempDir()
	turns := []*genai.Content{
		genai.NewContentFromText("hello", "user"),
		{Role: "model", Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{Name: "run_command", Args: map[string]any{"command": "ls"}},
				ThoughtSignature: []byte("sig")},
		}},
	}
	if err := WriteSessionTurns(tempDir, turns); err != nil {
		t.Fatalf("failed to write session turns: %v", err)
	}

	modified, backupPath, err := StripSessionThinking(tempDir)
	if err != nil {
		t.Fatalf("StripSessionThinking failed: %v", err)
	}
	if modified != 1 || backupPath == "" {
		t.Errorf("expected 1 modified turn and a backup, got %d, %q", modified, backupPath)
	}

	reread, err := ReadSessionTurns(tempDir)
	if err != nil {
		t.Fatalf("failed to re-read session: %v", err)
	}
	if reread[1].Parts[0].FunctionCall == nil {
		t.Errorf("expected the signed tool call to survive, got %+v", reread[1].Parts)
	}
	if len(reread[1].Parts[0].ThoughtSignature) != 0 {
		t.Errorf("expected the signature stripped from the surviving tool call")
	}
}
