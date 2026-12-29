package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

func TestExecuteTool(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "echo_tool.sh")
	script := "#!/bin/sh\necho \"Arg1: $1, Env: $TEST_VAR\"\n"
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}

	args := ExecToolArgs{
		Args: []string{"hello"},
		Env:  map[string]string{"TEST_VAR": "world"},
	}
	output, _, err := executeTool(context.Background(), agentDir, "echo_tool.sh", toolPath, args, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(output, "Arg1: hello, Env: world") {
		t.Fatalf("unexpected tool output: %q", output)
	}
}

// TestExecuteTool_NoStdinEchoWithoutExplicitStdin confirms D53: a tool called
// with Args but no explicit Stdin gets no stdin at all (reads EOF
// immediately), not a WACKYPUB_TOOL_ARGS-shaped JSON echo of its own
// invocation - that fallback used to feed every Args/Env-bearing call some
// stdin whether the caller wanted it or not, discovered live via wackyproc
// (a tool that itself forwards its own stdin to a spawned child) treating
// that echoed JSON as real input to relay.
func TestExecuteTool_NoStdinEchoWithoutExplicitStdin(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "read_stdin.sh")
	script := "#!/bin/sh\ndata=$(cat)\necho \"stdin was: [$data]\"\necho \"env was: [$WACKYPUB_TOOL_ARGS]\"\n"
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}

	args := ExecToolArgs{Args: []string{"some", "args"}}
	output, _, err := executeTool(context.Background(), agentDir, "read_stdin.sh", toolPath, args, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(output, "stdin was: []") {
		t.Errorf("expected empty stdin (immediate EOF), got: %q", output)
	}
	if !strings.Contains(output, "env was: []") {
		t.Errorf("expected WACKYPUB_TOOL_ARGS to be unset, got: %q", output)
	}
}

func TestExecuteTool_SymlinkResolution(t *testing.T) {
	tmpDir := t.TempDir()
	targetDir := filepath.Join(tmpDir, "real_target")
	agentDir := filepath.Join(tmpDir, "agent")

	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatalf("failed to create target dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(agentDir, "tools"), 0755); err != nil {
		t.Fatalf("failed to create agent tools dir: %v", err)
	}

	// Script uses dirname $0 to echo where it thinks it is located
	realScriptPath := filepath.Join(targetDir, "script.sh")
	scriptContent := "#!/bin/sh\nDIR=$(dirname \"$0\")\necho \"DIR=$DIR\"\n"
	if err := os.WriteFile(realScriptPath, []byte(scriptContent), 0755); err != nil {
		t.Fatalf("failed to write script: %v", err)
	}

	// Create symlink inside agent tools directory pointing to real script
	symlinkPath := filepath.Join(agentDir, "tools", "script_link.sh")
	if err := os.Symlink(realScriptPath, symlinkPath); err != nil {
		t.Fatalf("failed to create symlink: %v", err)
	}

	out, _, err := executeTool(context.Background(), agentDir, "script_link.sh", symlinkPath, ExecToolArgs{}, nil)
	if err != nil {
		t.Fatalf("executeTool failed: %v", err)
	}

	realDir, _ := filepath.EvalSymlinks(targetDir)
	if !strings.Contains(out, "DIR="+realDir) {
		t.Fatalf("expected DIR=%s in output (evaluating symlink), got: %s", realDir, out)
	}
}

func TestExecuteTool_Failure(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "fail_tool.sh")
	script := "#!/bin/sh\necho \"stdout output before failure\"\necho \"something broke\" >&2\nexit 1\n"
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write fail tool script: %v", err)
	}

	out, _, err := executeTool(context.Background(), agentDir, "fail_tool.sh", toolPath, ExecToolArgs{}, nil)

	if err == nil {
		t.Fatalf("expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "tool fail_tool.sh failed: exit status 1") {
		t.Fatalf("unexpected headline error message: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "stdout output before failure") {
		t.Fatalf("expected stdout output to be preserved in error: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "something broke") {
		t.Fatalf("expected stderr output to be preserved in error: %q", err.Error())
	}
	if !strings.Contains(out, "stdout output before failure") {
		t.Fatalf("expected stdout output to survive in failure result payload: %q", out)
	}
}

func TestBuildFolderAgentTools(t *testing.T) {
	agentDir := t.TempDir()
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("failed to create tools dir: %v", err)
	}
	shPath := filepath.Join(toolsDir, "custom.sh")
	if err := os.WriteFile(shPath, []byte("#!/bin/sh\necho custom_out"), 0755); err != nil {
		t.Fatalf("failed to write custom.sh: %v", err)
	}

	toolMap, decls, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools failed: %v", err)
	}

	// Should contain create_scratchpad, get_scratchpad, list_scratchpads, search_scratchpad, delete_scratchpad, diff_scratchpad, run_command, list_commands, load_skill, load_skill_extra, list_skill_extra, run_skill_script (12 tools)
	if len(toolMap) != 12 {
		t.Errorf("expected 12 tools, got %d", len(toolMap))
	}
	if len(decls) != 12 {
		t.Errorf("expected 12 decls, got %d", len(decls))
	}
	if _, ok := toolMap["create_scratchpad"]; !ok {
		t.Errorf("missing create_scratchpad in toolMap")
	}
	if _, ok := toolMap["get_scratchpad"]; !ok {
		t.Errorf("missing get_scratchpad in toolMap")
	}
	runCmd, ok := toolMap["run_command"]
	if !ok {
		t.Fatalf("missing run_command in toolMap")
	}

	decler, ok := runCmd.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	if !ok {
		t.Fatalf("run_command does not implement Declaration()")
	}

	decl := decler.Declaration()
	if strings.Contains(decl.Description, "Available commands:") {
		t.Errorf("run_command description must not enumerate commands, got: %s", decl.Description)
	}
	if !strings.Contains(decl.Description, "list_commands") {
		t.Errorf("expected description to point at list_commands, got: %s", decl.Description)
	}
	if !strings.Contains(decl.Description, "Usage Guidance:") {
		t.Errorf("expected description to contain Usage Guidance, got: %s", decl.Description)
	}

	listCmd, ok := toolMap["list_commands"]
	if !ok {
		t.Fatalf("missing list_commands in toolMap")
	}
	listDecl := listCmd.(interface {
		Declaration() *genai.FunctionDeclaration
	}).Declaration()
	if listDecl.Description == "" {
		t.Error("list_commands must carry a description")
	}
}

