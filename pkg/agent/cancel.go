package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Cancellation scopes reported by CancelAgentTurn.
const (
	// CancelScopeInProcess means the turn was running in this process and its
	// registered context cancel function was called, which is D85's mechanism.
	CancelScopeInProcess = "in-process"
	// CancelScopeExternalProcess means the turn was running in another process, which
	// received SIGTERM on the strength of holding the agent's session lock.
	CancelScopeExternalProcess = "external-process"
	// CancelScopeRemoteServer means the turn was running inside a tcp-serve (or
	// stdio-serve) process and was cancelled through its local control socket,
	// so the server itself was not signalled.
	CancelScopeRemoteServer = "remote-server"
)

// sessionLockFileName is the lock file AcquireSessionLock creates; it is also where a
// running turn records the holder PID for exactly this diagnostic.
const sessionLockFileName = "session.lock"

// TurnCancellation reports which turn a cancellation request reached.
type TurnCancellation struct {
	AgentID string
	// Scope is CancelScopeInProcess, CancelScopeExternalProcess, or CancelScopeRemoteServer.
	Scope string
	// PID is the process that was signalled, set only for an external turn.
	PID int
	// Program is the holder's program name, for the acknowledgement line. Only the
	// executable name is reported, never the full argv, because wackypub invocations
	// carry whole prompts and sometimes credentials in their arguments.
	Program string
}

// CancelAgentTurn requests cancellation of the turn now running for agentID, in this
// process or in another one, and reports which it reached.
//
// Authorization is ValidateAgentTarget, the same gate prompt, add, and generate use.
// Cancelling ends another agent's work, so it is a mutating call and not exempt the way
// read-only diagnostics (InspectAgentDir, D16) are.
//
// An in-process turn is cancelled through the D85 registry via CancelTurn. A turn in
// another process cannot be reached through that map, and nothing else identifies it:
// what an outside process can act on is the session lock, which every turn holds for its
// whole duration and which records the holder PID. So the external path asks whether the
// lock is genuinely held and, only then, sends SIGTERM to the holder. SIGTERM is what the
// CLI already treats as a stop request (cmd/agent.go's signal context traps SIGINT and
// SIGTERM), so a cancelled remote turn unwinds through exactly the same context
// cancellation a operator gets from Ctrl-C in that terminal.
//
// Trusting the PID written in the lock file on its own would be unsafe: releasing a lock
// leaves the file in place, so the number in it is often a long-exited process, and any
// PID can be recycled onto an unrelated victim. Two independent facts must agree before
// anything is signalled: flock is currently held, so a live holder exists, and that
// holder is a wackypub process or this same executable. When they disagree the call
// refuses and says what it saw.
//
// Lock state is probed with LOCK_EX|LOCK_NB, which never queues: if the probe succeeds,
// nobody holds the lock and it is closed again immediately. That probe briefly takes the
// very short path a waiting turn might be blocked on, which is the whole cost of it.
//
// What a cancelled turn leaves behind: cancellation is observed at the existing
// context.Err() checkpoints in the turn loop, all of which are before the assistant
// turn-boundary commit, so the partial assistant text is not committed. The user message
// that started the turn stays in session.jsonl, because AddAndGenerateTurnStream appends
// it before generating, under the same lock. The lock is released by the deferred Release,
// so the session is immediately usable again instead of wedged.
func (s *AgentSDK) CancelAgentTurn(agentID string) (TurnCancellation, error) {
	if agentID == "" {
		return TurnCancellation{}, errAgentIDRequired
	}
	if _, err := ValidateAgentTarget(agentID); err != nil {
		return TurnCancellation{}, err
	}

	if _, err := s.CancelTurn(context.Background(), &agentv1.CancelTurnRequest{AgentId: agentID}); err == nil {
		return TurnCancellation{AgentID: agentID, Scope: CancelScopeInProcess}, nil
	}

	agentDir := s.AgentDir(agentID)

	// D121: whoever runs a turn holds the agent's own session.lock with its
	// PID for the whole turn, and cancel knows only that file - never a
	// downstream binary name, flag, or lock. The dispatching CLI holds it for
	// the whole stream it owns (see holdBridgedTurnLock), so the holder here is
	// the process running the turn; SIGTERM it and the bridge observes the
	// cancelled stream and stops the harness.
	holder, err := sessionLockHolder(agentDir)
	if err != nil {
		return TurnCancellation{}, err
	}
	if !holder.held {
		return TurnCancellation{AgentID: agentID}, fmt.Errorf("no in-flight turn for agent %q (%s)", agentID, holder.detail())
	}
	if !holder.recognized {
		return TurnCancellation{AgentID: agentID}, fmt.Errorf("refusing to cancel agent %q: its session lock is held by pid %d (%s), which is not a wackypub process - inspect it with `wackypub workspace locks` before signalling it by hand",
			agentID, holder.pid, holder.program)
	}
	if holder.pid == os.Getpid() {
		return TurnCancellation{}, fmt.Errorf("refusing to cancel agent %q: its session lock is held by this process, but the in-process turn registry has no turn to cancel", agentID)
	}
	// A server process holds the lock for every agent it serves, so SIGTERM
	// would stop the server, not the turn. Never signal it: cancel through
	// the server's local control socket (see serveControlSocketPath), and if
	// there is no reachable control endpoint for that server, refuse and do
	// nothing.
	isServer, cmdlineOK := processIsServerProcess(holder.pid)
	if !cmdlineOK {
		return TurnCancellation{}, fmt.Errorf("refusing to cancel agent %q: session lock is held by pid %d (%s), but its command line could not be read, so it cannot be proven safe to signal", agentID, holder.pid, holder.program)
	}
	if isServer {
		if err := s.cancelViaControlSocket(agentID, holder.pid); err != nil {
			return TurnCancellation{}, fmt.Errorf("refusing to signal pid %d (%s) holding agent %q's session lock: it is a server process, and the turn could not be cancelled through its control socket (%v). Cancel it from the web page or a remote client instead", holder.pid, holder.program, agentID, err)
		}
		return TurnCancellation{AgentID: agentID, Scope: CancelScopeRemoteServer, PID: holder.pid, Program: holder.program}, nil
	}
	if err := syscall.Kill(holder.pid, syscall.SIGTERM); err != nil {
		return TurnCancellation{AgentID: agentID}, fmt.Errorf("failed to send SIGTERM to pid %d holding agent %q's session lock: %w", holder.pid, agentID, err)
	}
	return TurnCancellation{AgentID: agentID, Scope: CancelScopeExternalProcess, PID: holder.pid, Program: holder.program}, nil
}

