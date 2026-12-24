package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpCLIStreamCap        = 256 << 10
	mcpCLIMaxCapture       = 10 << 20
	mcpCLIMaxConcurrent    = 16
	mcpCLIFinishedKeep     = 32
	mcpCLIImageMaxSide     = 1568
	mcpCLIImageMaxBytes    = 700 * 1024
	mcpMaxRequestBodyBytes = 16 << 20
)

const (
	mcpCLIDefaultMaxRunAge   = 2 * time.Hour
	mcpCLIDefaultWaitDelay   = 5 * time.Second
	mcpCLIDefaultFinishedTTL = time.Hour
)

type mcpCLIArgs struct {
	Args        []string `json:"args,omitempty"`
	Stdin       string   `json:"stdin,omitempty"`
	StdinBase64 string   `json:"stdin_base64,omitempty"`
	Run         string   `json:"run,omitempty"`
	WaitSeconds int      `json:"wait_seconds,omitempty"`
}

type mcpCLICapture struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	total int64
	limit int
}

func (c *mcpCLICapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total += int64(len(p))
	remaining := c.limit - c.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = c.buf.Write(p[:remaining])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *mcpCLICapture) snapshot() ([]byte, int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	data := append([]byte(nil), c.buf.Bytes()...)
	return data, c.total, c.total <= int64(c.limit)
}

type mcpCLIRun struct {
	id       string
	scope    string
	cmd      *exec.Cmd
	stdout   *mcpCLICapture
	stderr   *mcpCLICapture
	done     chan struct{}
	start    time.Time
	finish   time.Time
	timer    *time.Timer
	mu       sync.Mutex
	timedOut bool
}

func (r *mcpCLIRun) kill() {
	r.mu.Lock()
	cmd := r.cmd
	r.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	time.AfterFunc(10*time.Second, func() {
		select {
		case <-r.done:
			return
		default:
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})
}

type mcpCLIResult struct {
	Running         bool   `json:"running"`
	Run             string `json:"run,omitempty"`
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
	StdoutBytes     int64  `json:"stdout_bytes,omitempty"`
	StderrBytes     int64  `json:"stderr_bytes,omitempty"`
	StdoutType      string `json:"stdout_type,omitempty"`
	StdoutBinary    bool   `json:"stdout_binary,omitempty"`
	TimedOut        bool   `json:"timed_out,omitempty"`
}

type mcpCLIRunner struct {
	mu          sync.Mutex
	binary      string
	dir         string
	runs        map[string]*mcpCLIRun
	active      int
	finished    []string
	stopCh      chan struct{}
	stopOnce    sync.Once
	maxRunAge   time.Duration
	waitDelay   time.Duration
	finishedTTL time.Duration
}

func newMCPCLIRunner(dir string) *mcpCLIRunner {
	binary, err := os.Executable()
	if err != nil {
		binary = "wackypub"
	}
	return &mcpCLIRunner{
		binary:      binary,
		dir:         dir,
		runs:        map[string]*mcpCLIRun{},
		stopCh:      make(chan struct{}),
		maxRunAge:   mcpCLIDefaultMaxRunAge,
		waitDelay:   mcpCLIDefaultWaitDelay,
		finishedTTL: mcpCLIDefaultFinishedTTL,
	}
}

func mcpCLINewID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func mcpCLIEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "WACKYPUB_SERVE_") || strings.HasPrefix(e, "WACKYPUB_BRIDGE_") || strings.HasPrefix(e, "WACKYPUB_CALL_CHAIN") {
			continue
		}
		out = append(out, e)
	}
	return out
}

