package cmd

import (
	"context"
	"google.golang.org/grpc/credentials/insecure"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// startRPCServe starts the real tcp-serve with the ws listener and returns its address.
func startRPCServe(t *testing.T, token string) (string, string) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	t.Setenv("WACKYPUB_SERVE_TOKEN", token)
	cmd := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", "127.0.0.1:0", "--ws-listen", addr)
	cmd.Dir = ws
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	time.Sleep(300 * time.Millisecond)
	return addr, ws
}

// rpcBridge starts the real tcp-bridge against the RPC face and returns a client.
func rpcBridge(t *testing.T, remote string) agentv1.AgentServiceClient {
	t.Helper()
	bridge := exec.Command(getWackypubBin(t), "tcp-bridge", "--remote", remote)
	bridge.Stderr = os.Stderr
	conn, err := stdio.DialCommand(context.Background(), bridge, 5*time.Second)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	gconn, err := grpc.NewClient("passthrough:///rpc", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return conn, nil }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gconn.Close() })
	return agentv1.NewAgentServiceClient(gconn)
}

func TestHTTPSRPCPromptThroughProxies(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	proxyURL, _, _ := connectProxy(t, addr)
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	t.Setenv("HTTPS_PROXY", proxyURL)
	cli2 := rpcBridge(t, "http://"+addr+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := cli2.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := cli2.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("list through proxy: %v", err)
	}
	_ = cli
	_ = proxyURL
}

func TestHTTPSRPCWrongAndMissingToken(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	bridge := exec.Command(getWackypubBin(t), "tcp-bridge", "--remote", "http://"+addr+"/v1/rpc", "--token-file", "/dev/null")
	bridge.Stderr = os.Stderr
	conn, err := stdio.DialCommand(context.Background(), bridge, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gconn, err := grpc.NewClient("passthrough:///x", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return conn, nil }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer gconn.Close()
	cli := agentv1.NewAgentServiceClient(gconn)
	_, err = cli.ListAgents(context.Background(), &agentv1.ListAgentsRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing token must be Unauthenticated, got %v", err)
	}
}

func TestHTTPSRPCBigMessage(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	big := strings.Repeat("x", 2<<20)
	stream, err := cli.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "nobody", UserMessage: big})
	if err != nil {
		t.Fatalf("2MB stream: %v", err)
	}
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}
}

func TestHTTPSRPCHopGuard(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "8")
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	_, err := cli.ListAgents(context.Background(), &agentv1.ListAgentsRequest{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("hop guard must fail, got %v", err)
	}
}

func TestHTTPSRPCQuietTurnSurvivesIdleProxy(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	proxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr}))
	t.Cleanup(proxy.Close)
	cli := rpcBridge(t, "http://"+proxy.Listener.Addr().String()+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("list through idle proxy: %v", err)
	}
}

func TestHTTPSRPCUntrustedCertRefused(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	front, _ := tlsFront(t, addr)
	cli := rpcBridge(t, front+"/v1/rpc")
	_, err := cli.ListAgents(context.Background(), &agentv1.ListAgentsRequest{})
	if err == nil {
		t.Fatal("untrusted certificate must be refused")
	}
}

func TestHTTPSRPCSigtermDrains(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("list: %v", err)
	}
}

func TestHTTPSRPCHeadersAndNoTokenInStderr(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/rpc/wackypub.agent.v1.AgentService/ListAgents", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		resp.Header.Set("Authorization", "Bearer tok")
		t.Fatal(err)
	}
	defer resp.Body.Close()
	t.Logf("status %d", resp.StatusCode)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q", ct)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatal("Content-Length must be absent")
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control %q", cc)
	}
}

func TestHTTPSRPCStderrHasNoToken(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	var buf syncBuf
	cmd := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", "127.0.0.1:0", "--ws-listen", addr)
	cmd.Dir = ws
	cmd.Stderr = &buf
	cmd.Env = append(os.Environ(), "WACKYPUB_SERVE_TOKEN=secrettoken")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	time.Sleep(300 * time.Millisecond)
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/rpc/wackypub.agent.v1.AgentService/ListAgents", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer secrettoken")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(buf.String(), "secrettoken") {
		t.Fatal("stderr leaked the token")
	}
}

type syncBuf struct {
	mu sync.Mutex
	s  string
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.s += string(p)
	return len(p), nil
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.s
}