func TestDiscoverAgentTools_SymlinkToolpack(t *testing.T) {
	tmpDir := t.TempDir()

	// External toolpack directory with 3 executable files
	toolpackDir := filepath.Join(tmpDir, "external_toolpack")
	if err := os.MkdirAll(toolpackDir, 0755); err != nil {
		t.Fatalf("failed to create external toolpack: %v", err)
	}
	for _, name := range []string{"cat", "ls", "man"} {
		path := filepath.Join(toolpackDir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+name), 0755); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}

	// Agent directory with tools/ folder containing a symlink to external_toolpack
	agentDir := filepath.Join(tmpDir, "agent_bob")
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("failed to create agent tools dir: %v", err)
	}

	symlinkPath := filepath.Join(toolsDir, "read-only-fs")
	if err := os.Symlink(toolpackDir, symlinkPath); err != nil {
		t.Fatalf("failed to create toolpack symlink: %v", err)
	}

	toolMap, discovered, shadowed, err := DiscoverAgentToolsMap(agentDir)
	if err != nil {
		t.Fatalf("DiscoverAgentToolsMap failed: %v", err)
	}

	if len(shadowed) > 0 {
		t.Errorf("expected 0 shadowed warnings, got %v", shadowed)
	}

	// Must discover cat, ls, man (3 tools), NOT "read-only-fs"
	expected := []string{"cat", "ls", "man"}
	if len(discovered) != len(expected) {
		t.Fatalf("expected discovered tools %v, got %v", expected, discovered)
	}
	for i, name := range expected {
		if discovered[i] != name {
			t.Errorf("discovered[%d] = %q, expected %q", i, discovered[i], name)
		}
		if _, exists := toolMap[name]; !exists {
			t.Errorf("toolMap missing entry for %q", name)
		}
	}

	// Verify "read-only-fs" directory symlink itself is NOT registered as a tool
	if _, exists := toolMap["read-only-fs"]; exists {
		t.Errorf("directory symlink 'read-only-fs' was wrongly registered as an executable tool")
	}
}

func TestExecuteTool_RelativePath(t *testing.T) {
	// Setup subdirectories inside current CWD to test relative paths
	relAgentDir := filepath.Join("test_scratch", "agent_rel")
	if err := os.MkdirAll(relAgentDir, 0755); err != nil {
		t.Fatalf("failed to create rel agent dir: %v", err)
	}
	defer os.RemoveAll("test_scratch")

	toolPath := filepath.Join(relAgentDir, "tool.sh")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\necho relative_ok"), 0755); err != nil {
		t.Fatalf("failed to write tool.sh: %v", err)
	}

	out, _, err := executeTool(context.Background(), relAgentDir, "tool.sh", toolPath, ExecToolArgs{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "relative_ok") {
		t.Fatalf("expected 'relative_ok', got: %q", out)
	}
}

type runCmdTestModel struct {
	command string
	args    []string
}

func (m *runCmdTestModel) Name() string { return "run-cmd-test-model" }

func (m *runCmdTestModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		res := &model.LLMResponse{
			Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							Name: "run_command",
							Args: map[string]any{
								"command": m.command,
								"args":    m.args,
							},
						},
					},
				},
			},
		}
		yield(res, nil)
	}
}