func mcpCLIGuard(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("args must not be empty")
	}
	for i, a := range args {
		switch a {
		case "tcp-serve", "stdio-serve", "tcp-bridge":
			return fmt.Errorf("refusing to start a server command")
		case "--ws":
			return fmt.Errorf("refusing to change workspace")
		case "--remote":
			return fmt.Errorf("refusing to change remote")
		}
		if strings.HasPrefix(a, "--ws=") || strings.HasPrefix(a, "--remote=") {
			return fmt.Errorf("refusing to change workspace or remote")
		}
		if a == "repl" && i > 0 && args[i-1] == "agent" {
			return fmt.Errorf("refusing interactive commands")
		}
		if a == "watch" && i > 0 && args[i-1] == "agent" {
			return fmt.Errorf("refusing agent watch; use read-session --last instead")
		}
	}
	return nil
}

func (r *mcpCLIRunner) pruneLocked(now time.Time) {
	cutoff := now.Add(-r.finishedTTL)
	kept := make([]string, 0, len(r.finished))
	for _, id := range r.finished {
		run := r.runs[id]
		if run == nil {
			continue
		}
		select {
		case <-run.done:
			if !run.finish.IsZero() && run.finish.Before(cutoff) {
				delete(r.runs, id)
				continue
			}
		default:
		}
		kept = append(kept, id)
	}
	for len(kept) > mcpCLIFinishedKeep {
		delete(r.runs, kept[0])
		kept = kept[1:]
	}
	r.finished = kept
}

func (r *mcpCLIRunner) start(args []string, stdin []byte) (*mcpCLIRun, error) {
	return r.startScoped(args, stdin, "*")
}

func (r *mcpCLIRunner) startScoped(args []string, stdin []byte, scope string) (*mcpCLIRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(time.Now())
	if r.active >= mcpCLIMaxConcurrent {
		return nil, fmt.Errorf("too many commands running")
	}
	run := &mcpCLIRun{
		id:     mcpCLINewID(),
		scope:  scope,
		stdout: &mcpCLICapture{limit: mcpCLIMaxCapture},
		stderr: &mcpCLICapture{limit: mcpCLIStreamCap},
		done:   make(chan struct{}),
		start:  time.Now(),
	}
	for r.runs[run.id] != nil {
		run.id = mcpCLINewID()
	}
	cmd := exec.Command(r.binary, args...)
	cmd.WaitDelay = r.waitDelay
	cmd.Dir = r.dir
	cmd.Env = mcpCLIEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Stdout = run.stdout
	cmd.Stderr = run.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	run.cmd = cmd
	r.runs[run.id] = run
	r.active++
	run.timer = time.AfterFunc(r.maxRunAge, func() {
		run.mu.Lock()
		run.timedOut = true
		run.mu.Unlock()
		run.kill()
	})
	go func() {
		_ = cmd.Wait()
		run.timer.Stop()
		run.mu.Lock()
		run.finish = time.Now()
		run.mu.Unlock()
		r.mu.Lock()
		r.active--
		r.finished = append(r.finished, run.id)
		r.pruneLocked(time.Now())
		r.mu.Unlock()
		close(run.done)
	}()
	return run, nil
}

func (r *mcpCLIRunner) get(id string) *mcpCLIRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs[id]
}

func (r *mcpCLIRunner) Shutdown() {
	r.stopOnce.Do(func() { close(r.stopCh) })
	r.mu.Lock()
	runs := make([]*mcpCLIRun, 0, len(r.runs))
	for _, run := range r.runs {
		runs = append(runs, run)
	}
	r.mu.Unlock()
	for _, run := range runs {
		run.kill()
	}
}

func (r *mcpCLIRunner) wait(ctx context.Context, run *mcpCLIRun, wait time.Duration) (*mcpCLIResult, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-run.done:
		return r.result(run, false), nil
	case <-timer.C:
		return r.result(run, true), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.stopCh:
		return nil, fmt.Errorf("server shutting down")
	}
}

func mcpCLICutUTF8(data []byte, n int) int {
	cut := n
	for i := 0; i < 4 && cut > 0; i++ {
		r, size := utf8.DecodeLastRune(data[:cut])
		if r == utf8.RuneError && size == 1 && data[cut-1] >= utf8.RuneSelf {
			cut--
			continue
		}
		break
	}
	return cut
}

