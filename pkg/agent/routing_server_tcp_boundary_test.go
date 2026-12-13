package agent

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func startBoundaryServer(t *testing.T, boundary bool) (string, *AgentSDK) {
	t.Helper()
	ws := t.TempDir()
	sdk := &AgentSDK{WorkspaceDir: ws}
	rs := NewRoutingServer(sdk)
	rs.Boundary = boundary
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(rs.StreamHandler))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.GracefulStop)
	return lis.Addr().String(), sdk
}

func invokePrompt(t *testing.T, addr, agentID, wsDir string) error {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var resp agentv1.ListAgentsResponse
	err = conn.Invoke(ctx, "/wackypub.agent.v1.AgentService/ListAgents",
		&agentv1.ListAgentsRequest{WorkspaceDir: wsDir}, &resp)
	return err
}

func TestTcpServeBoundaryRefusesForeignWorkspaceDir(t *testing.T) {
	addr, _ := startBoundaryServer(t, true)
	foreign := t.TempDir()
	err := invokePrompt(t, addr, "bob", foreign)
	if err == nil || !strings.Contains(err.Error(), "outside the served workspace") {
		t.Fatalf("foreign WorkspaceDir must be refused, got %v", err)
	}
}

func TestTcpServeBoundaryAcceptsOwnAndEmpty(t *testing.T) {
	addr, sdk := startBoundaryServer(t, true)
	for _, ws := range []string{"", sdk.WorkspaceDir, sdk.WorkspaceDir + string(filepath.Separator)} {
		err := invokePrompt(t, addr, "bob", ws)
		if err != nil && strings.Contains(err.Error(), "outside the served workspace") {
			t.Fatalf("WorkspaceDir %q must be accepted, got %v", ws, err)
		}
	}
}

func TestStdioServeUnaffectedByBoundary(t *testing.T) {
	addr, _ := startBoundaryServer(t, false)
	foreign := t.TempDir()
	err := invokePrompt(t, addr, "bob", foreign)
	if err != nil && strings.Contains(err.Error(), "outside the served workspace") {
		t.Fatalf("stdio-serve must keep passing foreign paths, got %v", err)
	}
}