func TestRunCommandToolValidationAndExecution(t *testing.T) {
	wsDir := t.TempDir()
	agentDir := filepath.Join(wsDir, "bob")
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("failed to create tools dir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("Prompt Bob"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(`{"model":"dummy-model","endpoint":"http://localhost:1234/v1"}`), 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}

	// Create 2 discovered tools: echo.sh and greet.sh
	if err := os.WriteFile(filepath.Join(toolsDir, "echo.sh"), []byte("#!/bin/sh\necho \"echo: $1\""), 0755); err != nil {
		t.Fatalf("failed to write echo.sh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "greet.sh"), []byte("#!/bin/sh\necho \"greet: $1\""), 0755); err != nil {
		t.Fatalf("failed to write greet.sh: %v", err)
	}

	toolMap, decls, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools failed: %v", err)
	}

	// 12 tools in toolMap: create_scratchpad, get_scratchpad, list_scratchpads, search_scratchpad, delete_scratchpad, diff_scratchpad, run_command, list_commands, load_skill, load_skill_extra, list_skill_extra, run_skill_script
	if len(toolMap) != 12 {
		t.Fatalf("expected 12 tools in toolMap, got %d", len(toolMap))
	}
	if len(decls) != 12 {
		t.Fatalf("expected 12 decls, got %d", len(decls))
	}

	runCmdTool, ok := toolMap["run_command"]
	if !ok {
		t.Fatalf("missing run_command tool in toolMap")
	}

	// The description must point at list_commands instead of enumerating the set.
	decler := runCmdTool.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	desc := decler.Declaration().Description
	if strings.Contains(desc, "Available commands:") {
		t.Errorf("run_command description must not enumerate commands, got: %s", desc)
	}
	if !strings.Contains(desc, "list_commands") {
		t.Errorf("expected description to point at list_commands, got: %s", desc)
	}
	if _, ok := toolMap["list_commands"]; !ok {
		t.Fatalf("missing list_commands in toolMap")
	}

	// Test executing valid command 'echo.sh' via FolderAgent and ADK runner
	fa, err := LoadFolderAgent(wsDir, "bob", 1)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	fa.Model = &runCmdTestModel{command: "echo.sh", args: []string{"world"}}

	toolsList := []tool.Tool{toolMap["create_scratchpad"], toolMap["get_scratchpad"], toolMap["list_scratchpads"], runCmdTool, toolMap["list_commands"]}
	fa.ADKAgent, err = BuildADKAgent("bob", fa.SystemPrompt, 1, fa.Model, toolsList...)
	if err != nil {
		t.Fatalf("BuildADKAgent failed: %v", err)
	}

	// Add user turn to session.jsonl
	uMsg := genai.NewContentFromText("run echo", "user")
	if _, err := AppendSessionContent(agentDir, uMsg); err != nil {
		t.Fatalf("AppendSessionContent failed: %v", err)
	}

	// Run turn (expect max tool turns limit error because test model constantly returns FunctionCall)
	_, _ = fa.GenerateTurn(context.Background())

	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatalf("ReadSessionTurns failed: %v", err)
	}

	// session.jsonl should contain FunctionResponse with output "echo: world"
	foundOutput := false
	for _, turn := range turns {
		if turn.Role == "user" {
			for _, part := range turn.Parts {
				if part.FunctionResponse != nil {
					respJSON, _ := json.Marshal(part.FunctionResponse.Response)
					if strings.Contains(string(respJSON), "echo: world") {
						foundOutput = true
					}
				}
			}
		}
	}
	if !foundOutput {
		t.Errorf("expected to find FunctionResponse containing 'echo: world' in session.jsonl")
	}
}

func TestSearchScratchpad(t *testing.T) {
	agentDir := t.TempDir()

	text := "Line 1: Alpha\nLine 2: Beta\nLine 3: ALPHA\nLine 4: Gamma\nLine 5: alpha delta\n"
	entry, err := CreateScratchpad(agentDir, text, "test", true)
	if err != nil {
		t.Fatalf("CreateScratchpad failed: %v", err)
	}

	// 1. Literal case-sensitive search for "Alpha"
	resCase, err := SearchScratchpad(agentDir, entry.ID, "Alpha", nil, false, 50)
	if err != nil {
		t.Fatalf("SearchScratchpad case-sensitive failed: %v", err)
	}
	if resCase.TotalMatches != 1 {
		t.Errorf("expected 1 match for 'Alpha', got %d", resCase.TotalMatches)
	}
	if len(resCase.Matches) > 0 {
		if resCase.Matches[0].Line != 1 || resCase.Matches[0].SkipLines != 0 {
			t.Errorf("expected match line 1, skip_lines 0, got line %d, skip_lines %d", resCase.Matches[0].Line, resCase.Matches[0].SkipLines)
		}
	}

	// 2. Case-insensitive search for "alpha"
	caseSensFalse := false
	resNoCase, err := SearchScratchpad(agentDir, entry.ID, "alpha", &caseSensFalse, false, 50)
	if err != nil {
		t.Fatalf("SearchScratchpad case-insensitive failed: %v", err)
	}
	if resNoCase.TotalMatches != 3 {
		t.Errorf("expected 3 matches for case-insensitive 'alpha', got %d", resNoCase.TotalMatches)
	}

	// 3. Regex search for "Alpha|Beta"
	resRegex, err := SearchScratchpad(agentDir, entry.ID, "Alpha|Beta", nil, true, 50)
	if err != nil {
		t.Fatalf("SearchScratchpad regex failed: %v", err)
	}
	if resRegex.TotalMatches != 2 {
		t.Errorf("expected 2 matches for regex 'Alpha|Beta', got %d", resRegex.TotalMatches)
	}

	// 4. Max results capping
	resCap, err := SearchScratchpad(agentDir, entry.ID, "alpha", &caseSensFalse, false, 2)
	if err != nil {
		t.Fatalf("SearchScratchpad capped failed: %v", err)
	}
	if resCap.TotalMatches != 3 {
		t.Errorf("expected total_matches 3, got %d", resCap.TotalMatches)
	}
	if len(resCap.Matches) != 2 {
		t.Errorf("expected len(Matches) 2 due to cap, got %d", len(resCap.Matches))
	}
}

