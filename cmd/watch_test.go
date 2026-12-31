package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

func setupTestWatchAgent(t *testing.T) (wsDir, agentID, agentDir string) {
	t.Helper()
	watchRawFlag = false
	watchSinceSeqFlag = 0
	watchLastFlag = 0
	//lint:ignore SA1012 nil context resets the command so ExecuteContext inherits its timeout context
	RootCmd.SetContext(nil)
	//lint:ignore SA1012 nil context resets the command so ExecuteContext inherits its timeout context
	agentCmd.SetContext(nil)
	//lint:ignore SA1012 nil context resets the command so ExecuteContext inherits its timeout context
	agentWatchCmd.SetContext(nil)
	t.Cleanup(func() {
		watchRawFlag = false
		watchSinceSeqFlag = 0
		watchLastFlag = 0
		//lint:ignore SA1012 nil context resets the command so ExecuteContext inherits its timeout context
		RootCmd.SetContext(nil)
		//lint:ignore SA1012 nil context resets the command so ExecuteContext inherits its timeout context
		agentCmd.SetContext(nil)
		//lint:ignore SA1012 nil context resets the command so ExecuteContext inherits its timeout context
		agentWatchCmd.SetContext(nil)
	})
	wsDir = t.TempDir()
	t.Chdir(wsDir)

	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RootMarkerFile), []byte(""), 0644); err != nil {
		t.Fatalf("write root marker: %v", err)
	}

	agentID = "watch-test-agent"
	agentDir = filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("# test agent\n"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	return wsDir, agentID, agentDir
}

// TestCLIWatchRaw verifies that `wackypub agent watch <id> --raw` outputs byte-identical
// JSONL lines matching session.jsonl.
func TestCLIWatchRaw(t *testing.T) {
	wsDir, agentID, agentDir := setupTestWatchAgent(t)

	_ = adkAgent.AppendSessionTurn(agentDir, "user", "turn one")
	_ = adkAgent.AppendSessionTurn(agentDir, "model", "turn two")

	// Read raw lines from disk
	sessBytes, err := os.ReadFile(filepath.Join(agentDir, "session.jsonl"))
	if err != nil {
		t.Fatalf("read session.jsonl: %v", err)
	}
	expectedLines := strings.Split(strings.TrimSpace(string(sessBytes)), "\n")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	RootCmd.SetArgs([]string{"--ws", wsDir, "agent", "watch", agentID, "--raw"})
	out, err := captureStdout(t, func() error {
		return RootCmd.ExecuteContext(ctx)
	})
	if err != nil && err != context.DeadlineExceeded && err != context.Canceled {
		t.Fatalf("RootCmd.Execute failed: %v", err)
	}

	for _, line := range expectedLines {
		if !strings.Contains(out, line) {
			t.Errorf("expected stdout to contain exact raw JSON line:\n%s\ngot:\n%s", line, out)
		}
	}
}

// TestCLIWatchDispatcher verifies that `wackypub agent <id> watch` routes correctly.
func TestCLIWatchDispatcher(t *testing.T) {
	wsDir, agentID, agentDir := setupTestWatchAgent(t)

	_ = adkAgent.AppendSessionTurn(agentDir, "user", "turn alpha")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	RootCmd.SetArgs([]string{"--ws", wsDir, "agent", agentID, "watch", "--raw"})
	out, err := captureStdout(t, func() error {
		return RootCmd.ExecuteContext(ctx)
	})
	if err != nil && err != context.DeadlineExceeded && err != context.Canceled {
		t.Fatalf("RootCmd.Execute failed: %v", err)
	}

	if !strings.Contains(out, "turn alpha") {
		t.Errorf("expected output to contain turn alpha, got:\n%s", out)
	}
}

// TestCLIWatchHumanReadable verifies the default human-readable renderer.
func TestCLIWatchHumanReadable(t *testing.T) {
	wsDir, agentID, agentDir := setupTestWatchAgent(t)

	_ = adkAgent.AppendSessionTurn(agentDir, "user", "hello human")
	_ = adkAgent.AppendSessionTurn(agentDir, "model", "hello back")
	notice := adkAgent.FormatCompactionNotice("earlier conversation compressed")
	_ = adkAgent.AppendSessionTurn(agentDir, "user", notice)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	RootCmd.SetArgs([]string{"--ws", wsDir, "agent", "watch", agentID})
	out, err := captureStdout(t, func() error {
		return RootCmd.ExecuteContext(ctx)
	})
	if err != nil && err != context.DeadlineExceeded && err != context.Canceled {
		t.Fatalf("RootCmd.Execute failed: %v", err)
	}

	if !strings.Contains(out, "[Turn #1 user] hello human") {
		t.Errorf("expected human turn 1 output, got:\n%s", out)
	}
	if !strings.Contains(out, "[Turn #2 model] hello back") {
		t.Errorf("expected human turn 2 output, got:\n%s", out)
	}
	if !strings.Contains(out, "[Compaction #3]") {
		t.Errorf("expected human compaction output, got:\n%s", out)
	}
}

// TestCLIWatchSinceSeq verifies the --since-seq flag filters past events.
func TestCLIWatchSinceSeq(t *testing.T) {
	wsDir, agentID, agentDir := setupTestWatchAgent(t)

	_ = adkAgent.AppendSessionTurn(agentDir, "user", "turn 1")
	_ = adkAgent.AppendSessionTurn(agentDir, "model", "turn 2")
	_ = adkAgent.AppendSessionTurn(agentDir, "user", "turn 3")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	RootCmd.SetArgs([]string{"--ws", wsDir, "agent", "watch", agentID, "--since-seq", "2", "--raw"})
	out, err := captureStdout(t, func() error {
		return RootCmd.ExecuteContext(ctx)
	})
	if err != nil && err != context.DeadlineExceeded && err != context.Canceled {
		t.Fatalf("RootCmd.Execute failed: %v", err)
	}

	if strings.Contains(out, "turn 1") || strings.Contains(out, "turn 2") {
		t.Errorf("expected turns 1 and 2 to be filtered by since-seq 2, got:\n%s", out)
	}
	if !strings.Contains(out, "turn 3") {
		t.Errorf("expected turn 3 to be present, got:\n%s", out)
	}
}
