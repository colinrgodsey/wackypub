package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

const (
	DefaultCommandTimeoutSeconds = 900
	EnvCommandTimeoutSeconds     = "WACKYPUB_COMMAND_TIMEOUT_SECONDS"
)

type ExecToolArgs struct {
	Args  []string          `json:"args,omitempty" jsonschema_description:"List of CLI command line arguments passed positionally to the tool (supports inline <SCRATCHPAD_DATA id=\"X\" /> macros)"`
	Env   map[string]string `json:"env,omitempty" jsonschema_description:"Key-value object map of environment variables to set for the tool invocation (not macro-expanded)"`
	Stdin string            `json:"stdin,omitempty" jsonschema_description:"Optional stdin template string to pipe into the command (supports inline <SCRATCHPAD_DATA id=\"X\" /> macros)"`
}

// BuildFolderAgentTools constructs ADK functiontool instances for built-in tools (create_scratchpad, get_scratchpad, list_scratchpads, search_scratchpad, delete_scratchpad, diff_scratchpad, plus load_old_session when the agent folder has its own git repo)
// and a single generic run_command tool covering executables discovered under <agent_dir>/tools/.
func BuildFolderAgentTools(agentDir string, commandTimeoutSeconds ...int) (map[string]tool.Tool, []*genai.FunctionDeclaration, error) {
	return BuildFolderAgentToolsWithA2A(agentDir, nil, commandTimeoutSeconds...)
}

// BuildFolderAgentToolsWithA2A constructs ADK functiontool instances, injecting a2aMeta directly into spawned child process environments (D59).
func BuildFolderAgentToolsWithA2A(agentDir string, a2aMeta *A2AMetadata, commandTimeoutSeconds ...int) (map[string]tool.Tool, []*genai.FunctionDeclaration, error) {
	toolMap := make(map[string]tool.Tool)
	var decls []*genai.FunctionDeclaration

	timeoutSeconds := DefaultCommandTimeoutSeconds
	if len(commandTimeoutSeconds) > 0 {
		timeoutSeconds = commandTimeoutSeconds[0]
	}

	addTool := func(t tool.Tool) {
		toolMap[t.Name()] = t
		if decler, ok := t.(interface {
			Declaration() *genai.FunctionDeclaration
		}); ok {
			decls = append(decls, decler.Declaration())
		}
	}

	if err := registerScratchpadTools(agentDir, addTool); err != nil {
		return nil, nil, err
	}
	if err := registerCommandTools(agentDir, a2aMeta, timeoutSeconds, addTool); err != nil {
		return nil, nil, err
	}
	if err := registerSkillTools(agentDir, a2aMeta, timeoutSeconds, addTool); err != nil {
		return nil, nil, err
	}
	if err := registerSessionHistoryTools(agentDir, addTool); err != nil {
		return nil, nil, err
	}

	return toolMap, decls, nil
}

// prepareToolArgs validates scratchpad references, expands macros, and checks arg size limits.
func prepareToolArgs(agentDir string, rawArgs []string) ([]string, []string, error) {
	var warnings []string
	cmdArgs := make([]string, len(rawArgs))
	for i, rawArg := range rawArgs {
		// Check for binary scratchpad references in args (D48: args reject .dat entries outright)
		if strings.Contains(rawArg, "<SCRATCHPAD_DATA") {
			matches := scratchpadMacroRegex.FindAllString(rawArg, -1)
			for _, m := range matches {
				if strings.HasPrefix(m, "\\") {
					continue
				}
				idMatch := macroIDRegex.FindStringSubmatch(m)
				if len(idMatch) >= 2 {
					id := idMatch[1]
					_, _, isBinary, err := findScratchpadFile(agentDir, id)
					if err == nil && isBinary {
						return nil, nil, fmt.Errorf("cannot pass binary scratchpad entry %q in command args", id)
					}
				}
			}
		}

		expanded, w, err := ExpandScratchpadMacros(agentDir, rawArg)
		if err != nil {
			return nil, nil, err
		}
		for _, warn := range w {
			found := false
			for _, existing := range warnings {
				if existing == warn {
					found = true
					break
				}
			}
			if !found {
				warnings = append(warnings, warn)
			}
		}
		if len(expanded) > MaxExpandedArgBytes {
			return nil, nil, fmt.Errorf("expanded argument exceeds 500000 bytes (was %d) - use stdin/stdout scratchpad redirection instead", len(expanded))
		}
		cmdArgs[i] = expanded
	}
	return cmdArgs, warnings, nil
}

// resolveExecutableToolPath evaluates symlinks and resolves relative tool paths.
func resolveExecutableToolPath(toolPath string) string {
	absToolPath, err := filepath.Abs(toolPath)
	if err != nil {
		absToolPath = toolPath
	}
	if evalPath, err := filepath.EvalSymlinks(absToolPath); err == nil {
		absToolPath = evalPath
	}
	return absToolPath
}

// toolTimeoutContext creates a cancellation context for tool execution when timeout > 0.
func toolTimeoutContext(ctx context.Context, timeout int) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	}
	return ctx, func() {}
}

// prepareToolStdin parses and sets up stdin for tool execution, handling binary scratchpad redirection or macro expansion.
func prepareToolStdin(agentDir string, rawStdin string, warnings []string) (io.Reader, *os.File, []string, error) {
	if rawStdin == "" {
		return nil, nil, warnings, nil
	}
	trimmedStdin := strings.TrimSpace(rawStdin)
	// Check if stdin contains binary scratchpad references per D48
	if strings.Contains(trimmedStdin, "<SCRATCHPAD_DATA") {
		var binaryID string
		matches := scratchpadMacroRegex.FindAllString(trimmedStdin, -1)
		for _, m := range matches {
			if strings.HasPrefix(m, "\\") {
				continue
			}
			idMatch := macroIDRegex.FindStringSubmatch(m)
			if len(idMatch) >= 2 {
				id := idMatch[1]
				_, _, isBinary, err := findScratchpadFile(agentDir, id)
				if err == nil && isBinary {
					binaryID = id
					break
				}
			}
		}

		if binaryID != "" {
			// Exact match check: stdin must be ONLY this single macro reference
			isExact := false
			if len(matches) == 1 && scratchpadMacroRegex.FindString(trimmedStdin) == trimmedStdin {
				isExact = true
			}

			if !isExact {
				return nil, nil, nil, fmt.Errorf("cannot mix binary scratchpad entry %q with text in stdin", binaryID)
			}

			// Check for pagination/escaping attributes on binary reference per D48
			if macroSkipLinesRegex.MatchString(trimmedStdin) || macroNumLinesRegex.MatchString(trimmedStdin) || macroJsonEscapeRegex.MatchString(trimmedStdin) {
				return nil, nil, nil, fmt.Errorf("cannot use pagination or escaping attributes (skip_lines, num_lines, json_escape) with binary scratchpad entry %q", binaryID)
			}

			filePath, _, _, err := findScratchpadFile(agentDir, binaryID)
			if err != nil {
				return nil, nil, nil, err
			}
			f, err := os.Open(filePath)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("failed to open binary scratchpad entry %q: %w", binaryID, err)
			}
			return f, f, warnings, nil
		}
	}

	expandedStdin, w, err := ExpandScratchpadMacros(agentDir, rawStdin)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, warn := range w {
		found := false
		for _, existing := range warnings {
			if existing == warn {
				found = true
				break
			}
		}
		if !found {
			warnings = append(warnings, warn)
		}
	}
	return strings.NewReader(expandedStdin), nil, warnings, nil
}

// formatToolError formats the error and warning block for a failed tool execution.
func formatToolError(err error, execCtx context.Context, toolName string, timeout int, output string, warnings []string, stdoutBytes, stderrBytes []byte) error {
	var headline string
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		headline = fmt.Sprintf("tool %s timed out after %d seconds", toolName, timeout)
	} else {
		headline = fmt.Sprintf("tool %s failed: %s", toolName, err.Error())
	}

	errOut := output
	if len(warnings) > 0 {
		warningBlock := fmt.Sprintf("<WARNING>\n%s\n</WARNING>", strings.Join(warnings, "\n"))
		errOut = warningBlock + errOut
	}

	if len(stdoutBytes) > 0 || len(stderrBytes) > 0 || len(warnings) > 0 {
		return fmt.Errorf("%s\n%s", headline, errOut)
	}
	return fmt.Errorf("%s", headline)
}

