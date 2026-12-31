package agent

import (
	"context"
	"errors"
	"fmt"
	"google.golang.org/grpc/metadata"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// MaxGrpcMessageBytes is the maximum gRPC message size on every face of the
// agent service - tcp-serve, tcp-bridge, and the local bridge client - so no
// face can accept or refuse a message the others will not (D125). Without it
// the local client stays at grpc-go's 4 MiB receive default while the servers
// allow 50 MiB.
const MaxGrpcMessageBytes = 50 << 20

var (
	// ErrBridgeCommandNotFound indicates the bridge executable configured in REMOTE_MANIFEST does not exist.
	ErrBridgeCommandNotFound = errors.New("bridge command not found")
	// ErrBridgeProcessDied indicates the bridge subprocess exited unexpectedly or crashed mid-stream.
	ErrBridgeProcessDied = errors.New("bridge process exited unexpectedly")
)

// BridgeProcessDiedError provides structured diagnostics when a bridge process terminates unexpectedly.
type BridgeProcessDiedError struct {
	AgentID  string
	Command  string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *BridgeProcessDiedError) Error() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s: agent %q (command %q)", ErrBridgeProcessDied.Error(), e.AgentID, e.Command)
	if e.ExitCode != 0 {
		fmt.Fprintf(&sb, " exit code %d", e.ExitCode)
	}
	if e.Stderr != "" {
		fmt.Fprintf(&sb, " stderr: %s", strings.TrimSpace(e.Stderr))
	}
	if e.Err != nil {
		fmt.Fprintf(&sb, ": %v", e.Err)
	}
	return sb.String()
}

func (e *BridgeProcessDiedError) Unwrap() error {
	return ErrBridgeProcessDied
}

func (e *BridgeProcessDiedError) Is(target error) bool {
	return target == ErrBridgeProcessDied
}