// lockHolder is who currently holds an agent's session lock.
type lockHolder struct {
	held       bool
	pid        int
	pidKnown   bool
	program    string
	recognized bool
	lockAbsent bool
}

func (h lockHolder) detail() string {
	if h.lockAbsent {
		return "no session.lock file, so nothing is holding the session"
	}
	if !h.pidKnown {
		return "session.lock is not held and records no usable PID"
	}
	return fmt.Sprintf("session.lock is not held; the PID %d recorded in it is leftover from a finished turn", h.pid)
}

// sessionLockHolder reports whether agentDir's session lock is currently held and, if so,
// who holds it. It reads the lock file without creating, truncating, or writing it.
func sessionLockHolder(agentDir string) (lockHolder, error) {
	var holder lockHolder
	f, err := os.OpenFile(filepath.Join(agentDir, sessionLockFileName), os.O_RDONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			holder.lockAbsent = true
			return holder, nil
		}
		return holder, fmt.Errorf("failed to open session lock in %s: %w", agentDir, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to close probed session lock in %s: %v\n", agentDir, err)
		}
	}()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			holder.held = true
		} else {
			return holder, fmt.Errorf("failed to probe session lock in %s: %w", agentDir, err)
		}
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return holder, fmt.Errorf("failed to read session lock in %s: %w", agentDir, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err == nil {
		holder.pid, holder.pidKnown = pid, true
		holder.program = processProgramName(pid)
		if holder.held {
			holder.recognized = processIsCancelTarget(pid)
		}
		return holder, nil
	}
	// The hint is empty or truncated (a Release leaves the file behind with
	// no PID) while the flock may still be genuinely held. The kernel
	// /proc/locks view names the real flock holder regardless of file
	// content, so recover it instead of giving up with "no usable PID".
	if holder.held {
		if kpid := holderPIDFromProcLocks(filepath.Join(agentDir, sessionLockFileName)); kpid > 0 {
			holder.pid, holder.pidKnown = kpid, true
			holder.program = processProgramName(kpid)
			holder.recognized = processIsCancelTarget(kpid)
		}
	}
	return holder, nil
}