func executeTool(ctx context.Context, agentDir string, toolName string, toolPath string, args ExecToolArgs, a2aMeta *A2AMetadata, timeoutSeconds ...int) (string, []string, error) {
	timeout := DefaultCommandTimeoutSeconds
	if len(timeoutSeconds) > 0 {
		timeout = timeoutSeconds[0]
	}

	cmdArgs, warnings, err := prepareToolArgs(agentDir, args.Args)
	if err != nil {
		return "", nil, err
	}

	absToolPath := resolveExecutableToolPath(toolPath)

	execCtx, cancel := toolTimeoutContext(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, absToolPath, cmdArgs...)
	cmd.Dir = agentDir
	baseEnv := os.Environ()
	// Harness-owned variables (A2A trust channel, PATH/HOME/TMPDIR/LANG) are captured here so a
	// model-supplied or .env-supplied value can never win the last-wins race (oracle audit A2).
	harnessEnv := harnessEnvFromBase(baseEnv)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	cmd.Cancel = func() error {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}

	// D59: Propagate A2A Metadata and legacy CallChain to the child process environment. These land
	// in harnessEnv rather than straight onto cmd.Env so they stay non-overridable by args.Env below.
	if a2aMeta != nil {
		denseJSON, err := a2aMeta.Encode()
		if err == nil && denseJSON != "" {
			harnessEnv[Agent2AgentEnvVar] = denseJSON
		}
		if len(a2aMeta.CallChain) > 0 {
			harnessEnv[CallChainEnvVar] = strings.Join(a2aMeta.CallChain, ",")
		}
	}

	dotEnv, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		return "", nil, fmt.Errorf("failed to load agent .env: %w", err)
	}

	// Order: base environment, then .env, then the model-supplied args.Env, with the harness-owned
	// entries forced on top last. args.Env still wins for every variable the harness does not own,
	// which is the precedence TestExecuteTool_DotEnvInjectionAndPrecedence pins.
	cmd.Env = childEnv(baseEnv, harnessEnv, dotEnv, args.Env)

	stdinReader, stdinFile, warnings, err := prepareToolStdin(agentDir, args.Stdin, warnings)
	if err != nil {
		return "", nil, err
	}
	if stdinReader != nil {
		cmd.Stdin = stdinReader
	}
	if stdinFile != nil {
		defer stdinFile.Close()
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// Commit before dispatch, in this process, so any A2A hop this call
	// makes carries a workspace_revision reflecting everything up to and
	// including this call - see D35's "Revised again" section for why this
	// can't live inside ValidateAgentTarget (runs in the spawned child, not
	// here) and why it applies uniformly to every run_command call rather
	// than only ones that happen to be cross-agent.
	wsDir := filepath.Dir(agentDir)
	agentID := filepath.Base(agentDir)
	traceLabel := fmt.Sprintf("%s (%s)", traceEventToolCall, toolName)
	warnWorkspaceEventCommit(agentID, traceLabel, CommitWorkspaceEvent(wsDir, agentID, traceLabel))

	if hookRes := runPreRunCommandHooks(execCtx, agentDir, toolName, absToolPath, cmdArgs, cmd.Env); hookRes != nil {
		for _, act := range hookRes.Actions {
			if act.Type == HookActionShortCircuit {
				if reason := strings.TrimSpace(act.Reason); reason != "" {
					commitEventBestEffort(wsDir, agentID, fmt.Sprintf("%s (%s: short-circuited: %s)", traceEventToolCall, toolName, reason))
				}
				output, buildErr := buildOutputBlocks(agentDir, []byte(act.Output), []byte(act.Stderr))
				if buildErr != nil {
					return "", warnings, buildErr
				}
				return output, warnings, nil
			}
		}
		if len(hookRes.MutatedEnv) > 0 {
			cmd.Env = childEnv(baseEnv, harnessEnv, dotEnv, args.Env, hookRes.MutatedEnv)
		}
	}

	err = cmd.Run()
	stdoutBytes := stdout.Bytes()
	stderrBytes := stderr.Bytes()

	output, buildErr := buildOutputBlocks(agentDir, stdoutBytes, stderrBytes)
	if buildErr != nil {
		if err != nil {
			return "", warnings, fmt.Errorf("tool %s failed: %v (failed to process output: %w)", toolName, err, buildErr)
		}
		return "", warnings, buildErr
	}

	if err != nil {
		return output, warnings, formatToolError(err, execCtx, toolName, timeout, output, warnings, stdoutBytes, stderrBytes)
	}

	return output, warnings, nil
}

// buildOutputBlocks formats captured stdout and stderr into blocks (<STDOUT>, <STDERR>).
// For text exceeding ScratchpadOutputThreshold, stores text verbatim using createScratchpadRaw (no macro expansion per D80).
// For binary content, stores verbatim using CreateBinaryScratchpad (D48).
func buildOutputBlocks(agentDir string, stdoutBytes, stderrBytes []byte) (string, error) {
	var stdoutBlock string
	if isBinary, mimeType := DetectMediaType(stdoutBytes); isBinary {
		// D48: Binary stdout is always routed to a .dat scratchpad entry regardless of size
		entry, err := CreateBinaryScratchpad(agentDir, stdoutBytes, "run_command", mimeType)
		if err != nil {
			return "", fmt.Errorf("failed to create binary stdout scratchpad entry: %w", err)
		}
		stdoutBlock = fmt.Sprintf("<STDOUT><SCRATCHPAD_DATA id=%q size=\"%d\" lines=\"0\" mime=%q /></STDOUT>", entry.ID, entry.Size, mimeType)
	} else if len(stdoutBytes) > ScratchpadOutputThreshold {
		entry, err := createScratchpadRaw(agentDir, string(stdoutBytes), "run_command")
		if err != nil {
			return "", fmt.Errorf("failed to create stdout scratchpad entry: %w", err)
		}
		stdoutBlock = fmt.Sprintf("<STDOUT><SCRATCHPAD_DATA id=%q size=\"%d\" lines=\"%d\" /></STDOUT>", entry.ID, entry.Size, entry.Lines)
	} else if len(stdoutBytes) > 0 {
		stdoutBlock = fmt.Sprintf("<STDOUT>\n%s\n</STDOUT>", string(stdoutBytes))
	} else {
		stdoutBlock = "<STDOUT></STDOUT>"
	}

	var stderrBlock string
	if isBinary, mimeType := DetectMediaType(stderrBytes); isBinary {
		// D48: Binary stderr is always routed to a .dat scratchpad entry regardless of size
		entry, err := CreateBinaryScratchpad(agentDir, stderrBytes, "run_command", mimeType)
		if err != nil {
			return "", fmt.Errorf("failed to create binary stderr scratchpad entry: %w", err)
		}
		stderrBlock = fmt.Sprintf("<STDERR><SCRATCHPAD_DATA id=%q size=\"%d\" lines=\"0\" mime=%q /></STDERR>", entry.ID, entry.Size, mimeType)
	} else if len(stderrBytes) > ScratchpadOutputThreshold {
		entry, err := createScratchpadRaw(agentDir, string(stderrBytes), "run_command")
		if err != nil {
			return "", fmt.Errorf("failed to create stderr scratchpad entry: %w", err)
		}
		stderrBlock = fmt.Sprintf("<STDERR><SCRATCHPAD_DATA id=%q size=\"%d\" lines=\"%d\" /></STDERR>", entry.ID, entry.Size, entry.Lines)
	} else if len(stderrBytes) > 0 {
		stderrBlock = fmt.Sprintf("<STDERR>\n%s\n</STDERR>", string(stderrBytes))
	}

	return stdoutBlock + stderrBlock, nil
}

// ContinuationReason defines the reason for an automatic continuation turn under D88.
type ContinuationReason string

const (
	ContinuationNone          ContinuationReason = ""
	ContinuationDeferredImage ContinuationReason = "deferred_image"
	ContinuationCompactedBail ContinuationReason = "compacted_bail"
	ContinuationEndOfTurnHook ContinuationReason = "end_of_turn_hook"

	// DefaultMaxAutoContinuations is the budget guard cap (4) for standard sessions (D88).
	DefaultMaxAutoContinuations = 4
	// DefaultMaxAutoContinuationsA2A is the budget guard cap (2) for A2A sessions (D88).
	DefaultMaxAutoContinuationsA2A = 2
)

// FolderAgent encapsulates an agent loaded from a folder environment (<ws_dir>/<agent_id>).
type FolderAgent struct {
	AgentID       string
	AgentDir      string
	DotEnv        map[string]string
	RuntimeConfig *RuntimeConfig
	SystemPrompt  string
	MemoryPrompt  string
	Model         model.LLM
	ADKAgent      agent.Agent
	// CompactionAgent is the ADK agent used for the compaction turn only (D45 routes
	// compaction through the real runner for cache-prefix identity). It carries the same
	// tools/declarations as ADKAgent but with a BeforeToolCallback that denies all tool
	// INVOCATION: the compaction model sees the agent's capabilities but cannot execute any.
	// CompactionToolDenials points at the counter the deny callback increments (shared with
	// the compaction-scoped agent's BeforeToolCallback) so callers can read the denial count
	// after a compaction run and include it in the post-compact payload.
	CompactionAgent            agent.Agent
	CompactionToolDenials      *int64
	MaxToolTurns               int
	CommandTimeoutSeconds      int
	A2AMeta                    *A2AMetadata
	UsageTracker               *TurnUsageTracker
	HookEnv                    map[string]string
	Tools                      []tool.Tool
	MaxAutoContinuations       *int
	MaxAutoContinuationsImages *int
	DisableAutoContinuation    bool
	// ToolEvents, when set, receives tool_call/tool_call_update protocol events from the
	// ADK Before/AfterTool callbacks during generation (D112 tool-call visibility). The field
	// is attached at load time; stream handlers drain it between chunks.
	ToolEvents *ToolEventSink
}

