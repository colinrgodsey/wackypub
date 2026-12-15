package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// Cancellation scopes reported by CancelAgentTurn.
const (
	// CancelScopeInProcess means the turn was running in this process and its
	// registered context cancel function was called, which is D85's mechanism.
	CancelScopeInProcess = "in-process"
	// CancelScopeExternalProcess means the turn was running in another process, which
	// received SIGTERM on the strength of holding the agent's session lock.
	CancelScopeExternalProcess = "external-process"
)

// sessionLockFileName is the lock file AcquireSessionLock creates; it is also where a
// running turn records the holder PID for exactly this diagnostic.
const sessionLockFileName = "session.lock"

// bridgeLockFileName is the flock wackyacp's bridge process takes on the agent
// folder for the whole lifetime of a bridged turn (internal/session.AcquireLock).
// The bridge, not the dispatching CLI, is the process that runs the harness turn;
// its lock carries no PID hint, so the holder is found through the kernel
// /proc/locks view instead.
const bridgeLockFileName = "acp-session.lock"

// TurnCancellation reports which turn a cancellation request reached.
type TurnCancellation struct {
	AgentID string
	// Scope is CancelScopeInProcess or CancelScopeExternalProcess.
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

	holder, err := sessionLockHolder(agentDir)
	if err != nil {
		return TurnCancellation{}, err
	}
	if holder.held {
		if !holder.recognized {
			return TurnCancellation{AgentID: agentID}, fmt.Errorf("refusing to cancel agent %q: its session lock is held by pid %d (%s), which is not a wackypub process - inspect it with `wackypub workspace locks` before signalling it by hand",
				agentID, holder.pid, holder.program)
		}
		if err := syscall.Kill(holder.pid, syscall.SIGTERM); err != nil {
			return TurnCancellation{AgentID: agentID}, fmt.Errorf("failed to send SIGTERM to pid %d holding agent %q's session lock: %w", holder.pid, agentID, err)
		}
		return TurnCancellation{AgentID: agentID, Scope: CancelScopeExternalProcess, PID: holder.pid, Program: holder.program}, nil
	}

	// A bridged turn lives in the wackyacp bridge process, not in the
	// dispatching CLI: the CLI holds the agent's session.lock only while its
	// D112 stream is open, and can release it early (async dispatch, a dying
	// wrapper) while the harness turn keeps running. The thing that holds the
	// turn for its whole lifetime is the bridge's flock on acp-session.lock.
	// That lock carries no PID hint, so recover the holder from the kernel
	// /proc/locks view - the same evidence the lock-wait path uses.
	manifest, err := LoadRemoteManifest(s.WorkspaceDir)
	if err != nil {
		return TurnCancellation{}, fmt.Errorf("loading REMOTE_MANIFEST: %w", err)
	}
	if route, bridged := manifest.Lookup(agentID); bridged {
		// The turn's true owner may live in the route's own agent folder
		// (wackyacp --agent-folder) rather than in this process's view of the
		// workspace: a cancel resolved from a different cwd/A2A context can
		// see an empty session.lock while the bridge is mid-turn elsewhere.
		// Probe every candidate lock location, then the kernel flock holder of
		// each, and signal the one that matches the configured bridge exe.
		for _, probe := range bridgedCancelProbes(agentDir, route) {
			bridgePid := holderPIDFromProcLocks(probe)
			if bridgePid <= 0 {
				continue
			}
			if !processMatchesRoute(bridgePid, route) {
				return TurnCancellation{AgentID: agentID}, fmt.Errorf("refusing to cancel agent %q: its bridge lock is held by pid %d (%s), which is not the configured bridge (%s) - inspect it with `wackypub workspace locks` before signalling it by hand",
					agentID, bridgePid, processProgramName(bridgePid), route.Command)
			}
			if err := syscall.Kill(bridgePid, syscall.SIGTERM); err != nil {
				return TurnCancellation{AgentID: agentID}, fmt.Errorf("failed to send SIGTERM to pid %d serving agent %q's bridge: %w", bridgePid, agentID, err)
			}
			return TurnCancellation{AgentID: agentID, Scope: CancelScopeExternalProcess, PID: bridgePid, Program: processProgramName(bridgePid)}, nil
		}
	}

	return TurnCancellation{AgentID: agentID}, fmt.Errorf("no in-flight turn for agent %q (%s)", agentID, holder.detail())
}

// bridgedCancelProbes returns the lock files a bridged turn's owner may hold:
// the bridge lock beside the locally resolved agent dir, plus - when the
// manifest route names an --agent-folder - both the session and bridge locks
// inside that folder. The kernel /proc/locks view is read for each candidate.
func bridgedCancelProbes(agentDir string, route RemoteRoute) []string {
	probes := []string{filepath.Join(agentDir, bridgeLockFileName)}
	for i, a := range route.Args {
		if a == "--agent-folder" && i+1 < len(route.Args) {
			folder := route.Args[i+1]
			probes = append(probes,
				filepath.Join(folder, bridgeLockFileName),
				filepath.Join(folder, sessionLockFileName),
			)
		}
	}
	return probes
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
	switch name := filepath.Base(exe); name {
	case "wackypub", "wackyacp":
		// wackyacp is the harness bridge: its bridge process traps SIGTERM
		// (cmd/wackyacp/main.go signal.NotifyContext) and tears the harness
		// turn down cleanly, so signalling it is the right cancel path for a
		// bridged turn whose dispatching CLI is gone.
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

// processMatchesRoute reports whether pid is running the executable named by a
// REMOTE_MANIFEST route command (after PATH resolution and symlink
// evaluation), or is a recognized wackypub/wackyacp process. This is the
// bridge-holder gate: cancel only signals the process the manifest itself
// configured to serve the agent's bridged turns.
func processMatchesRoute(pid int, route RemoteRoute) bool {
	if pid <= 0 {
		return false
	}
	if processIsCancelTarget(pid) {
		return true
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false
	}
	routeExe, err := exec.LookPath(route.Command)
	if err != nil {
		routeExe = route.Command
	}
	routeExe, err = filepath.EvalSymlinks(routeExe)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return false
	}
	return resolved == routeExe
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