func (r *mcpCLIRunner) result(run *mcpCLIRun, running bool) *mcpCLIResult {
	stdout, stdoutTotal, stdoutComplete := run.stdout.snapshot()
	stderr, stderrTotal, _ := run.stderr.snapshot()
	res := &mcpCLIResult{
		Running:     running,
		ExitCode:    -1,
		Run:         run.id,
		StdoutBytes: stdoutTotal,
		StderrBytes: stderrTotal,
	}
	run.mu.Lock()
	res.TimedOut = run.timedOut
	run.mu.Unlock()
	if !running && run.cmd.ProcessState != nil {
		res.ExitCode = run.cmd.ProcessState.ExitCode()
	}
	if len(stderr) > 0 {
		res.Stderr = string(stderr)
	}
	if stderrTotal > int64(len(stderr)) {
		res.StderrTruncated = true
	}
	if len(stdout) > 0 && adkAgent.IsBinaryContent(stdout) {
		res.StdoutBinary = true
		_, res.StdoutType = adkAgent.DetectMediaType(stdout)
		if !stdoutComplete {
			res.StdoutTruncated = true
		}
		return res
	}
	if len(stdout) > mcpCLIStreamCap {
		stdout = stdout[:mcpCLICutUTF8(stdout, mcpCLIStreamCap)]
		res.StdoutTruncated = true
	}
	res.Stdout = string(stdout)
	return res
}

func (r *mcpCLIRunner) content(run *mcpCLIRun, running bool) (*mcp.CallToolResult, error) {
	res := r.result(run, running)
	stdout, stdoutTotal, stdoutComplete := run.stdout.snapshot()
	if res.StdoutBinary && stdoutComplete && strings.HasPrefix(res.StdoutType, "image/") {
		scaled, mimeType, size, err := mcpCLIImage(stdout)
		if err == nil {
			meta, _ := json.Marshal(map[string]any{
				"exit_code": res.ExitCode, "running": res.Running, "run": res.Run,
				"stderr": res.Stderr, "stderr_truncated": res.StderrTruncated,
				"original_type": res.StdoutType, "original_size": stdoutTotal,
				"returned_type": mimeType, "returned_size": size,
				"max_dimension": mcpCLIImageMaxSide,
			})
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.ImageContent{Data: scaled, MIMEType: mimeType},
				&mcp.TextContent{Text: string(meta)},
			}}, nil
		}
	}
	body, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}, nil
}

func mcpCLIImage(data []byte) ([]byte, string, int, error) {
	for _, dimension := range []int{mcpCLIImageMaxSide, 1024, 768, 512, 256} {
		normalized, mimeType, err := adkAgent.NormalizeAndResizeImage(bytes.NewReader(data), dimension)
		if err != nil {
			return nil, "", 0, err
		}
		if len(normalized) <= mcpCLIImageMaxBytes {
			return normalized, mimeType, len(normalized), nil
		}
		img, _, err := image.Decode(bytes.NewReader(normalized))
		if err != nil {
			return nil, "", 0, err
		}
		for _, quality := range []int{60, 40, 25} {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
				return nil, "", 0, err
			}
			if buf.Len() <= mcpCLIImageMaxBytes {
				return buf.Bytes(), "image/jpeg", buf.Len(), nil
			}
		}
	}
	return nil, "", 0, fmt.Errorf("image exceeds %d bytes after scaling", mcpCLIImageMaxBytes)
}

func (m *mcpMount) finishCLI(ctx context.Context, run *mcpCLIRun, wait time.Duration) (*mcp.CallToolResult, any, error) {
	res, _, err := m.runner.contentAfterWait(ctx, run, wait)
	m.redactResult(res)
	return res, nil, err
}

var mcpScopeAgentCommands = map[string]bool{
	"prompt": true, "add": true, "add-media": true, "generate": true, "aside": true,
	"cancel": true, "context": true, "read-session": true, "read-memory": true,
}

var mcpScopeScratchCommands = map[string]bool{
	"create": true, "read": true, "read-data": true, "list": true, "search": true, "diff": true,
}