// LoadFolderAgent loads and initializes an agent from <wsDir>/<agentID>.
func LoadFolderAgent(wsDir string, agentID string, maxToolTurns int, commandTimeoutSeconds ...int) (*FolderAgent, error) {
	return LoadFolderAgentWithA2A(wsDir, agentID, nil, maxToolTurns, commandTimeoutSeconds...)
}

// LoadFolderAgentWithA2A loads and initializes an agent with explicit A2AMetadata context (D59).
func LoadFolderAgentWithA2A(wsDir string, agentID string, a2aMeta *A2AMetadata, maxToolTurns int, commandTimeoutSeconds ...int) (*FolderAgent, error) {
	return LoadFolderAgentWithHookEnv(wsDir, agentID, a2aMeta, nil, maxToolTurns, commandTimeoutSeconds...)
}

// LoadFolderAgentWithHookEnv loads and initializes an agent with explicit A2AMetadata context and hook environment mutations (D87).
// LoadFolderAgentWithHookEnv loads and initializes an agent with explicit A2AMetadata context
// and hook environment mutations (D87), resolving the runtime.json fallback chain to its
// primary level. The fallback machinery re-invokes loadFolderAgentFromRuntime per level at
// turn setup when the primary backend fails with a qualifying error.
func LoadFolderAgentWithHookEnv(wsDir string, agentID string, a2aMeta *A2AMetadata, hookEnv map[string]string, maxToolTurns int, commandTimeoutSeconds ...int) (*FolderAgent, error) {
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	agentDir := filepath.Join(wsDir, agentID)
	if !pathExists(agentDir) {
		return nil, fmt.Errorf("agent directory %s does not exist", agentDir)
	}

	// 0. Load .env file
	dotEnv, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load agent .env: %w", err)
	}

	// 1. Load runtime.json (primary level of the fallback chain)
	runtimeCfg, err := LoadRuntimeConfig(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read runtime config: %w", err)
	}

	return loadFolderAgentFromRuntime(agentDir, wsDir, agentID, a2aMeta, hookEnv, runtimeCfg, dotEnv, maxToolTurns, nil, commandTimeoutSeconds...)
}

// LoadFolderAgentWithHookEnvWithSink is LoadFolderAgentWithHookEnv with a D112 tool-call
// visibility sink: the loaded FolderAgent.ToolEvents is set and the ADK build wires
// Before/AfterTool callbacks to emit tool_call/tool_call_update events into it. Pass nil
// for the default (no visibility) behavior.
func LoadFolderAgentWithHookEnvWithSink(wsDir string, agentID string, a2aMeta *A2AMetadata, hookEnv map[string]string, maxToolTurns int, toolEvents *ToolEventSink, commandTimeoutSeconds ...int) (*FolderAgent, error) {
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	agentDir := filepath.Join(wsDir, agentID)
	if !pathExists(agentDir) {
		return nil, fmt.Errorf("agent directory %s does not exist", agentDir)
	}
	dotEnv, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load agent .env: %w", err)
	}
	runtimeCfg, err := LoadRuntimeConfig(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read runtime config: %w", err)
	}
	return loadFolderAgentFromRuntime(agentDir, wsDir, agentID, a2aMeta, hookEnv, runtimeCfg, dotEnv, maxToolTurns, toolEvents, commandTimeoutSeconds...)
}

// loadFolderAgentFromRuntime initializes an agent from an already-resolved runtime config
// (one level of the fallback chain). Each level is fully self-describing: the model
// constructor runs per level, so a fallback may be a different provider entirely.
func loadFolderAgentFromRuntime(agentDir, wsDir, agentID string, a2aMeta *A2AMetadata, hookEnv map[string]string, runtimeCfg *RuntimeConfig, dotEnv map[string]string, maxToolTurns int, toolEvents *ToolEventSink, commandTimeoutSeconds ...int) (*FolderAgent, error) {
	if runtimeCfg == nil {
		return nil, fmt.Errorf("runtime config cannot be nil for agent %s", agentID)
	}

	// 2. Render AGENTS.md (expanding @<FILE_PATH> macros)
	expandedPrompt, err := RenderAgentSystemPrompt(wsDir, agentID, hookEnv)
	if err != nil {
		return nil, fmt.Errorf("failed to render system prompt for agent %s: %w", agentID, err)
	}

	// 3. Read MEMORY.md
	memoryContent, err := ReadMemoryFile(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read memory file for agent %s: %w", agentID, err)
	}

	// 4. Initialize LLM Model adapter
	llmModel, err := newModelForRuntime(context.Background(), runtimeCfg, agentID, dotEnv)
	if err != nil {
		return nil, err
	}

	resolvedTimeout := DefaultCommandTimeoutSeconds
	if len(commandTimeoutSeconds) > 0 && commandTimeoutSeconds[0] != 0 {
		resolvedTimeout = commandTimeoutSeconds[0]
	} else if envVal := envValueWithOverlays([]map[string]string{dotEnv}, EnvCommandTimeoutSeconds); envVal != "" {
		if val, err := strconv.Atoi(envVal); err == nil {
			resolvedTimeout = val
		}
	}

	// 5. Build ADK functiontools for agent
	adkToolsMap, _, err := BuildFolderAgentToolsWithA2A(agentDir, a2aMeta, resolvedTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to build agent tools: %w", err)
	}
	var toolsList []tool.Tool
	for _, t := range adkToolsMap {
		toolsList = append(toolsList, t)
	}
	sort.Slice(toolsList, func(i, j int) bool {
		return toolsList[i].Name() < toolsList[j].Name()
	})

	if maxToolTurns <= 0 {
		maxToolTurns = DefaultMaxToolTurns
	}

	var maxAutoCont *int
	var maxAutoContImages *int
	disableAutoCont := false
	if runtimeCfg != nil {
		if runtimeCfg.MaxAutoContinuations != nil {
			maxAutoCont = runtimeCfg.MaxAutoContinuations
		}
		if runtimeCfg.MaxAutoContinuationsImages != nil {
			maxAutoContImages = runtimeCfg.MaxAutoContinuationsImages
		}
		if runtimeCfg.DisableAutoContinuation {
			disableAutoCont = true
		}
	}

	// 6. Construct ADK llmagent with agentID, expanded prompt instruction, maxToolTurns cap, runtimeCfg, model, tracker, and tools
	tracker := &TurnUsageTracker{
		DisableAutoContinuation: disableAutoCont,
	}
	ag, err := BuildADKAgentWithConfigAndTrackerWithSink(agentID, expandedPrompt, maxToolTurns, runtimeCfg, llmModel, agentDir, tracker, toolEvents, toolsList...)
	if err != nil {
		return nil, fmt.Errorf("failed to build ADK agent for folder agent %s: %w", agentID, err)
	}

	// Build the compaction-scoped agent with tool invocation denied. Zero request bytes
	// change (same declarations in the payload); only the impl path is vetoed.
	var compactionDenials int64
	compactionAgent, err := BuildADKAgentWithConfigAndTrackerForCompactionWithSink(agentID, expandedPrompt, maxToolTurns, runtimeCfg, llmModel, agentDir, tracker, &compactionDenials, toolEvents, toolsList...)
	if err != nil {
		return nil, fmt.Errorf("failed to build compaction agent for folder agent %s: %w", agentID, err)
	}

	return &FolderAgent{
		AgentID:                    agentID,
		AgentDir:                   agentDir,
		DotEnv:                     dotEnv,
		RuntimeConfig:              runtimeCfg,
		SystemPrompt:               expandedPrompt,
		MemoryPrompt:               memoryContent,
		Model:                      llmModel,
		ADKAgent:                   ag,
		CompactionAgent:            compactionAgent,
		CompactionToolDenials:      &compactionDenials,
		MaxToolTurns:               maxToolTurns,
		CommandTimeoutSeconds:      resolvedTimeout,
		A2AMeta:                    a2aMeta,
		UsageTracker:               tracker,
		HookEnv:                    hookEnv,
		Tools:                      toolsList,
		ToolEvents:                 toolEvents,
		MaxAutoContinuations:       maxAutoCont,
		MaxAutoContinuationsImages: maxAutoContImages,
		DisableAutoContinuation:    disableAutoCont,
	}, nil
}

