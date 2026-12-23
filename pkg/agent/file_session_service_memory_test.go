package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestAppendEventSkipsOnlySyntheticMemoryTurn(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	agentDir := filepath.Join(wsDir, "bob")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "MEMORY.md"), []byte("Fact A"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewFileSessionService(wsDir)
	getResp, err := svc.Get(ctx, &session.GetRequest{SessionID: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	sess := getResp.Session
	if sess.Events().Len() == 0 || sess.Events().At(0).InvocationID != "turn_0" {
		t.Fatalf("expected synthetic memory event turn_0")
	}
	before := sess.Events().Len()
	if err := svc.AppendEvent(ctx, sess, sess.Events().At(0)); err != nil {
		t.Fatal(err)
	}
	if sess.Events().Len() != before {
		t.Fatal("synthetic memory event was appended to the in-memory session")
	}
	if data, err := os.ReadFile(filepath.Join(agentDir, "session.jsonl")); err == nil && strings.Contains(string(data), "PERSISTENT_MEMORY") {
		t.Fatal("synthetic memory event was persisted")
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	modelEvent := session.NewEvent(ctx, "model-invocation")
	modelEvent.Author = "bob"
	modelEvent.Content = genai.NewContentFromText("model reply quoting <PERSISTENT_MEMORY> tag", "model")
	if err := svc.AppendEvent(ctx, sess, modelEvent); err != nil {
		t.Fatal(err)
	}
	userEvent := session.NewEvent(ctx, "user-invocation")
	userEvent.Author = "user"
	userEvent.Content = genai.NewContentFromText("user message quoting <PERSISTENT_MEMORY> tag", "user")
	if err := svc.AppendEvent(ctx, sess, userEvent); err != nil {
		t.Fatal(err)
	}
	exactUserEvent := session.NewEvent(ctx, "exact-user-invocation")
	exactUserEvent.Author = "user"
	exactUserEvent.Content = genai.NewContentFromText(FormatPersistentMemoryTurn("Fact A"), "user")
	if err := svc.AppendEvent(ctx, sess, exactUserEvent); err != nil {
		t.Fatal(err)
	}

	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 3 {
		t.Fatalf("expected model, user and exact-quote user turns, got %d", len(turns))
	}
	if turns[0].Role != "model" || !strings.Contains(turns[0].Parts[0].Text, "model reply quoting") {
		t.Fatalf("model reply was not saved: %#v", turns[0])
	}
	if turns[1].Role != "user" || !strings.Contains(turns[1].Parts[0].Text, "user message quoting") {
		t.Fatalf("user message was not saved: %#v", turns[1])
	}
	if turns[2].Role != "user" || turns[2].Parts[0].Text != FormatPersistentMemoryTurn("Fact A") {
		t.Fatalf("exact-quote user message was not saved: %#v", turns[2])
	}
}