func mcpScopeDescription(scope mcpScope) string {
	return fmt.Sprintf("Run the wackypub CLI limited to agents %s. Allowed: agent prompt/add/add-media/generate/aside/cancel/context/read-session/read-memory <id>; agent scratchpad create/read/read-data/list/search/diff <id>; version. This is not a security boundary.", scope.key)
}

func (s mcpScope) allows(args []string) error {
	if s.all {
		return nil
	}
	if len(args) > 0 && args[0] == "version" {
		return nil
	}
	var id string
	switch {
	case len(args) >= 3 && args[0] == "agent" && mcpScopeAgentCommands[args[1]]:
		id = args[2]
	case len(args) >= 4 && args[0] == "agent" && args[1] == "scratchpad" && mcpScopeScratchCommands[args[2]]:
		id = args[3]
	default:
		return fmt.Errorf("scoped address allows only agent prompt/add/add-media/generate/aside/cancel/context/read-session/read-memory <id> and agent scratchpad create/read/read-data/list/search/diff <id> for agents %s", s.key)
	}
	for _, agent := range s.agents {
		if agent == id {
			return nil
		}
	}
	return fmt.Errorf("agent %q is not in scoped address %q", id, s.key)
}

func (m *mcpMount) wackypub(ctx context.Context, req *mcp.CallToolRequest, args mcpCLIArgs) (*mcp.CallToolResult, any, error) {
	if audit, ok := ctx.Value(mcpAuditKey{}).(*mcpAudit); ok {
		if len(args.Args) > 0 {
			audit.firstArg = m.redact(args.Args[0])
		} else if args.Run != "" {
			audit.firstArg = m.redact(args.Run)
		}
	}
	wait := time.Duration(args.WaitSeconds) * time.Second
	if wait <= 0 {
		wait = 45 * time.Second
	}
	if wait > 80*time.Second {
		wait = 80 * time.Second
	}
	scope, _ := ctx.Value(mcpScopeKey{}).(mcpScope)
	if args.Run != "" {
		if len(args.Args) > 0 || args.Stdin != "" || args.StdinBase64 != "" {
			return nil, nil, fmt.Errorf("run cannot be combined with args, stdin or stdin_base64")
		}
		run := m.runner.get(args.Run)
		if run == nil {
			return nil, nil, fmt.Errorf("run %q not found", args.Run)
		}
		if run.scope != scope.key {
			return nil, nil, fmt.Errorf("run %q belongs to a different MCP address", args.Run)
		}
		return m.finishCLI(ctx, run, wait)
	}
	if len(args.Args) == 0 {
		return nil, nil, fmt.Errorf("args or run is required")
	}
	if args.Stdin != "" && args.StdinBase64 != "" {
		return nil, nil, fmt.Errorf("stdin and stdin_base64 are mutually exclusive")
	}
	if err := mcpCLIGuard(args.Args); err != nil {
		return nil, nil, err
	}
	if err := scope.allows(args.Args); err != nil {
		return nil, nil, err
	}
	var stdin []byte
	if args.StdinBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(args.StdinBase64)
		if err != nil {
			return nil, nil, fmt.Errorf("stdin_base64 is not valid base64: %w", err)
		}
		stdin = decoded
	} else if args.Stdin != "" {
		stdin = []byte(args.Stdin)
	}
	run, err := m.runner.startScoped(args.Args, stdin, scope.key)
	if err != nil {
		return nil, nil, err
	}
	return m.finishCLI(ctx, run, wait)
}

func (r *mcpCLIRunner) contentAfterWait(ctx context.Context, run *mcpCLIRun, wait time.Duration) (*mcp.CallToolResult, any, error) {
	_, err := r.wait(ctx, run, wait)
	if err != nil {
		return nil, nil, err
	}
	content, err := r.content(run, !isDone(run))
	if err != nil {
		return nil, nil, err
	}
	return content, nil, nil
}

func isDone(run *mcpCLIRun) bool {
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}
