package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"google.golang.org/grpc"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// cancelOnlyServer is the gRPC service behind the local control socket:
// CancelTurn and nothing else, so a same-machine `wackypub agent cancel`
// can end one turn inside a running server without a bearer token or a
// REMOTE_MANIFEST route.
type cancelOnlyServer struct {
	agentv1.UnimplementedAgentServiceServer
	sdk *AgentSDK
}

func (c *cancelOnlyServer) CancelTurn(ctx context.Context, req *agentv1.CancelTurnRequest) (*agentv1.CancelTurnResponse, error) {
	return c.sdk.CancelTurn(ctx, req)
}

// controlSocketDir is the fixed per-user directory holding control sockets.
// It is independent of $TMPDIR (os.TempDir) so a server and a cancel issued
// from a shell with a different TMPDIR still agree on the path, and its
// 0700 mode keeps other local users from squatting on or connecting to
// socket names inside it.
func controlSocketDir() (string, error) {
	dir := filepath.Join("/tmp", fmt.Sprintf("wackypub-ctl-%d", os.Getuid()))
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("creating control socket dir %s: %w", dir, err)
		}
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("verifying control socket dir %s: %w", dir, err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("control socket dir %s is not a 0700 directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Getuid()) {
		return "", fmt.Errorf("control socket dir %s is not owned by uid %d", dir, os.Getuid())
	}
	return dir, nil
}

// serveControlSocketPath is the Unix socket tcp-serve listens on for
// same-machine CancelTurn requests, named by the server's PID so a cancel
// can tell a live server's socket from a stale one left by a dead process.
// The directory is verified by both sides, so a stale socket file from a
// dead process of the same user can be removed safely.
func serveControlSocketPath(pid int) (string, error) {
	dir, err := controlSocketDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("wackypub-serve-%d.sock", pid)), nil
}

// ServeControlSocket listens on the workspace's per-PID control socket
// (serveControlSocketPath) and serves CancelTurn until cleanup is called.
// The directory is 0700 and the socket is 0600, so only the owning user
// can connect. A stale socket file from a dead process is removed before
// binding.
func ServeControlSocket(sdk *AgentSDK) (func(), error) {
	path, err := serveControlSocketPath(os.Getpid())
	if err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("control socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("control socket chmod %s: %w", path, err)
	}
	server := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(server, &cancelOnlyServer{sdk: sdk})
	go func() { _ = server.Serve(lis) }()
	return func() {
		server.Stop()
		_ = lis.Close()
		_ = os.Remove(path)
	}, nil
}
