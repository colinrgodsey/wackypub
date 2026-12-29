package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/genai"
)

// macroText builds a scratchpad macro the way a caller writes one, from pieces so that no
// text in this file is a macro itself.
func macroText(id string) string {
	return "<SCRATCHPAD" + "_DATA id=\"" + id + "\" />"
}

func doubledMacroText(id string) string {
	return "<" + macroText(id) + ">"
}

func macroChoiceText(liveID string) string {
	return "start\n" +
		"live: " + macroText(liveID) + "\n" +
		"dead: " + macroText("qqqqqqqq") + "\n" +
		"doubled: " + doubledMacroText(liveID) + "\n" +
		"end"
}

// With macros off the text is stored byte for byte: a live macro, a macro whose id does
// not exist, and the doubled escape form all arrive exactly as written.
func TestCreateScratchpad_MacrosOffStoresTextVerbatim(t *testing.T) {
	agentDir := t.TempDir()
	live, err := CreateScratchpad(agentDir, "LIVE-ENTRY-CONTENT", "test", false)
	if err != nil {
		t.Fatalf("seed live entry: %v", err)
	}
	text := macroChoiceText(live.ID)

	stored, err := CreateScratchpad(agentDir, text, "cli", false)
	if err != nil {
		t.Fatalf("create with macros off: %v", err)
	}
	if stored.Text != text {
		t.Fatalf("stored text changed:\n got %q\nwant %q", stored.Text, text)
	}
	if len(stored.Warnings) > 0 || stored.Warning != "" {
		t.Fatalf("macros off should not warn, got %v", stored.Warnings)
	}
	back, err := GetScratchpad(agentDir, stored.ID, nil, nil)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if back != text {
		t.Fatalf("read back differs:\n got %q\nwant %q", back, text)
	}
}

// With macros on the same text is filled in as before: the live macro becomes the entry's
// content, the dead one stays and warns, and the doubled form loses its extra brackets.
func TestCreateScratchpad_MacrosOnFillsInTheSameText(t *testing.T) {
	agentDir := t.TempDir()
	live, err := CreateScratchpad(agentDir, "LIVE-ENTRY-CONTENT", "test", false)
	if err != nil {
		t.Fatalf("seed live entry: %v", err)
	}
	text := macroChoiceText(live.ID)

	stored, err := CreateScratchpad(agentDir, text, "create_scratchpad", true)
	if err != nil {
		t.Fatalf("create with macros on: %v", err)
	}
	if !strings.Contains(stored.Text, "live: LIVE-ENTRY-CONTENT\n") {
		t.Fatalf("live macro was not filled in: %q", stored.Text)
	}
	if !strings.Contains(stored.Text, "dead: "+macroText("qqqqqqqq")+"\n") {
		t.Fatalf("dead macro should stay as written: %q", stored.Text)
	}
	if !strings.Contains(stored.Text, "doubled: "+macroText(live.ID)+"\n") {
		t.Fatalf("doubled form should lose its extra brackets only: %q", stored.Text)
	}
	if len(stored.Warnings) == 0 {
		t.Fatalf("expected a warning for the missing entry, got none")
	}
}