// TestDiffScratchpadToolResultMapping pins what the tool promises: identical is true exactly when
// there is no patch. Flipping the comparison is invisible to every other test, which is why this
// is asserted directly instead of trusting the handler to get it right.
func TestDiffScratchpadToolResultMapping(t *testing.T) {
	empty := diffScratchpadToolResult("")
	if !empty.Identical || empty.Diff != "" {
		t.Errorf("expected an empty patch to report identical, got %+v", empty)
	}

	patch := diffScratchpadToolResult("@@ -1 +1 @@\n-old\n+new\n")
	if patch.Identical || patch.Diff == "" {
		t.Errorf("expected a patch to report not-identical and carry the patch, got %+v", patch)
	}
}
func TestExecuteTool_Timeout(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "sleep_tool.sh")
	script := "#!/bin/sh\necho \"partial output before sleep\"\nsleep 5\necho done\n"
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}

	out, _, err := executeTool(context.Background(), agentDir, "sleep_tool.sh", toolPath, ExecToolArgs{}, nil, 1)
	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "tool sleep_tool.sh timed out after 1 seconds") {
		t.Fatalf("unexpected error message: %v", err)
	}
	if !strings.Contains(err.Error(), "partial output before sleep") {
		t.Fatalf("expected stdout output to be preserved in timeout error: %q", err.Error())
	}
	if !strings.Contains(out, "partial output before sleep") {
		t.Fatalf("expected stdout output to survive in timeout result payload: %q", out)
	}
}

// lockHeldElsewhere reports whether an exclusive flock on path is unavailable, which means
// some other process still holds it. An exclusive flock is released by the kernel when the
// holding process dies, whatever the reason, so this is a fact about that process rather
// than a guess from its PID still being allocated.
func lockHeldElsewhere(path string) bool {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// awaitLockReleased blocks until the flock on path is free. The loop ends only when the kernel
// hands the lock over, so there is no window in which it reports success while the holder
// still runs; the deadline exists to turn a missing kill into a clear failure instead of a hang.
func awaitLockReleased(t *testing.T, path, label string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for lockHeldElsewhere(path) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: its lock was still held 5s after the timeout kill, so the process survived it", label)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestExecuteTool_ProcessGroupKill proves the timeout kill takes the whole process group at
// agent_folder.go:262, not just the tool's own shell: the tool backgrounds a holder, the
// holder forks a descendant, and both must die together.
//
// Liveness is read through flock rather than through kill(pid, 0). The old check slept 50ms
// and then asked whether the PID was still allocated, and an allocated PID is not the same
// thing as a running process: a killed child stays in the table as a zombie until someone
// reaps it, so kill(pid, 0) succeeds on a process the kill already got. Measured on the live host
// at 0176959: 17 of 20 runs failed with the box otherwise quiet, because the check overtook the
// reaper, and 0 of 20 failed behind a CPU hog, where the check arrived late and the reaper had
// already won - which is why the flake looks load-sensitive and is really a scheduling race in
// either direction. Here the holder takes an exclusive lock for
// the duration of its life, and the kernel drops it on death regardless of whether anyone
// has reaped the corpse, so waiting for the lock is waiting for the real event.
func TestExecuteTool_ProcessGroupKill(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("NOT COVERED IN THIS RUN: python3 is unavailable, so no process can hold a lock across its own death to prove the group kill")
	}
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "bg_spawn.sh")
	holderScript := filepath.Join(agentDir, "holder.py")
	pidFile := filepath.Join(agentDir, "bg.pid")
	holderLock := filepath.Join(agentDir, "holder.lock")
	descendantLock := filepath.Join(agentDir, "descendant.lock")

	// The holder locks, forks a descendant that locks separately, records both PIDs for
	// cleanup, then stays alive until the tool's timeout kills the group. fork keeps the
	// child in the same process group, which is the property under test.
	holder := []string{
		"import fcntl, os, sys, time",
		"holder_lock, descendant_lock, pidfile = sys.argv[1:4]",
		"child = os.fork()",
		"if child == 0:",
		"    with open(descendant_lock, \"w\") as handle:",
		"        fcntl.flock(handle, fcntl.LOCK_EX)",
		"        time.sleep(600)",
		"    os._exit(0)",
		"with open(holder_lock, \"w\") as handle:",
		"    fcntl.flock(handle, fcntl.LOCK_EX)",
		"    with open(pidfile, \"w\") as out:",
		"        out.write(\"%d %d\\n\" % (os.getpid(), child))",
		"    time.sleep(600)",
	}
	if err := os.WriteFile(holderScript, []byte(strings.Join(holder, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("failed to write holder script: %v", err)
	}
	script := "#!/bin/sh\npython3 " + holderScript + " " + holderLock + " " + descendantLock + " " + pidFile + " >/dev/null 2>&1 &\nsleep 30\n"
	if err := os.WriteFile(toolPath, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}
	defer func() {
		// Best-effort cleanup: by the end of a passing run both are already dead.
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		for _, field := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(field); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}()

	// Readiness first, and deliberately before the kill is allowed to happen: a holder that never
	// started would leave both locks free and make the assertions below pass for the wrong
	// reason, so the run must observe the locks actually held while the tool is still running.
	type toolRun struct {
		output string
		err    error
	}
	done := make(chan toolRun, 1)
	go func() {
		out, _, err := executeTool(context.Background(), agentDir, "bg_spawn.sh", toolPath, ExecToolArgs{}, nil, 2)
		done <- toolRun{output: out, err: err}
	}()
	ready := time.Now().Add(10 * time.Second)
	for !lockHeldElsewhere(holderLock) || !lockHeldElsewhere(descendantLock) {
		select {
		case run := <-done:
			t.Fatalf("the tool returned before its background tree took the locks, so nothing was ever running to kill. err=%v tool output=%q", run.err, run.output)
		default:
		}
		if time.Now().After(ready) {
			t.Fatal("the background holder and its descendant never both held their locks")
		}
		time.Sleep(5 * time.Millisecond)
	}

	run := <-done
	err := run.err
	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "tool bg_spawn.sh timed out after 2 seconds") {
		t.Fatalf("unexpected error message: %v", err)
	}

	// The tool's own shell is gone as soon as executeTool returns with a timeout, so anything still
	// holding a lock here is a member of the group the kill was supposed to reach. holder is the
	// direct background child; descendant is the grandchild that only a group kill can touch.
	awaitLockReleased(t, holderLock, "the background holder")
	awaitLockReleased(t, descendantLock, "the holder's forked descendant")
}
func TestExecuteTool_TimeoutDisabled(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "quick.sh")
	script := "#!/bin/sh\necho quick_done\n"
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write tool script: %v", err)
	}

	// timeout = -1 disables timeout wrapping
	out, _, err := executeTool(context.Background(), agentDir, "quick.sh", toolPath, ExecToolArgs{}, nil, -1)
	if err != nil {
		t.Fatalf("unexpected error with timeout disabled (-1): %v", err)
	}
	if !strings.Contains(out, "quick_done") {
		t.Fatalf("expected 'quick_done' in output, got: %q", out)
	}
}