// processProgramName returns the holder's executable name, or a marker when /proc has
// nothing to say about it. Deliberately not the full command line.
func processProgramName(pid int) string {
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		return filepath.Base(exe)
	}
	if pid > 0 && processIsLive(pid) {
		return "unknown program"
	}
	return "process gone"
}

// processIsCancelTarget reports whether pid is a process this build would recognise as a
// legitimate cancel target: a wackypub binary, or the same executable that is asking.
// The second clause is what lets a test binary cancel a child it spawned, and what makes
// a `go run` build cancelable too.
func processIsCancelTarget(pid int) bool {
	if pid <= 0 {
		return false
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false
	}
	if name := filepath.Base(exe); name == "wackypub" {
		return true
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	if exe == self {
		return true
	}
	selfResolved, errSelf := filepath.EvalSymlinks(self)
	exeResolved, errExe := filepath.EvalSymlinks(exe)
	if errSelf != nil || errExe != nil {
		return false
	}
	return exeResolved == selfResolved
}

// processIsLive reports whether a process exists. Signal 0 runs the existence and
// permission checks without delivering anything, so EPERM also means alive.
func processIsLive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// serveControlSocketPath is the Unix socket tcp-serve listens on for
// same-machine CancelTurn requests, named by the server's PID so a cancel
// can tell a live server's socket from a stale one left by a dead process.
// It lives in os.TempDir() rather than the workspace because Unix socket
// paths are capped at 108 bytes, which workspace paths routinely exceed.
func serveControlSocketPath(pid int) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("wackypub-serve-%d.sock", pid))
}

// cancelViaControlSocket cancels agentID's in-flight turn by dialing the
// local control socket of the server process holding its session lock.
// The turn's own context is cancelled in the server process, so exactly
// one turn ends and the server keeps serving every other agent. No bearer
// token is involved: the socket is 0600 and same-user only.
func (s *AgentSDK) cancelViaControlSocket(agentID string, serverPID int) error {
	sockPath := serveControlSocketPath(serverPID)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := grpc.NewClient("unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		}),
	)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := agentv1.NewAgentServiceClient(conn).CancelTurn(ctx, &agentv1.CancelTurnRequest{AgentId: agentID}); err != nil {
		return err
	}
	return nil
}

// processIsServerProcess reports whether pid is a wackypub serve process
// (tcp-serve or stdio-serve), which holds session locks for many agents
// and must never receive a turn-cancel SIGTERM. Only the subcommand token
// (the first positional argument, after argv[0] and any global flags) is
// inspected, for classification; nothing about the command line is
// reported. ok is false when the command line cannot be read, so callers
// fail closed instead of signalling an unidentified process.
func processIsServerProcess(pid int) (isServer, ok bool) {
	if pid <= 0 {
		return false, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false, false
	}
	tokens := strings.Split(string(data), "\x00")
	if len(tokens) < 2 {
		return false, true
	}
	skipNext := false
	for _, tok := range tokens[1:] {
		if tok == "" {
			continue
		}
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(tok, "-") {
			if !strings.Contains(tok, "=") && isValueFlag(tok) {
				skipNext = true
			}
			continue
		}
		// First positional token: the subcommand.
		return tok == "tcp-serve" || tok == "stdio-serve", true
	}
	return false, true
}

// isValueFlag reports whether a global flag consumes the following argv
// token as its value, so subcommand detection can skip it.
func isValueFlag(tok string) bool {
	switch tok {
	case "--ws", "--max-tool-turns", "--command-timeout-seconds", "--model", "-m", "--api-key", "--config":
		return true
	}
	return false
}