// tailBuffer maintains a bounded trailing slice of output for diagnostic error context.
type tailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *tailBuffer) Write(p []byte) (n int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = b.buf[len(b.buf)-b.limit:]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// MaxBridgeHops caps how many bridges may route an agent back through itself.
const MaxBridgeHops = 8

// bridgeEnv returns the child environment with exactly one hop count: any existing
// WACKYPUB_BRIDGE_HOPS is dropped first, because os.Getenv reads the first match.
func bridgeEnv(hops int, overlays ...map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if envEntryName(e) == "WACKYPUB_BRIDGE_HOPS" {
			continue
		}
		out = append(out, e)
	}
	for _, overlay := range overlays {
		names := make([]string, 0, len(overlay))
		for name := range overlay {
			if name == "WACKYPUB_BRIDGE_HOPS" || isDotEnvLockedName(name) {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := overlay[name]
			if value == dotEnvUnsetValue {
				out = removeEnvEntries(out, name)
				continue
			}
			out = append(out, fmt.Sprintf("%s=%s", name, value))
		}
	}
	return append(out, fmt.Sprintf("WACKYPUB_BRIDGE_HOPS=%d", hops))
}

// dialBridgeConn spawns the bridge process configured for route, establishes a gRPC client
// connection over stdio pipes, and returns the *grpc.ClientConn and a cleanup function (D116 §4).
func dialBridgeConn(ctx context.Context, wsDir, agentID string, route RemoteRoute) (*grpc.ClientConn, func() error, error) {
	if err := checkAgentID(agentID); err != nil {
		return nil, nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	binPath, err := exec.LookPath(route.Command)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: REMOTE_MANIFEST route for %q: command %q: %v", ErrBridgeCommandNotFound, agentID, route.Command, err)
	}

	hops := 0
	if v := os.Getenv("WACKYPUB_BRIDGE_HOPS"); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			hops = n
		}
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get("wackypub-bridge-hops"); len(v) > 0 {
			if n, err := strconv.Atoi(v[0]); err == nil && n > hops {
				hops = n
			}
		}
	}
	if hops >= MaxBridgeHops {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "bridge hop limit %d reached for %q: the manifest routes this agent back to its own server", MaxBridgeHops, agentID)
	}
	var dotEnv map[string]string
	if wsDir != "" && agentID != "" {
		dotEnv, err = LoadAgentDotEnv(filepath.Join(wsDir, agentID))
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load agent .env for %q: %w", agentID, err)
		}
	}
	cmd := exec.CommandContext(ctx, binPath, route.Args...)
	cmd.Env = bridgeEnv(hops+1, dotEnv)
	cmd.Dir = wsDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // Process group isolation (D116 §6)

	// Fix #4: Use Go 1.20+ exec.Cmd.Cancel and WaitDelay for SIGTERM -> 5s grace -> SIGKILL escalation
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid, err := syscall.Getpgid(cmd.Process.Pid)
		if err == nil {
			return syscall.Kill(-pgid, syscall.SIGTERM)
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second

	tailBuf := &tailBuffer{limit: 4096}
	if os.Stderr != nil {
		cmd.Stderr = io.MultiWriter(os.Stderr, tailBuf)
	} else {
		cmd.Stderr = tailBuf
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("bridge stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, nil, fmt.Errorf("bridge stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, nil, fmt.Errorf("starting bridge %q: %w", route.Command, err)
	}

	conn := stdio.NewClientConn(cmd, stdin, stdout, 0)

	// Fix #5: Atomic flag preventing grpc-go redial loops on dead pipes
	var dialed atomic.Bool
	dialer := func(context.Context, string) (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("bridge connection closed: process cannot be reconnected")
		}
		return conn, nil
	}

	translateErr := func(err error) error {
		return translateBridgeError(err, agentID, route.Command, cmd, tailBuf)
	}

	unaryInterceptor := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		err := invoker(ctx, method, req, reply, cc, opts...)
		if err != nil {
			return translateErr(err)
		}
		return nil
	}

	streamInterceptor := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		cs, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, translateErr(err)
		}
		return &bridgeClientStream{ClientStream: cs, translate: translateErr}, nil
	}

	gc, err := grpc.NewClient(
		"passthrough:///"+agentID,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxGrpcMessageBytes), grpc.MaxCallSendMsgSize(MaxGrpcMessageBytes)),
		grpc.WithUnaryInterceptor(unaryInterceptor),
		grpc.WithStreamInterceptor(streamInterceptor),
	)
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("constructing bridge grpc client: %w", err)
	}

	var closeOnce sync.Once
	var closeErr error
	cleanup := func() error {
		closeOnce.Do(func() {
			closeErr = gc.Close()
		})
		return closeErr
	}

	return gc, cleanup, nil
}

// dialBridge spawns the bridge process configured for route, establishes a gRPC client
// over stdio pipes, and returns the client and a cleanup function (D116 §4).
func dialBridge(ctx context.Context, wsDir, agentID string, route RemoteRoute) (AgentClient, func() error, error) {
	gc, cleanup, err := dialBridgeConn(ctx, wsDir, agentID, route)
	if err != nil {
		return nil, nil, err
	}
	return agentv1.NewAgentServiceClient(gc), cleanup, nil
}

type bridgeClientStream struct {
	grpc.ClientStream
	translate func(error) error
}

func (s *bridgeClientStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil && err != io.EOF {
		return s.translate(err)
	}
	return err
}

func translateBridgeError(err error, agentID, command string, cmd *exec.Cmd, tailBuf *tailBuffer) error {
	if err == nil || err == io.EOF {
		return err
	}
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
		return err
	}

	code := status.Code(err)
	if code == codes.Unavailable || code == codes.Internal || code == codes.Unknown {
		exitCode := 0
		if cmd != nil && cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		var stderr string
		if tailBuf != nil {
			stderr = tailBuf.String()
		}
		return &BridgeProcessDiedError{
			AgentID:  agentID,
			Command:  command,
			ExitCode: exitCode,
			Stderr:   stderr,
			Err:      err,
		}
	}
	return err
}