func TestCommandTimeout_Precedence(t *testing.T) {
	wsDir := t.TempDir()
	agentDir := filepath.Join(wsDir, "bob")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed to create agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("Prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(`{"model":"dummy-model","endpoint":"http://localhost:1234/v1"}`), 0644); err != nil {
		t.Fatalf("failed to write runtime.json: %v", err)
	}

	// 1. Default (no arg, no env var) -> 900
	_ = os.Unsetenv(EnvCommandTimeoutSeconds)
	fa1, err := LoadFolderAgent(wsDir, "bob", 1)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	if fa1.CommandTimeoutSeconds != DefaultCommandTimeoutSeconds {
		t.Errorf("expected default timeout %d, got %d", DefaultCommandTimeoutSeconds, fa1.CommandTimeoutSeconds)
	}

	// 2. Env var precedence when arg is not supplied (or 0)
	t.Setenv(EnvCommandTimeoutSeconds, "42")
	fa2, err := LoadFolderAgent(wsDir, "bob", 1)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	if fa2.CommandTimeoutSeconds != 42 {
		t.Errorf("expected env timeout 42, got %d", fa2.CommandTimeoutSeconds)
	}

	// 3. Explicit argument precedence over env var
	fa3, err := LoadFolderAgent(wsDir, "bob", 1, 100)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	if fa3.CommandTimeoutSeconds != 100 {
		t.Errorf("expected explicit timeout 100, got %d", fa3.CommandTimeoutSeconds)
	}

	// 4. Disabling timeout (-1) as explicit arg over env var
	fa4, err := LoadFolderAgent(wsDir, "bob", 1, -1)
	if err != nil {
		t.Fatalf("LoadFolderAgent failed: %v", err)
	}
	if fa4.CommandTimeoutSeconds != -1 {
		t.Errorf("expected disabled timeout -1, got %d", fa4.CommandTimeoutSeconds)
	}
}

