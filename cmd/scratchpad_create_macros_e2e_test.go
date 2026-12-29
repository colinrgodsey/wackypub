package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

// cliMacro builds a scratchpad macro from pieces so no text in this file is one itself.
func cliMacro(id string) string {
	return "<SCRATCHPAD" + "_DATA id=\"" + id + "\" />"
}

func cliDoubledMacro(id string) string {
	return "<" + cliMacro(id) + ">"
}

func scratchpadIDs(t *testing.T, agentDir string) map[string]bool {
	t.Helper()
	items, _, _, err := adkAgent.ListScratchpads(agentDir)
	if err != nil {
		t.Fatalf("list scratchpads: %v", err)
	}
	ids := make(map[string]bool, len(items))
	for _, it := range items {
		ids[it.ID] = true
	}
	return ids
}

func newestScratchpadText(t *testing.T, agentDir string, before map[string]bool) string {
	t.Helper()
	items, _, _, err := adkAgent.ListScratchpads(agentDir)
	if err != nil {
		t.Fatalf("list scratchpads: %v", err)
	}
	var fresh []string
	for _, it := range items {
		if !before[it.ID] {
			fresh = append(fresh, it.ID)
		}
	}
	if len(fresh) != 1 {
		t.Fatalf("expected exactly one new scratchpad entry, got %v", fresh)
	}
	text, err := adkAgent.GetScratchpad(agentDir, fresh[0], nil, nil)
	if err != nil {
		t.Fatalf("read new entry %s: %v", fresh[0], err)
	}
	return text
}

// The CLI stores the text as given: a live macro, a dead one and the doubled form arrive
// unchanged in another agent's scratchpad, whether the text comes as an argument or on
// stdin. Only --expand-macros fills them in, and then from the target agent's entries.
func TestScratchpadCreateCLIStoresMacrosAsWritten(t *testing.T) {
	bin := getWackypubBin(t)
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	const senderID = "sender"
	const receiverID = "receiver"
	senderDir := filepath.Join(wsDir, senderID)
	receiverDir := filepath.Join(wsDir, receiverID)
	for _, d := range []string{senderDir, receiverDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// the sender is allowed to act on the receiver's scratchpad
	if err := os.WriteFile(filepath.Join(senderDir, adkAgent.AllowedAgentsFile), []byte(receiverID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	senderEntry, err := adkAgent.CreateScratchpad(senderDir, "SENDER-CONTENT", "test", false)
	if err != nil {
		t.Fatalf("seed sender entry: %v", err)
	}
	receiverEntry, err := adkAgent.CreateScratchpad(receiverDir, "RECEIVER-CONTENT", "test", false)
	if err != nil {
		t.Fatalf("seed receiver entry: %v", err)
	}

	text := "one\n" +
		"live: " + cliMacro(receiverEntry.ID) + "\n" +
		"sender: " + cliMacro(senderEntry.ID) + "\n" +
		"dead: " + cliMacro("qqqqqqqq") + "\n" +
		"doubled: " + cliDoubledMacro(receiverEntry.ID) + "\n" +
		"five"

	runCLI := func(stdin string, args ...string) (string, error) {
		cmdArgs := append([]string{"agent", "scratchpad", "create", receiverID}, args...)
		c := exec.Command(bin, cmdArgs...)
		c.Dir = senderDir
		c.Env = cleanCmdEnv()
		if stdin != "" {
			c.Stdin = strings.NewReader(stdin)
		}
		out, err := c.CombinedOutput()
		return string(out), err
	}

	// 1. as an argument, macros off by default
	before := scratchpadIDs(t, receiverDir)
	if out, err := runCLI("", text); err != nil {
		t.Fatalf("cli create with argument: %v\n%s", err, out)
	}
	if got := newestScratchpadText(t, receiverDir, before); got != text {
		t.Fatalf("argument text changed:\n got %q\nwant %q", got, text)
	}

	// 2. on stdin, macros off by default
	before = scratchpadIDs(t, receiverDir)
	if out, err := runCLI(text); err != nil {
		t.Fatalf("cli create with stdin: %v\n%s", err, out)
	}
	if got := newestScratchpadText(t, receiverDir, before); got != text {
		t.Fatalf("stdin text changed:\n got %q\nwant %q", got, text)
	}

	// 3. --expand-macros fills the target's own entries in, argument and stdin alike
	for _, viaStdin := range []bool{false, true} {
		before = scratchpadIDs(t, receiverDir)
		var out string
		var runErr error
		if viaStdin {
			out, runErr = runCLI(text, "--expand-macros")
		} else {
			out, runErr = runCLI("", text, "--expand-macros")
		}
		if runErr != nil {
			t.Fatalf("cli create --expand-macros (stdin=%v): %v\n%s", viaStdin, runErr, out)
		}
		got := newestScratchpadText(t, receiverDir, before)
		if !strings.Contains(got, "live: RECEIVER-CONTENT\n") {
			t.Fatalf("--expand-macros did not fill the receiver's entry in (stdin=%v): %q", viaStdin, got)
		}
		if !strings.Contains(got, "sender: "+cliMacro(senderEntry.ID)+"\n") {
			t.Fatalf("--expand-macros should leave an entry the target does not have alone (stdin=%v): %q", viaStdin, got)
		}
		if !strings.Contains(got, "dead: "+cliMacro("qqqqqqqq")+"\n") {
			t.Fatalf("--expand-macros should leave a dead macro alone (stdin=%v): %q", viaStdin, got)
		}
		if !strings.Contains(got, "doubled: "+cliMacro(receiverEntry.ID)+"\n") {
			t.Fatalf("--expand-macros should turn the doubled form into a single literal (stdin=%v): %q", viaStdin, got)
		}
	}
}