// refreshSystemPromptAndAgent re-renders the agent's system prompt and rebuilds its ADKAgent
// when MEMORY.md was rewritten during compaction (D88).
func (fa *FolderAgent) refreshSystemPromptAndAgent() error {
	wsDir := filepath.Dir(fa.AgentDir)
	var hookEnvs []map[string]string
	if fa.HookEnv != nil {
		hookEnvs = append(hookEnvs, fa.HookEnv)
	}
	newPrompt, err := RenderAgentSystemPrompt(wsDir, fa.AgentID, hookEnvs...)
	if err != nil {
		return err
	}
	fa.SystemPrompt = newPrompt
	if fa.Model != nil {
		ag, err := BuildADKAgentWithConfigAndTracker(fa.AgentID, fa.SystemPrompt, fa.MaxToolTurns, fa.RuntimeConfig, fa.Model, fa.AgentDir, fa.UsageTracker, fa.Tools...)
		if err != nil {
			return err
		}
		fa.ADKAgent = ag

		compactionDenials := int64(0)
		ca, err := BuildADKAgentWithConfigAndTrackerForCompaction(fa.AgentID, fa.SystemPrompt, fa.MaxToolTurns, fa.RuntimeConfig, fa.Model, fa.AgentDir, fa.UsageTracker, &compactionDenials, fa.Tools...)
		if err != nil {
			return err
		}
		fa.CompactionAgent = ca
		fa.CompactionToolDenials = &compactionDenials
	}
	return nil
}

// compactionAgentLoader returns the per-level loader CheckAndCompactSessionWithFallback
// needs: level 0 reuses this FolderAgent's prebuilt CompactionAgent (cache-prefix
// identical to the primary), deeper levels rebuild via loadFolderAgentFromRuntime so the
// model constructor re-runs per provider - exactly what the normal turn path does.
func (fa *FolderAgent) compactionAgentLoader(wsDir string) func(cfg *RuntimeConfig) (agent.Agent, *int64, error) {
	return func(cfg *RuntimeConfig) (agent.Agent, *int64, error) {
		if cfg == nil {
			return fa.CompactionAgent, fa.CompactionToolDenials, nil
		}
		if cfg == fa.RuntimeConfig {
			return fa.CompactionAgent, fa.CompactionToolDenials, nil
		}
		loaded, err := loadFolderAgentFromRuntime(fa.AgentDir, wsDir, fa.AgentID, fa.A2AMeta, fa.HookEnv, cfg, fa.DotEnv, fa.MaxToolTurns, fa.ToolEvents, fa.CommandTimeoutSeconds)
		if err != nil {
			return nil, nil, err
		}
		return loaded.CompactionAgent, loaded.CompactionToolDenials, nil
	}
}

// readMemoryForChangeDetection reads MEMORY.md for the prompt-freshness detector. The bool
// reports whether the read succeeded; on error the caller must keep lastMemory at its last
// known value - conflating unreadable with empty would make an I/O error look like the
// operator cleared memory (or two errors in a row look like no change).
func readMemoryForChangeDetection(agentDir string) (string, bool) {
	content, err := ReadMemoryFile(agentDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to read MEMORY.md for change detection at %s: %v\n", filepath.Join(agentDir, "MEMORY.md"), err)
		return "", false
	}
	return content, true
}

// loadRuntimeCfgForGating loads runtime.json for image-deferral gating decisions. An
// absent runtime.json is fine (defaults apply); a parse failure logs the path so a broken
// config that silently disables image deferral is diagnosable.
func loadRuntimeCfgForGating(agentDir string) *RuntimeConfig {
	runtimeCfg, err := LoadRuntimeConfig(agentDir)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "Warning: failed to load runtime config at %s for image gating: %v\n", filepath.Join(agentDir, "runtime.json"), err)
		}
		return nil
	}
	return runtimeCfg
}

// persistTurn appends a session turn and records the accompanying workspace audit event,
// returning the first error with context about which step failed and the persist report
// for the turn. The turn cannot be considered durable unless both writes succeed, so
// strict call sites (failure records and continuation sentinels) surface the error
// instead of discarding it.
func persistTurn(agentDir, wsDir, agentID string, turn *genai.Content, eventLabel string) (PersistReport, error) {
	report, err := AppendSessionContent(agentDir, turn)
	if err != nil {
		return report, fmt.Errorf("appending turn (%s) for agent %s: %w", eventLabel, agentID, err)
	}
	if err := CommitWorkspaceEvent(wsDir, agentID, eventLabel); err != nil {
		return report, fmt.Errorf("committing workspace event (%s) for agent %s: %w", eventLabel, agentID, err)
	}
	return report, nil
}

// persistTurnLoud is persistTurn for call sites that do not need the report: a non-zero
// report still reaches the stderr log, because a persist drop must never be silent.
func persistTurnLoud(agentDir, wsDir, agentID string, turn *genai.Content, eventLabel string) error {
	report, err := persistTurn(agentDir, wsDir, agentID, turn, eventLabel)
	logPersistReport(agentID, eventLabel, report)
	return err
}

// commitEventBestEffort records a workspace audit event, logging failures instead of
// discarding them. Used for audit-trail events where a lost entry is tolerable but must
// still be visible in the log rather than silent.
func commitEventBestEffort(wsDir, agentID, eventLabel string) {
	if err := CommitWorkspaceEvent(wsDir, agentID, eventLabel); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to record workspace event %q for agent %s: %v\n", eventLabel, agentID, err)
	}
}

// appendDeferredImages decodes, normalizes, and appends deferred image user turns per D49/D88.
// Returns the number of successfully appended <IMAGE> turns.
func (fa *FolderAgent) appendDeferredImages(wsDir string, deferredScratchpadIDs []string) int {
	if fa.RuntimeConfig == nil || fa.RuntimeConfig.MaxImageDimension <= 0 {
		return 0
	}
	validCount := 0
	for _, spID := range deferredScratchpadIDs {
		filePath, _, isBinary, err := findScratchpadFile(fa.AgentDir, spID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to find deferred scratchpad %q for agent %q: %v\n", spID, fa.AgentID, err)
			failTurn := genai.NewContentFromText(fmt.Sprintf("<IMAGE_ERROR>Failed to load deferred image from scratchpad '%s': %v</IMAGE_ERROR>", spID, err), "user")
			if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, failTurn, "user (deferred image error)"); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to record deferred-image failure turn for agent %s: %v\n", fa.AgentID, err)
			}
			continue
		}
		if !isBinary {
			fmt.Fprintf(os.Stderr, "Warning: deferred scratchpad %q for agent %q is not binary data\n", spID, fa.AgentID)
			failTurn := genai.NewContentFromText(fmt.Sprintf("<IMAGE_ERROR>Failed to load deferred image from scratchpad '%s': entry is not binary image data</IMAGE_ERROR>", spID), "user")
			if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, failTurn, "user (deferred image error)"); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to record deferred-image failure turn for agent %s: %v\n", fa.AgentID, err)
			}
			continue
		}
		imgData, err := os.ReadFile(filePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to read deferred scratchpad file %s for agent %q: %v\n", filePath, fa.AgentID, err)
			failTurn := genai.NewContentFromText(fmt.Sprintf("<IMAGE_ERROR>Failed to read deferred image from scratchpad '%s': %v</IMAGE_ERROR>", spID, err), "user")
			if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, failTurn, "user (deferred image error)"); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to record deferred-image failure turn for agent %s: %v\n", fa.AgentID, err)
			}
			continue
		}
		jpegBytes, mimeType, err := NormalizeAndResizeImage(bytes.NewReader(imgData), fa.RuntimeConfig.MaxImageDimension)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to decode/resize deferred image from scratchpad %q for agent %q: %v\n", spID, fa.AgentID, err)
			failTurn := genai.NewContentFromText(fmt.Sprintf("<IMAGE_ERROR>Failed to process deferred image from scratchpad '%s': %v</IMAGE_ERROR>", spID, err), "user")
			if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, failTurn, "user (deferred image error)"); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to record deferred-image failure turn for agent %s: %v\n", fa.AgentID, err)
			}
			continue
		}
		turn := &genai.Content{
			Role: "user",
			Parts: []*genai.Part{
				{Text: fmt.Sprintf("<IMAGE>The following image is stored in scratchpad '%s'</IMAGE>", spID)},
				{
					InlineData: &genai.Blob{
						MIMEType: mimeType,
						Data:     jpegBytes,
					},
				},
			},
		}
		report, err := persistTurn(fa.AgentDir, wsDir, fa.AgentID, turn, "user (deferred image)")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to append deferred image turn for agent %s: %v\n", fa.AgentID, err)
			continue
		}
		if report.Dropped() {
			// A dropped image must be explicit and actionable for the model, not a silent
			// absence: the turn persisted above carries the drop banner, and this follow-up
			// turn tells the agent that queued the image why it is not there. The turn is
			// still counted so the continuation delivers the error to the model.
			fmt.Fprintf(os.Stderr, "Warning: deferred image from scratchpad %q for agent %q DROPPED at persist: %d byte(s) of inline image exceeded the %d-byte persist cap (source file %d bytes, %d bytes after normalization). Persisting an explicit image-error turn.\n", spID, fa.AgentID, report.DroppedBytes, MaxPersistTurnBytes, len(imgData), len(jpegBytes))
			dropTurn := genai.NewContentFromText(fmt.Sprintf("<IMAGE_ERROR>The queued image from scratchpad '%s' was dropped before the model could see it: the persisted turn exceeded the %d-byte persist cap (image was %d bytes after normalization, source file %d bytes). Re-queue a smaller image or render it at a lower resolution.</IMAGE_ERROR>", spID, MaxPersistTurnBytes, len(jpegBytes), len(imgData)), "user")
			if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, dropTurn, "user (deferred image dropped)"); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to record deferred-image drop turn for agent %s: %v\n", fa.AgentID, err)
			}
		}
		validCount++
	}
	return validCount
}