func TestRunCommandArgsSchemaD56(t *testing.T) {
	agentDir := t.TempDir()
	toolMap, _, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools failed: %v", err)
	}

	runCmd, ok := toolMap["run_command"]
	if !ok {
		t.Fatalf("missing run_command in toolMap")
	}

	decler, ok := runCmd.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	if !ok {
		t.Fatalf("run_command does not implement Declaration()")
	}

	decl := decler.Declaration()
	declBytes, err := json.Marshal(decl)
	if err != nil {
		t.Fatalf("failed to marshal decl: %v", err)
	}

	var declMap map[string]any
	if err := json.Unmarshal(declBytes, &declMap); err != nil {
		t.Fatalf("failed to unmarshal decl JSON: %v", err)
	}

	// Schema can be in parameters or parametersJsonSchema
	var paramsMap map[string]any
	if p, ok := declMap["parameters"].(map[string]any); ok {
		paramsMap = p
	} else if p, ok := declMap["parametersJsonSchema"].(map[string]any); ok {
		paramsMap = p
	} else {
		t.Fatalf("neither parameters nor parametersJsonSchema found in decl: %s", string(declBytes))
	}

	props, ok := paramsMap["properties"].(map[string]any)
	if !ok {
		t.Fatalf("missing 'properties' in schema: %v", paramsMap)
	}

	argsProp, ok := props["args"].(map[string]any)
	if !ok {
		t.Fatalf("missing 'args' property in schema: %v", props)
	}

	// D56: args must be plain "array", not a union like ["null", "array"]
	argsType := argsProp["type"]
	if argsType != "array" {
		t.Errorf("expected 'args' type to be 'array', got %v (%T)", argsType, argsType)
	}

	// Required properties must include "command" and "args"
	reqList, _ := paramsMap["required"].([]any)
	reqSet := make(map[string]bool)
	for _, r := range reqList {
		if s, ok := r.(string); ok {
			reqSet[s] = true
		}
	}
	if !reqSet["command"] {
		t.Errorf("expected 'command' in required, got %v", reqList)
	}
	if !reqSet["args"] {
		t.Errorf("expected 'args' in required, got %v", reqList)
	}
}

func TestDeterministicToolOrderingD57(t *testing.T) {
	wsDir := t.TempDir()
	agentDir := filepath.Join(wsDir, "bob")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("failed to create agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("Prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}

	expectedOrder := []string{
		"create_scratchpad",
		"delete_scratchpad",
		"diff_scratchpad",
		"get_scratchpad",
		"list_commands",
		"list_scratchpads",
		"list_skill_extra",
		"load_skill",
		"load_skill_extra",
		"run_command",
		"run_skill_script",
		"search_scratchpad",
	}

	for iter := 0; iter < 10; iter++ {
		var receivedToolNames []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, _ := io.ReadAll(r.Body)
			var bodyMap map[string]any
			_ = json.Unmarshal(bodyBytes, &bodyMap)
			if rawTools, ok := bodyMap["tools"].([]any); ok {
				for _, tAny := range rawTools {
					if tMap, ok := tAny.(map[string]any); ok {
						if fnMap, ok := tMap["function"].(map[string]any); ok {
							if name, ok := fnMap["name"].(string); ok {
								receivedToolNames = append(receivedToolNames, name)
							}
						}
					}
				}
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-test",
				"object":  "chat.completion",
				"created": time.Now().Unix(),
				"model":   "dummy-model",
				"choices": []any{
					map[string]any{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": "ok",
						},
						"finish_reason": "stop",
					},
				},
			})
		}))

		cfgJSON := fmt.Sprintf(`{"model":"dummy-model","endpoint":%q}`, srv.URL)
		if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(cfgJSON), 0644); err != nil {
			srv.Close()
			t.Fatalf("failed to write runtime.json: %v", err)
		}

		sessionJSONL := filepath.Join(agentDir, "session.jsonl")
		userTurn := `{"role":"user","parts":[{"text":"hello"}]}` + "\n"
		if err := os.WriteFile(sessionJSONL, []byte(userTurn), 0644); err != nil {
			srv.Close()
			t.Fatalf("failed to write session.jsonl: %v", err)
		}

		fa, err := LoadFolderAgent(wsDir, "bob", 1)
		if err != nil {
			srv.Close()
			t.Fatalf("LoadFolderAgent iter %d failed: %v", iter, err)
		}

		_, err = fa.GenerateTurn(context.Background())
		srv.Close()
		if err != nil {
			t.Fatalf("iter %d: GenerateTurn failed: %v", iter, err)
		}

		if len(receivedToolNames) != len(expectedOrder) {
			t.Fatalf("iter %d: expected %d tools on wire, got %d: %v", iter, len(expectedOrder), len(receivedToolNames), receivedToolNames)
		}

		for i := range expectedOrder {
			if receivedToolNames[i] != expectedOrder[i] {
				t.Fatalf("iter %d: tool order mismatch at index %d: got %q, expected %q (full received: %v)", iter, i, receivedToolNames[i], expectedOrder[i], receivedToolNames)
			}
		}
	}
}

