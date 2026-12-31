package agent

import (
	"context"
	"fmt"
	"net"
	"os"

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

// ServeControlSocket listens on the workspace's per-PID control socket
// (serveControlSocketPath) and serves CancelTurn until cleanup is called.
// The socket is 0600, so only the owning user can connect. A stale socket
// file from a dead process is removed before binding.
func ServeControlSocket(sdk *AgentSDK) (func(), error) {
	path := serveControlSocketPath(os.Getpid())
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