// persistLastUsage writes the tracker's last provider-reported usage to
// .last_usage.json, when there is a reading to write. The turn-start guard
// reads this record in a fresh process, so every path that can end a turn
// without reaching checkPostTurnCompaction - cancellation, a provider
// error, an early stop heading into compaction - must leave its last
// measurement here first; otherwise the next turn starts on a session
// whose fullness is only visible in a tracker that has since been reset
// or lost with the process.
func (fa *FolderAgent) persistLastUsage() {
	prompt, candidates, total := fa.UsageTracker.LastUsage()
	if prompt == 0 && candidates == 0 && total == 0 {
		return
	}
	model := ""
	preserveThinking := false
	if fa.RuntimeConfig != nil {
		model = fa.RuntimeConfig.Model
		preserveThinking = fa.RuntimeConfig.PreserveThinking
	}
	sessionEstimated := 0
	if turns, err := ReadSessionTurns(fa.AgentDir); err == nil {
		sessionEstimated = EstimateTokens(turns, preserveThinking)
	}
	estimated := sessionEstimated + fixedPromptTokens(fa.AgentDir, fa.SystemPrompt, fa.Tools)
	measured := total
	if measured == 0 {
		measured = prompt
	}
	ratio := 0.0
	if estimated > 0 && measured > 0 {
		ratio = float64(measured) / float64(estimated)
	}
	if !validMeasuredRatio(ratio) {
		ratio = 0
	}
	// D93: a silent failure here makes the next process fall back to
	// EstimateTokens, which runs 26-39% low.
	if err := WriteLastUsage(fa.AgentDir, &LastUsageRecord{
		PromptTokens:        prompt,
		CandidatesTokens:    candidates,
		TotalTokens:         total,
		Timestamp:           time.Now(),
		Model:               model,
		Ratio:               ratio,
		RatioModel:          model,
		RatioEstimateTokens: int32(estimated),
		RatioMeasuredTokens: measured,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to persist usage record for agent %s (compaction estimate will fall back to token estimation): %v\n", fa.AgentID, err)
	}
}

// checkPostTurnCompaction runs post-turn compaction if real token usage or estimated usage exceeds threshold (D68, D88).
func (fa *FolderAgent) checkPostTurnCompaction(ctx context.Context, wsDir string) {
	if fa.RuntimeConfig == nil || fa.RuntimeConfig.ContextWindow <= 0 {
		return
	}
	budget := contextBudget(fa.RuntimeConfig.ContextWindow, fa.RuntimeConfig.MaxOutputReserve, resolveOverheadPct(fa.AgentDir))

	// Same quantity as the mid-turn stop: provider prompt tokens when a fresh reading
	// exists, calibrated estimate otherwise. This used to compare provider TOTAL
	// tokens, which counts the reply as occupied context and made the stop and the
	// compaction it triggers disagree about how full the window is.
	var providerTokens int64
	if prompt, _, total := fa.UsageTracker.LastUsage(); total > 0 || prompt > 0 {
		fa.persistLastUsage()
		if total > 0 {
			providerTokens = int64(total)
		} else {
			providerTokens = int64(prompt)
		}
	}

	var measureTurns []*genai.Content
	if providerTokens <= 0 {
		curTurns, err := ReadSessionTurns(fa.AgentDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to read session turns for the post-turn compaction check for agent %s: %v\n", fa.AgentID, err)
		}
		measureTurns = curTurns
	}
	used, _ := contextUsedForAgent(providerTokens, measureTurns, fa.RuntimeConfig.PreserveThinking, fa.AgentDir, contextModel(fa.RuntimeConfig))

	// major-compact-memory-pct is an independent trigger: a bloated
	// MEMORY.md is consolidated even when the session sits under its budget.
	// The cycling guard in memoryExceedsPct bounds this to at most one
	// major per pass cycle.
	if exceedsBudget(used, budget) || memoryNeedsMajor(fa.AgentDir, fa.RuntimeConfig) {
		// Reset before and after: the compaction agent shares this tracker,
		// so a stale ModelCalls or breaker state from the finished turn
		// would hijack the compaction call itself, and the compaction
		// call's own usage must not be left behind to look like a fresh
		// over-budget reading on the next turn.
		fa.UsageTracker.Reset()
		if _, err := CheckAndCompactSessionWithFallback(ctx, fa.AgentDir, fa.RuntimeConfig, fa.compactionAgentLoader(wsDir), true, false, nil); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: post-turn session compaction error: %v\n", err)
		}
		fa.UsageTracker.Reset()
	}
}

// measuredUsageBeforeTurn returns the freshest provider-reported token count
// from before this turn. The in-memory tracker is same-process and therefore
// fresher than the persisted record, so it wins whenever it holds a reading;
// the persisted record is consulted only when the tracker is empty (a fresh
// process). A persisted record marked Compacted predates the last
// compaction, so it describes a session that no longer exists on disk and is
// ignored. Total tokens is the quantity the post-turn check uses for the
// next call; prompt tokens is the fallback when no total was recorded.
func (fa *FolderAgent) measuredUsageBeforeTurn() int64 {
	if prompt, _, total := fa.UsageTracker.LastUsage(); total > 0 || prompt > 0 {
		if total > 0 {
			return int64(total)
		}
		return int64(prompt)
	}
	if rec, err := ReadLastUsage(fa.AgentDir); err == nil && rec != nil && !rec.Compacted && !rec.Estimated {
		if rec.TotalTokens > 0 {
			return int64(rec.TotalTokens)
		}
		return int64(rec.PromptTokens)
	}
	return 0
}

// checkColdStartCompaction performs an emergency cold-start compaction guard before turn 1 for uncompacted sessions.
func (fa *FolderAgent) checkColdStartCompaction(ctx context.Context, turns []*genai.Content, lastMemory string) ([]*genai.Content, string, error) {
	if fa.RuntimeConfig == nil || fa.RuntimeConfig.ContextWindow <= 0 {
		return turns, lastMemory, nil
	}
	budget := contextBudget(fa.RuntimeConfig.ContextWindow, fa.RuntimeConfig.MaxOutputReserve, resolveOverheadPct(fa.AgentDir))
	// A session already measured as full must never start a turn. The
	// measured reading predates whatever input was appended since it was
	// taken, and the raw estimate under-reads provider usage by up to
	// 65%, so neither alone is safe: take the larger of the freshest
	// measured reading and the calibrated estimate of the current turns.
	measured := fa.measuredUsageBeforeTurn()
	used, _ := contextUsedForAgent(measured, turns, fa.RuntimeConfig.PreserveThinking, fa.AgentDir, contextModel(fa.RuntimeConfig))
	if estimated, _ := contextUsedForAgent(0, turns, fa.RuntimeConfig.PreserveThinking, fa.AgentDir, contextModel(fa.RuntimeConfig)); estimated > used {
		used = estimated
	}
	if exceedsBudget(used, budget) {
		// Reset before and after, as in checkPostTurnCompaction: the
		// compaction agent shares fa.UsageTracker, so a previous turn's
		// call count or breaker state would hijack the compaction call.
		fa.UsageTracker.Reset()
		compacted, err := CheckAndCompactSessionWithFallback(ctx, fa.AgentDir, fa.RuntimeConfig, fa.compactionAgentLoader(filepath.Dir(fa.AgentDir)), true, false, nil)
		fa.UsageTracker.Reset()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: cold-start session compaction error: %v\n", err)
		} else if compacted {
			refreshed, err := ReadSessionTurns(fa.AgentDir)
			if err != nil {
				// Compaction already rewrote session.jsonl on disk; continuing with the
				// pre-compaction transcript would generate against the very history we
				// just paid to shrink. Abort loudly instead of proceeding silently.
				return nil, lastMemory, fmt.Errorf("compaction succeeded but reload of session for agent %q failed: %w", fa.AgentID, err)
			}
			if len(refreshed) > 0 {
				turns = refreshed
			}
			curMem, ok := readMemoryForChangeDetection(fa.AgentDir)
			if ok && curMem != lastMemory {
				lastMemory = curMem
				if err := fa.refreshSystemPromptAndAgent(); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to refresh system prompt after memory change for agent %s: %v\n", fa.AgentID, err)
				}
			}
		}
	}
	return turns, lastMemory, nil
}