func TestExecuteTool_CapturePath_NonExistentMacroDoesNotFail(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "large_macro.sh")

	// Output > ScratchpadOutputThreshold (4000 bytes) containing a macro referencing a non-existent ID
	largePayload := strings.Repeat("hello world line\n", 300) + `<SCRATCHPAD_DATA id="dead" />` + "\n"
	script := fmt.Sprintf("#!/bin/sh\ncat << 'EOF'\n%sEOF\n", largePayload)
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write script: %v", err)
	}

	out, _, err := executeTool(context.Background(), agentDir, "large_macro.sh", toolPath, ExecToolArgs{}, nil)
	if err != nil {
		t.Fatalf("expected executeTool to succeed without expanding macro, got error: %v", err)
	}

	// Output should reference scratchpad entry
	if !strings.Contains(out, "<STDOUT><SCRATCHPAD_DATA id=") {
		t.Fatalf("expected output over threshold to be stored in scratchpad, got: %s", out)
	}

	// Read stored scratchpad entry and verify macro was preserved verbatim
	items, _, _, err := ListScratchpads(agentDir)
	if err != nil || len(items) == 0 {
		t.Fatalf("failed to list scratchpads: %v", err)
	}
	content, err := readScratchpadRaw(agentDir, items[0].ID, nil, nil)
	if err != nil {
		t.Fatalf("failed to read raw scratchpad: %v", err)
	}
	if !strings.Contains(content, `<SCRATCHPAD_DATA id="dead" />`) {
		t.Fatalf("expected literal macro in stored scratchpad, got: %s", content)
	}
}

func TestExecuteTool_CapturePath_LiveMacroDoesNotSplice(t *testing.T) {
	agentDir := t.TempDir()

	// Create a live scratchpad entry
	secretText := "TOP_SECRET_VERBATIM_CHECK"
	liveEntry, err := CreateScratchpad(agentDir, secretText, "test", true)
	if err != nil {
		t.Fatalf("CreateScratchpad failed: %v", err)
	}

	toolPath := filepath.Join(agentDir, "live_macro.sh")
	macroTag := fmt.Sprintf(`<SCRATCHPAD_DATA id=%q />`, liveEntry.ID)
	largePayload := strings.Repeat("padding text line\n", 300) + macroTag + "\n"
	script := fmt.Sprintf("#!/bin/sh\ncat << 'EOF'\n%sEOF\n", largePayload)
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write script: %v", err)
	}

	out, _, err := executeTool(context.Background(), agentDir, "live_macro.sh", toolPath, ExecToolArgs{}, nil)
	if err != nil {
		t.Fatalf("expected executeTool to succeed, got error: %v", err)
	}

	if !strings.Contains(out, "<STDOUT><SCRATCHPAD_DATA id=") {
		t.Fatalf("expected output over threshold to be stored in scratchpad, got: %s", out)
	}

	// Find the new scratchpad entry created for tool's output
	items, _, _, err := ListScratchpads(agentDir)
	if err != nil {
		t.Fatalf("failed to list scratchpads: %v", err)
	}
	var toolEntryID string
	for _, it := range items {
		if it.ID != liveEntry.ID {
			toolEntryID = it.ID
			break
		}
	}
	if toolEntryID == "" {
		t.Fatalf("failed to find captured tool scratchpad entry")
	}

	content, err := readScratchpadRaw(agentDir, toolEntryID, nil, nil)
	if err != nil {
		t.Fatalf("failed to read raw scratchpad: %v", err)
	}

	// Must contain the literal tag without splicing the live entry's secret text
	if !strings.Contains(content, macroTag) {
		t.Fatalf("expected literal macro tag %q in stored scratchpad, got: %s", macroTag, content)
	}
	if strings.Contains(content, secretText) {
		t.Fatalf("live scratchpad content was incorrectly spliced into captured output: %s", content)
	}
}

func TestExecuteTool_FailureOverThreshold_PreservedInScratchpad(t *testing.T) {
	agentDir := t.TempDir()
	toolPath := filepath.Join(agentDir, "fail_large.sh")

	largePayload := strings.Repeat("failure output line before exit\n", 300)
	script := fmt.Sprintf("#!/bin/sh\ncat << 'EOF'\n%sEOF\necho \"error on stderr\" >&2\nexit 1\n", largePayload)
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write script: %v", err)
	}

	out, _, err := executeTool(context.Background(), agentDir, "fail_large.sh", toolPath, ExecToolArgs{}, nil)
	if err == nil {
		t.Fatalf("expected error from failing tool, got nil")
	}

	// Headline reason must be exit status
	if !strings.Contains(err.Error(), "tool fail_large.sh failed: exit status 1") {
		t.Fatalf("unexpected headline error: %q", err.Error())
	}
	// Output blocks in error must reference scratchpad entry for large stdout
	if !strings.Contains(err.Error(), "<STDOUT><SCRATCHPAD_DATA id=") {
		t.Fatalf("expected error to contain scratchpad reference for stdout: %q", err.Error())
	}
	// Error must contain preserved stderr
	if !strings.Contains(err.Error(), "<STDERR>") || !strings.Contains(err.Error(), "error on stderr") {
		t.Fatalf("expected error to contain stderr block: %q", err.Error())
	}
	// Result payload must also preserve the output blocks
	if !strings.Contains(out, "<STDOUT><SCRATCHPAD_DATA id=") {
		t.Fatalf("expected out payload to contain scratchpad reference for stdout: %q", out)
	}

	// Verify scratchpad entry actually exists on disk
	items, _, _, listErr := ListScratchpads(agentDir)
	if listErr != nil || len(items) == 0 {
		t.Fatalf("expected scratchpad entry to be created for failed tool: %v", listErr)
	}
	raw, readErr := readScratchpadRaw(agentDir, items[0].ID, nil, nil)
	if readErr != nil {
		t.Fatalf("failed to read created scratchpad: %v", readErr)
	}
	if !strings.Contains(raw, "failure output line before exit") {
		t.Fatalf("scratchpad content missing tool output: %q", raw)
	}
}