// ExpandMacros is a choice on the protocol request: unset (or false) stores the text as
// sent, true fills the macros in.
func TestAgentSDK_CreateScratchpad_ExpandMacrosOptional(t *testing.T) {
	sdk, agentID := setupScratchDataAgent(t)
	ctx := context.Background()

	seed, err := sdk.CreateScratchpad(ctx, &agentv1.CreateScratchpadRequest{
		AgentId:   agentID,
		Text:      "LIVE-ENTRY-CONTENT",
		CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("seed entry: %v", err)
	}
	text := "before " + macroText(seed.GetEntry().GetEntryId()) + " after"

	omitted, err := sdk.CreateScratchpad(ctx, &agentv1.CreateScratchpadRequest{
		AgentId:   agentID,
		Text:      text,
		CreatedBy: "cli",
	})
	if err != nil {
		t.Fatalf("create with the field unset: %v", err)
	}
	if got := omitted.GetEntry().GetText(); got != text {
		t.Fatalf("field unset should store the text as sent:\n got %q\nwant %q", got, text)
	}

	explicitOff, err := sdk.CreateScratchpad(ctx, &agentv1.CreateScratchpadRequest{
		AgentId:      agentID,
		Text:         text,
		CreatedBy:    "cli",
		ExpandMacros: false,
	})
	if err != nil {
		t.Fatalf("create with expand_macros false: %v", err)
	}
	if got := explicitOff.GetEntry().GetText(); got != text {
		t.Fatalf("expand_macros false should store the text as sent:\n got %q\nwant %q", got, text)
	}

	explicitOn, err := sdk.CreateScratchpad(ctx, &agentv1.CreateScratchpadRequest{
		AgentId:      agentID,
		Text:         text,
		CreatedBy:    "cli",
		ExpandMacros: true,
	})
	if err != nil {
		t.Fatalf("create with expand_macros true: %v", err)
	}
	if got, want := explicitOn.GetEntry().GetText(), "before LIVE-ENTRY-CONTENT after"; got != want {
		t.Fatalf("expand_macros true should fill the macro in:\n got %q\nwant %q", got, want)
	}

	// The stored text is what the read side sees too, not just the reply.
	readBack, err := sdk.GetScratchpad(ctx, &agentv1.GetScratchpadRequest{
		AgentId: agentID,
		EntryId: omitted.GetEntry().GetEntryId(),
	})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if readBack.GetText() != text {
		t.Fatalf("read back differs:\n got %q\nwant %q", readBack.GetText(), text)
	}
	if _, err := os.Stat(filepath.Join(sdk.AgentDir(agentID), ScratchpadDirName)); err != nil {
		t.Fatalf("scratchpad dir: %v", err)
	}
}

// The agent's own create_scratchpad tool still fills macros in: the tool is there to join
// entries without reading them (D28).
func TestCreateScratchpadToolStillJoinsEntries(t *testing.T) {
	wsDir := t.TempDir()
	agentDir := filepath.Join(wsDir, "bob")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(agentDir, 0o755))
	must(os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("Prompt"), 0o644))
	must(os.WriteFile(filepath.Join(agentDir, AllowedAgentsFile), []byte("bob\n"), 0o644))

	live, err := CreateScratchpad(agentDir, "JOINED-PART", "test", false)
	must(err)
	arg := "head " + macroText(live.ID) + " tail"

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion",
			"created": time.Now().Unix(), "model": "test-model",
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		}
		if calls == 1 {
			resp["choices"] = []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{
					"role": "assistant", "content": nil,
					"tool_calls": []any{map[string]any{
						"id": "call_1", "type": "function",
						"function": map[string]any{
							"name":      "create_scratchpad",
							"arguments": fmt.Sprintf("{ \"text\": %q }", arg),
						},
					}},
				},
			}}
		} else {
			resp["choices"] = []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "done"},
			}}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	runtimeJSON := fmt.Sprintf(`{"provider":"openai","endpoint":%q,"model":"test-model","apiKey":"k","contextWindow":100000}`, srv.URL)
	must(os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(runtimeJSON), 0o644))

	fa, err := LoadFolderAgent(wsDir, "bob", 20)
	must(err)
	if _, err := AppendSessionContent(agentDir, genai.NewContentFromText("join", "user")); err != nil {
		t.Fatal(err)
	}
	if _, err := fa.GenerateTurn(context.Background()); err != nil {
		t.Logf("GenerateTurn returned: %v", err)
	}

	items, _, _, err := ListScratchpads(agentDir)
	must(err)
	var joined string
	for _, it := range items {
		if it.ID == live.ID || it.CreatedBy != "create_scratchpad" {
			continue
		}
		text, err := GetScratchpad(agentDir, it.ID, nil, nil)
		must(err)
		joined = text
	}
	if joined != "head JOINED-PART tail" {
		t.Fatalf("create_scratchpad tool did not join the entry: %q", joined)
	}
}

// run_command fills the running agent's own macros in before the command starts (D18/D28);
// that is unchanged, so the sender's text reaches the CLI already filled in.
func TestRunCommandStillExpandsTheSendersMacros(t *testing.T) {
	agentDir := t.TempDir()
	live, err := CreateScratchpad(agentDir, "SENDER-PAYLOAD", "test", false)
	if err != nil {
		t.Fatalf("seed entry: %v", err)
	}
	text := "note " + macroText(live.ID)

	args, warnings, err := prepareToolArgs(agentDir, []string{text})
	if err != nil {
		t.Fatalf("prepareToolArgs: %v", err)
	}
	if len(args) != 1 || args[0] != "note SENDER-PAYLOAD" {
		t.Fatalf("args not expanded: %v", args)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	reader, closeFile, warnings, err := prepareToolStdin(agentDir, text, nil)
	if err != nil {
		t.Fatalf("prepareToolStdin: %v", err)
	}
	if closeFile != nil {
		defer closeFile.Close()
	}
	if reader == nil {
		t.Fatal("prepareToolStdin returned no reader")
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stdin: %v", err)
	}
	if string(got) != "note SENDER-PAYLOAD" {
		t.Fatalf("stdin not expanded: %q", string(got))
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
}