func (fa *FolderAgent) compactForContinuation(ctx context.Context, yield func(string, error) bool) bool {
	var overflow *ContextOverflowInfo
	if fa.UsageTracker != nil {
		overflow = fa.UsageTracker.Overflow
	}
	preserveThinking := fa.RuntimeConfig != nil && fa.RuntimeConfig.PreserveThinking
	// Get the measurement on disk before the reset below erases it: if the
	// caller disconnects while this compaction runs, the next turn must
	// still see the fullness that caused the early stop.
	fa.persistLastUsage()
	fa.UsageTracker.Reset()
	// The compaction agent shares this tracker, so its own call writes
	// usage back into it; clear that on the way out, or the turn-exit
	// persist would record the compaction call's reading (and un-mark a
	// Compacted record) as if it were generation usage.
	defer fa.UsageTracker.Reset()
	if overflow != nil {
		if overflow.Budget <= 0 {
			overflow.Budget = overflowSeedBudget(fa.RuntimeConfig, overflow)
		}
		ctx = context.WithValue(ctx, compactionOverflowKey{}, overflow)
	}

	maxPasses := 1
	if overflow != nil {
		maxPasses = 8
	}
	initialTargetTurns := 0
	totalArchivedTurns := 0

	for pass := 0; pass < maxPasses; pass++ {
		if overflow != nil && pass > 0 {
			// Carry forward the working budget and turn chunk size from the pass that
			// just succeeded, while resetting per-pass retry byte/token floors so the
			// next batch of turns is evaluated cleanly on its own.
			if overflow.LastCompactedTurns > 0 {
				overflow.MaxTurns = overflow.LastCompactedTurns
			}
			overflow.LastArchivedTokens = 0
			overflow.LastSeedBytes = 0
		}
		beforeTurns, err := ReadSessionTurns(fa.AgentDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: auto-continuation compaction error: %v\n", err)
			yield(fmt.Sprintf("\n\n[Auto-continuation aborted: failed to read session turns: %v - incomplete status.]", err), nil)
			return false
		}
		usedBefore, sourceBefore := contextUsedForAgent(0, beforeTurns, preserveThinking, fa.AgentDir, contextModel(fa.RuntimeConfig))

		var compacted bool
		maxAttempts := 1
		if overflow != nil {
			maxAttempts = 3
		}
		for attempt := 0; attempt < maxAttempts; attempt++ {
			// Reset tracker before each compaction attempt so ModelCalls starts at 0
			// and the mid-turn tool-loop budget check never hijacks a compaction retry.
			if fa.UsageTracker != nil {
				fa.UsageTracker.Reset()
			}
			compacted, err = CheckAndCompactSessionWithFallback(ctx, fa.AgentDir, fa.RuntimeConfig, fa.compactionAgentLoader(filepath.Dir(fa.AgentDir)), true, false, nil)
			if err != nil && overflow != nil {
				if _, ok := detectContextOverflow(err); ok && attempt+1 < maxAttempts {
					nextBudget := overflow.Budget / 2
					if overflow.LastArchivedTokens > 0 && overflow.LastArchivedTokens/2 < nextBudget {
						nextBudget = overflow.LastArchivedTokens / 2
					}
					if nextBudget < 1 {
						nextBudget = 1
					}
					overflow.Budget = nextBudget
					continue
				}
			}
			break
		}
		if err != nil {
			if overflow != nil {
				yield("", contextOverflowRecoveryError(overflow, err))
			} else {
				fmt.Fprintf(os.Stderr, "Warning: auto-continuation compaction error: %v\n", err)
				yield(fmt.Sprintf("\n\n[Auto-continuation aborted: session compaction error: %v - incomplete status.]", err), nil)
			}
			return false
		}
		afterTurns, err := ReadSessionTurns(fa.AgentDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: auto-continuation compaction error: %v\n", err)
			yield(fmt.Sprintf("\n\n[Auto-continuation aborted: failed to read session turns: %v - incomplete status.]", err), nil)
			return false
		}
		usedAfter, _ := contextUsedForAgent(0, afterTurns, preserveThinking, fa.AgentDir, contextModel(fa.RuntimeConfig))

		beforeNotices, beforeNoticeTokens := compactionNoticeAccounting(beforeTurns, preserveThinking)
		afterNotices, afterNoticeTokens := compactionNoticeAccounting(afterTurns, preserveThinking)
		hasReduction := len(afterTurns)-afterNotices < len(beforeTurns)-beforeNotices ||
			usedAfter-afterNoticeTokens < usedBefore-beforeNoticeTokens
		if !compacted || !hasReduction {
			if overflow != nil {
				yield("", contextOverflowRecoveryError(overflow, fmt.Errorf("compaction produced no reduction")))
			} else {
				fmt.Fprintf(os.Stderr, "Warning: auto-continuation compaction produced no reduction (session may exceed safe budget)\n")
				yield("\n\n[Auto-continuation aborted: session compaction produced no reduction - incomplete status.]", nil)
			}
			return false
		}

		if overflow != nil {
			if pass == 0 && overflow.LastTargetTurns > 0 {
				initialTargetTurns = overflow.LastTargetTurns
			}
			totalArchivedTurns += overflow.LastCompactedTurns
		}

		var budget int
		if fa.RuntimeConfig != nil {
			budget = contextBudget(fa.RuntimeConfig.ContextWindow, fa.RuntimeConfig.MaxOutputReserve, resolveOverheadPct(fa.AgentDir))
		}
		overBudget := budget > 0 && usedAfter >= int64(budget)
		moreChunksNeeded := false
		if overflow != nil && overflow.ShrunkTurns && initialTargetTurns > 0 && totalArchivedTurns < initialTargetTurns {
			if nextProt := overflowProtectedStart(afterTurns); nextProt > 0 {
				for _, t := range afterTurns[:nextProt] {
					if t != nil && !isPersistentMemoryTurn(t) && !strings.Contains(ContentText(t), "<COMPACTION_NOTICE>") {
						moreChunksNeeded = true
						break
					}
				}
			}
		}

		if overBudget || moreChunksNeeded {
			if overflow != nil && pass+1 < maxPasses {
				if nextProt := overflowProtectedStart(afterTurns); nextProt > 0 {
					continue
				}
			}
			if overBudget {
				if overflow != nil {
					yield("", contextOverflowRecoveryError(overflow, fmt.Errorf("compaction insufficient: session still at %d tokens", usedAfter)))
				} else {
					fmt.Fprintf(os.Stderr, "Warning: auto-continuation compaction left the session at %d tokens (measured by %s) above budget %d\n", usedAfter, sourceBefore, budget)
					yield(fmt.Sprintf("\n\n[Auto-continuation aborted: compaction insufficient - session still at %d tokens against budget %d - incomplete status.]", usedAfter, budget), nil)
				}
				return false
			}
		}
		return true
	}
	return false
}

// autoContinuationBudgets returns the two D88 continuation budgets for this turn:
// (generalCap, imageCap). The general budget guards compaction bails and other
// continuation causes; the image budget guards deferred-image continuations and
// defaults to the agent maxToolTurns, so every action a turn can take is an image
// load the budget can cover. Explicit runtime.json values override.
func (fa *FolderAgent) autoContinuationBudgets() (int, int) {
	generalCap := DefaultMaxAutoContinuations
	if fa.A2AMeta != nil {
		generalCap = DefaultMaxAutoContinuationsA2A
	}
	if fa.MaxAutoContinuations != nil {
		generalCap = *fa.MaxAutoContinuations
	}
	imageCap := fa.MaxToolTurns
	if imageCap <= 0 {
		imageCap = DefaultMaxToolTurns
	}
	if fa.MaxAutoContinuationsImages != nil {
		imageCap = *fa.MaxAutoContinuationsImages
	}
	if fa.DisableAutoContinuation {
		generalCap = 0
		imageCap = 0
	}
	return generalCap, imageCap
}

// turnStopReason classifies how the turn iteration that just finished reached its end.
func (fa *FolderAgent) turnStopReason(hasCompactedBail, hasDeferredImages bool) string {
	if fa.UsageTracker != nil {
		fa.UsageTracker.mu.Lock()
		breakerTripped := fa.UsageTracker.FailureBreakerTripped
		maxToolsHit := fa.UsageTracker.MaxToolTurnsHit
		fa.UsageTracker.mu.Unlock()
		if breakerTripped {
			return TurnStopFailureBreaker
		}
		if maxToolsHit {
			return TurnStopMaxToolTurns
		}
	}
	if hasCompactedBail {
		return TurnStopCompactedBail
	}
	if hasDeferredImages {
		return TurnStopDeferredImage
	}
	return TurnStopCompleted
}