// TestDiffScratchpadTool covers both halves of the model surface: that the tool is offered with
// the parameter schema and description the model needs to choose it, and that the handler behind
// it distinguishes "changed" from "unchanged" the way the result promises.
func TestDiffScratchpadTool(t *testing.T) {
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("Prompt"), 0644); err != nil {
		t.Fatalf("failed to write AGENTS.md: %v", err)
	}

	toolMap, _, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		t.Fatalf("BuildFolderAgentTools failed: %v", err)
	}

	diffTool, ok := toolMap["diff_scratchpad"]
	if !ok {
		t.Fatalf("missing diff_scratchpad in toolMap")
	}

	decler, ok := diffTool.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	if !ok {
		t.Fatalf("diff_scratchpad does not implement Declaration()")
	}

	declBytes, err := json.Marshal(decler.Declaration())
	if err != nil {
		t.Fatalf("failed to marshal decl: %v", err)
	}

	var declMap map[string]any
	if err := json.Unmarshal(declBytes, &declMap); err != nil {
		t.Fatalf("failed to unmarshal decl JSON: %v", err)
	}

	var paramsMap map[string]any
	if p, ok := declMap["parameters"].(map[string]any); ok {
		paramsMap = p
	} else if p, ok := declMap["parametersJsonSchema"].(map[string]any); ok {
		paramsMap = p
	} else {
		t.Fatalf("neither parameters nor parametersJsonSchema found in decl: %s", string(declBytes))
	}

	props, ok := paramsMap["properties"].(map[string]any)
	if !ok {
		t.Fatalf("missing 'properties' in schema: %v", paramsMap)
	}
	for _, name := range []string{"before_id", "after_id"} {
		if _, ok := props[name]; !ok {
			t.Errorf("expected %q in the tool's parameter schema, got %v", name, props)
		}
	}

	reqList, _ := paramsMap["required"].([]any)
	reqSet := make(map[string]bool)
	for _, r := range reqList {
		if s, ok := r.(string); ok {
			reqSet[s] = true
		}
	}
	for _, name := range []string{"before_id", "after_id"} {
		if !reqSet[name] {
			t.Errorf("expected %q to be required, required=%v", name, reqList)
		}
	}

	// The description is the only thing the model reads before deciding to call this, so it has
	// to name the operation and not merely the tool.
	if desc := diffTool.Description(); !strings.Contains(desc, "unified diff") {
		t.Errorf("expected the tool description to say what it renders, got %q", desc)
	}

	differing, err := CreateScratchpad(agentDir, "keep\nreplace me\nkeep too", "test", true)
	if err != nil {
		t.Fatalf("CreateScratchpad: %v", err)
	}
	changed, err := CreateScratchpad(agentDir, "keep\nreplaced\nkeep too", "test", true)
	if err != nil {
		t.Fatalf("CreateScratchpad: %v", err)
	}
	unchanged, err := CreateScratchpad(agentDir, "keep\nreplace me\nkeep too", "test", true)
	if err != nil {
		t.Fatalf("CreateScratchpad: %v", err)
	}

	// 1. A differing pair yields a patch, which is what the handler reports as Identical=false.
	out, err := diffScratchpadEntriesInDir(agentDir, filepath.Base(agentDir), differing.ID, changed.ID)
	if err != nil {
		t.Fatalf("diff of differing entries: %v", err)
	}
	if out == "" {
		t.Fatal("expected a patch for differing entries")
	}
	for _, want := range []string{"-replace me", "+replaced"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected patch to contain %q, got:\n%s", want, out)
		}
	}

	// 2. An identical pair yields nothing, which is what the handler reports as Identical=true.
	outSame, err := diffScratchpadEntriesInDir(agentDir, filepath.Base(agentDir), differing.ID, unchanged.ID)
	if err != nil {
		t.Fatalf("diff of identical entries: %v", err)
	}
	if outSame != "" {
		t.Errorf("expected an empty patch for identical entries, got %q", outSame)
	}

	// 3. An ID that does not exist is an error, not an empty diff: the handler cannot mistake a
	// typo for "nothing changed".
	if _, err := diffScratchpadEntriesInDir(agentDir, filepath.Base(agentDir), "zzzz", changed.ID); err == nil {
		t.Error("expected an unknown entry ID to be an error")
	}
}

func TestListCommandsSnapshot(t *testing.T) {
	got := listCommandsSnapshot([]string{"bash", "date"})
	if len(got.Commands) != 2 || got.Commands[0] != "bash" || got.Commands[1] != "date" {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
	empty := listCommandsSnapshot(nil)
	if empty.Commands == nil || len(empty.Commands) != 0 {
		t.Errorf("nil input must yield an empty non-nil set: %+v", empty)
	}
}
