package agent

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// TestSDKReadSession_AfterSeq pins the incremental-read contract: ReadSession returns
// only turns with a seq strictly greater than after_seq, so a sync cursor pays for the
// delta instead of the whole session. AfterSeq zero (the default) must return everything.
func TestSDKReadSession_AfterSeq(t *testing.T) {
	tempDir := t.TempDir()
	sdk := NewSDK(tempDir)
	agentID := "cursor_agent"
	agentDir := sdk.AgentDir(agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, AllowedAgentsFile), []byte(agentID+"\n"), 0644); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	origCwd, _ := os.Getwd()
	if err := os.Chdir(agentDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origCwd) }()

	for _, m := range []string{"one", "two", "three", "four", "five"} {
		if err := AppendSessionTurn(agentDir, "user", m); err != nil {
			t.Fatalf("append %s: %v", m, err)
		}
	}

	seqs := func(resp *agentv1.ReadSessionResponse) []int64 {
		out := make([]int64, 0, len(resp.GetTurns()))
		for _, turn := range resp.GetTurns() {
			out = append(out, turn.GetSeq())
		}
		return out
	}

	resp, err := sdk.ReadSession(context.Background(), &agentv1.ReadSessionRequest{AgentId: agentID})
	if err != nil {
		t.Fatalf("read session: %v", err)
	}
	if got := seqs(resp); len(got) != 5 {
		t.Fatalf("AfterSeq unset must return all turns, got %v", got)
	}

	resp, err = sdk.ReadSession(context.Background(), &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: 2})
	if err != nil {
		t.Fatalf("read session with after_seq: %v", err)
	}
	if got, want := seqs(resp), []int64{3, 4, 5}; !reflect.DeepEqual(got, want) {
		t.Fatalf("AfterSeq=2 seqs = %v, want %v", got, want)
	}

	resp, err = sdk.ReadSession(context.Background(), &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: 5})
	if err != nil {
		t.Fatalf("read session at tail: %v", err)
	}
	if got := len(resp.GetTurns()); got != 0 {
		t.Fatalf("AfterSeq=5 must return no turns, got %d", got)
	}

	// The next turn after the cursor is exactly what the next sync should see.
	if err := AppendSessionTurn(agentDir, "user", "six"); err != nil {
		t.Fatalf("append six: %v", err)
	}
	resp, err = sdk.ReadSession(context.Background(), &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: 5})
	if err != nil {
		t.Fatalf("read session after append: %v", err)
	}
	if got, want := seqs(resp), []int64{6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("post-append delta = %v, want %v", got, want)
	}
}