// turnDurationMs returns the elapsed wall-clock milliseconds of the turn iteration that
// just ended, or 0 if no start timestamp was recorded.
func (fa *FolderAgent) turnDurationMs() int64 {
	if fa.UsageTracker == nil {
		return 0
	}
	fa.UsageTracker.mu.Lock()
	started := fa.UsageTracker.TurnStartedAt
	fa.UsageTracker.mu.Unlock()
	if started.IsZero() {
		return 0
	}
	d := time.Since(started).Milliseconds()
	if d < 0 {
		return 0
	}
	return d
}

// fireEndOfTurnHooks builds EndOfTurnPayload and runs the end-of-turn hook chain for fa.
func (fa *FolderAgent) fireEndOfTurnHooks(ctx context.Context, stopReason string, durationMs int64, continuationCount, maxContinuations int, canContinue bool) *HookChainResult {
	if fa.AgentDir == "" {
		return nil
	}
	return runEndOfTurnHooks(ctx, fa.AgentDir, EndOfTurnPayload{
		AgentID:           fa.AgentID,
		SessionPath:       filepath.Join(fa.AgentDir, SessionFileName),
		StopReason:        stopReason,
		DurationMs:        durationMs,
		ContinuationCount: continuationCount,
		MaxContinuations:  maxContinuations,
		CanContinue:       canContinue,
	})
}

// handleContinuationOrCompaction determines whether to continue generation (due to mid-turn compaction bail,
// deferred images, or an end-of-turn hook continuation request) or finish and run post-turn compaction.
// Returns true if another turn iteration should run.
func (fa *FolderAgent) handleContinuationOrCompaction(
	ctx context.Context,
	wsDir string,
	deferredScratchpadIDs []string,
	lastContinuationReason *ContinuationReason,
	continuationCount *int,
	imageContinuationCount *int,
	maxContinuations int,
	maxImageContinuations int,
	yield func(string, error) bool,
) bool {
	hasDeferredImages := fa.RuntimeConfig != nil && fa.RuntimeConfig.MaxImageDimension > 0 && len(deferredScratchpadIDs) > 0
	hasCompactedBail := fa.UsageTracker != nil && fa.UsageTracker.StoppedEarlyForCompaction
	stopReason := fa.turnStopReason(hasCompactedBail, hasDeferredImages)
	durationMs := fa.turnDurationMs()

	// Image Re-inflation Edge Case:
	// If an image blob re-inflates context past budget on the continuation turn,
	// the continuation bails and reports an explicit incomplete status rather than looping.
	if hasCompactedBail && *lastContinuationReason == ContinuationDeferredImage {
		yield("\n\n[Auto-continuation aborted: image re-inflated context past budget - incomplete status.]", nil)
		fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
		return false
	}

	if fa.DisableAutoContinuation {
		fa.checkPostTurnCompaction(ctx, wsDir)
		fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
		return false
	}

	// Budget gate: image-driven continuations (deferred images, including the image+bail
	// coincidence) draw from the image budget; compaction-bail-only continuations draw
	// from the general budget. Every denial is loud and names the budget and its knob.
	if hasCompactedBail || hasDeferredImages {
		if hasCompactedBail && !hasDeferredImages {
			if *continuationCount >= maxContinuations {
				fa.checkPostTurnCompaction(ctx, wsDir)
				yield(fmt.Sprintf("\n\n"+autoContinuationBudgetExhaustedNotice+": %d of %d used - stopping with incomplete status. Raise maxAutoContinuations in runtime.json to allow more.]", *continuationCount, maxContinuations), nil)
				fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
				return false
			}
		} else if *imageContinuationCount >= maxImageContinuations {
			fa.checkPostTurnCompaction(ctx, wsDir)
			yield(fmt.Sprintf("\n\n"+autoContinuationBudgetExhaustedNotice+" (images): %d of %d used - stopping with incomplete status. Raise maxAutoContinuationsImages in runtime.json to allow more.]", *imageContinuationCount, maxImageContinuations), nil)
			fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
			return false
		}
	}

	// Coincidence Ordering (Image + Bail in same turn):
	// If both conditions occur in the same turn:
	// 1. Post-turn compaction runs first on the text/tool results to free headroom.
	// 2. The deferred <IMAGE> user turn is appended second.
	// 3. Exactly one continuation is triggered (ContinuationDeferredImage),
	//    allowing the image turn to drive the resumption with maximum context headroom (no redundant compaction marker).
	if hasCompactedBail && hasDeferredImages {
		if !fa.compactForContinuation(ctx, yield) {
			fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
			return false
		}

		validImages := fa.appendDeferredImages(wsDir, deferredScratchpadIDs)
		if validImages == 0 {
			fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
			return false
		}

		*lastContinuationReason = ContinuationDeferredImage
		*imageContinuationCount++
		return true
	}

	// Mid-turn Bail only:
	// When a turn bails mid-turn (StoppedEarlyForCompaction = true),
	// post-turn compaction executes immediately in the turn's cleanup block
	// using the real LastPromptTokens that triggered the bail (superseding D77's skip).
	if hasCompactedBail {
		if !fa.compactForContinuation(ctx, yield) {
			fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
			return false
		}

		// The harness appends an imperative sentinel user turn
		sentinelTurn := genai.NewContentFromText(`<CONTINUATION reason="post-compaction">Session context was compacted. Resume and complete your task from where you left off, referencing any updated persistent memory.</CONTINUATION>`, "user")
		if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, sentinelTurn, "user"); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to record continuation sentinel for agent %s: %v\n", fa.AgentID, err)
			yield("\n\n[Auto-continuation aborted: failed to record post-compaction sentinel - incomplete status.]", nil)
			fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
			return false
		}

		*lastContinuationReason = ContinuationCompactedBail
		*continuationCount++
		return true
	}

	// Deferred Image only:
	if hasDeferredImages {
		// Post-turn compaction check if real tokens >= threshold before adding image
		fa.checkPostTurnCompaction(ctx, wsDir)
		validImages := fa.appendDeferredImages(wsDir, deferredScratchpadIDs)
		if validImages == 0 {
			fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, false)
			return false
		}

		*lastContinuationReason = ContinuationDeferredImage
		*imageContinuationCount++
		return true
	}

	// Normal turn completion:
	// When a turn completes normally and real tokens >= threshold, compact post-turn.
	fa.checkPostTurnCompaction(ctx, wsDir)

	canContinue := !fa.DisableAutoContinuation && *continuationCount < maxContinuations
	hookRes := fa.fireEndOfTurnHooks(ctx, stopReason, durationMs, *continuationCount, maxContinuations, canContinue)
	if hookRes != nil {
		if sentinelText, ok := buildEndOfTurnContinuationSentinel(hookRes.Actions); ok {
			// Single-sited D88 budget enforcement for hook-requested continuations:
			// EndOfTurnPayload.CanContinue is advisory for hooks, whereas this check is
			// the hard guarantee that a hook returning HookActionContinue on every turn
			// cannot loop past MaxAutoContinuations.
			if *continuationCount >= maxContinuations {
				yield(fmt.Sprintf("\n\n"+autoContinuationBudgetExhaustedNotice+": %d of %d used - stopping with incomplete status. Raise maxAutoContinuations in runtime.json to allow more.]", *continuationCount, maxContinuations), nil)
				return false
			}

			sentinelTurn := genai.NewContentFromText(sentinelText, "user")
			if err := persistTurnLoud(fa.AgentDir, wsDir, fa.AgentID, sentinelTurn, "user (end-of-turn continuation)"); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to record end-of-turn continuation sentinel for agent %s: %v\n", fa.AgentID, err)
				yield("\n\n[Auto-continuation aborted: failed to record end-of-turn continuation sentinel - incomplete status.]", nil)
				return false
			}

			*lastContinuationReason = ContinuationEndOfTurnHook
			*continuationCount++
			return true
		}
	}

	return false
}

// generateGuardError reports whether a session may start a generation turn, and why not.
//
// Strict (resumable=false): the session must end on a user turn. Generating against a
// session that doesn't (empty, or already ends on a model turn) hands the model no new
// input to react to, which just produces a confused response. AddAndGenerateTurn (the
// "prompt" command) satisfies this itself by appending a user turn first.
//
// Resumable (resumable=true): for fallback re-runs only. A zero-text mid-turn failover
// re-runs the turn against whatever the primary already persisted, so a session ending
// mid-run (on a tool response, or on a model turn left behind by a killed run) is a
// legitimate start; only an empty session is rejected.
func generateGuardError(agentID string, turns []*genai.Content, resumable bool) error {
	if len(turns) == 0 {
		if resumable {
			return fmt.Errorf("cannot re-run: session for agent %q is empty - nothing to resume", agentID)
		}
		return fmt.Errorf("cannot generate: session for agent %q does not end on a user turn - add one first (\"wackypub agent add\") or use \"wackypub agent prompt\" to do both in one call", agentID)
	}
	if !resumable && turns[len(turns)-1].Role != "user" {
		return fmt.Errorf("cannot generate: session for agent %q does not end on a user turn - add one first (\"wackypub agent add\") or use \"wackypub agent prompt\" to do both in one call", agentID)
	}
	return nil
}

// GenerateTurnStream performs the agent generation turn yielding an iterator (iter.Seq2[string, error])
// that produces each text chunk as it is generated by the model across tool events and auto-continuation turns (D88).
func (fa *FolderAgent) GenerateTurnStream(ctx context.Context) iter.Seq2[string, error] {
	return fa.generateTurnStreamWithGuard(ctx, false)
}

// GenerateTurnStreamResumable is GenerateTurnStream for fallback re-runs: it accepts a
// session that ends mid-run (on a tool response or on a model turn left behind by a
// killed run) instead of requiring a user-turn ending, because a zero-text mid-turn
// failover re-runs the turn against the partial state the primary already persisted
// (see generateGuardError).
func (fa *FolderAgent) GenerateTurnStreamResumable(ctx context.Context) iter.Seq2[string, error] {
	return fa.generateTurnStreamWithGuard(ctx, true)
}

// generateTurnStreamWithGuard is the shared GenerateTurnStream body. resumable selects
// the session-start guard (strict: ends-on-user-turn; resumable: any non-empty session).
func (fa *FolderAgent) generateTurnStreamWithGuard(ctx context.Context, resumable bool) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		// Every exit from this closure - cancellation, provider error, empty
		// response, a consumer that stopped reading - leaves the last
		// measurement on disk for the next turn's start guard. The guard is
		// armed only once the generation loop has reset the tracker, so a
		// pre-turn exit (cancelled context, guard error) can never overwrite
		// a record with stale tracker state from a previous turn.
		loopStarted := false
		defer func() {
			if loopStarted {
				fa.persistLastUsage()
			}
		}()
		if ctx.Err() != nil {
			yield("", ctx.Err())
			return
		}

		// 0. Session-start guard (see generateGuardError). AddAndGenerateTurn (the
		// "prompt" command) satisfies the strict form itself by appending a user turn
		// first.
		turns, err := ReadSessionTurns(fa.AgentDir)
		if err != nil {
			yield("", fmt.Errorf("failed to read session turns: %w", err))
			return
		}
		if err := generateGuardError(fa.AgentID, turns, resumable); err != nil {
			yield("", err)
			return
		}

		wsDir := filepath.Dir(fa.AgentDir)
		sessionSvc := NewFileSessionService(wsDir)
		// no readable prior memory means 'changed', which errs toward refreshing it.
		lastMemory, _ := readMemoryForChangeDetection(fa.AgentDir)

		// 1. Emergency Cold-Start Pre-Turn Guard: Retain a pre-turn check in GenerateTurnStream
		// *only* as a defensive valve before call 1 for uncompacted cold-start sessions.
		// When the freshest measured usage (or, failing that, the calibrated estimate)
		// reaches the budget, it calls CheckAndCompactSession(..., force: true) so it
		// forcefully shrinks the oversized session before any generation call.
		turns, lastMemory, err = fa.checkColdStartCompaction(ctx, turns, lastMemory)
		if err != nil {
			yield("", err)
			return
		}

		if err := generateGuardError(fa.AgentID, turns, resumable); err != nil {
			yield("", err)
			return
		}

		// Budget Guard (D88): two budgets, so image-driven work and compaction-driven
		// work cannot starve each other. General: compaction bails and other causes.
		// Image: deferred-image continuations, defaults to maxToolTurns. Resets on every external user message.
		maxContinuations, maxImageContinuations := fa.autoContinuationBudgets()

		continuationCount := 0
		imageContinuationCount := 0
		lastContinuationReason := ContinuationNone

		for {
			if ctx.Err() != nil {
				yield("", ctx.Err())
				return
			}

			// Reset usage tracker for this generation turn so continuations do not inherit stale call counts or flags
			if fa.UsageTracker != nil {
				fa.UsageTracker.Reset()
			}
			loopStarted = true

			// Prompt & Memory Freshness: If post-turn compaction rewrote MEMORY.md,
			// the continuation turn re-renders the system prompt before building the runner
			// so the model sees updated memory immediately.
			curMem, ok := readMemoryForChangeDetection(fa.AgentDir)
			if ok && curMem != lastMemory {
				lastMemory = curMem
				if err := fa.refreshSystemPromptAndAgent(); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to refresh system prompt after memory change for agent %s: %v\n", fa.AgentID, err)
				}
			}

			// Fresh runner per turn iteration (re-reads clean disk state from FileSessionService)
			r, err := runner.New(runner.Config{
				AppName:           "wackypub",
				Agent:             fa.ADKAgent,
				SessionService:    sessionSvc,
				AutoCreateSession: true,
			})
			if err != nil {
				yield("", fmt.Errorf("failed to create runner: %w", err))
				return
			}

			var deferredScratchpadIDs []string
			var turnYieldedAny bool
			var overflow *ContextOverflowInfo

			capture := &providerErrorCapture{}
			runCtx := context.WithValue(ctx, providerErrorCaptureKey{}, capture)
			for event, err := range r.Run(runCtx, "user", fa.AgentID, nil, agent.RunConfig{}) {
				if err != nil {
					info, overflowOK := detectContextOverflow(err)
					if !overflowOK && capture != nil {
						info, overflowOK = detectContextOverflowRaw(capture.raw(), capture.status())
					}
					if overflowOK {
						currentTurns, readErr := ReadSessionTurns(fa.AgentDir)
						if readErr == nil && fa.RuntimeConfig != nil {
							info.Estimate = int64(EstimateTokens(currentTurns, fa.RuntimeConfig.PreserveThinking))
						}
						if fa.UsageTracker != nil {
							fa.UsageTracker.mu.Lock()
							fa.UsageTracker.Overflow = info
							fa.UsageTracker.StoppedEarlyForCompaction = true
							if info.ProviderTokens > 0 {
								fa.UsageTracker.LastPromptTokens = int32(info.ProviderTokens)
								fa.UsageTracker.LastTotalTokens = int32(info.ProviderTokens)
							}
							fa.UsageTracker.mu.Unlock()
						}
						overflow = info
						break
					}
					if ctx.Err() != nil {
						yield("", ctx.Err())
					} else if reason := providerErrorReason(err); reason != "" {
						yield("", fmt.Errorf("runner execution error: %s: %w", reason, err))
					} else if reason := capture.reason(); reason != "" {
						yield("", fmt.Errorf("runner execution error: %s: %w", reason, err))
					} else {
						yield("", fmt.Errorf("runner execution error: %w", err))
					}
					return
				}
				if ctx.Err() != nil {
					yield("", ctx.Err())
					return
				}
				if event != nil {
					if event.Content != nil {
						for _, p := range event.Content.Parts {
							if p != nil && p.FunctionResponse != nil && (p.FunctionResponse.Name == "get_scratchpad" || p.FunctionResponse.Name == "load_skill_extra") {
								respMap := p.FunctionResponse.Response
								if respMap != nil {
									if def, ok := respMap["deferred"].(bool); ok && def {
										if spID, ok := respMap["scratchpad_id"].(string); ok && spID != "" {
											deferredScratchpadIDs = append(deferredScratchpadIDs, spID)
										}
									}
								}
							}
						}
					}
					text := ExtractTextFromEvent(event)
					if text != "" {
						turnYieldedAny = true
						if !yield(text, nil) {
							return
						}
					}
				}
			}

			if ctx.Err() != nil {
				yield("", ctx.Err())
				return
			}

			if overflow == nil && !turnYieldedAny {
				yield("", fmt.Errorf("received empty response from agent"))
				return
			}

			// Commit workspace event per turn boundary ("assistant")
			commitEventBestEffort(wsDir, fa.AgentID, "assistant")

			if !fa.handleContinuationOrCompaction(ctx, wsDir, deferredScratchpadIDs, &lastContinuationReason, &continuationCount, &imageContinuationCount, maxContinuations, maxImageContinuations, yield) {
				return
			}
		}
	}
}

// GenerateTurn performs the agent generation turn for the current session using Google ADK runner.Runner.
// Uses FileSessionService to read and write session history directly to session.jsonl.
// Returns the full assistant response text joined across all yielded chunks with \n\n.
func (fa *FolderAgent) GenerateTurn(ctx context.Context) (string, error) {
	var chunks []string
	for chunk, err := range fa.GenerateTurnStream(ctx) {
		if err != nil {
			return "", err
		}
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
	}
	if len(chunks) == 0 {
		return "", fmt.Errorf("received empty response from agent")
	}
	return strings.Join(chunks, "\n\n"), nil
}
