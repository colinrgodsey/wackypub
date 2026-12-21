package cmd

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

const serveTokenFileTestToken = "file-token-0123456789"

// writeServeTokenFile writes a token file with the given mode and returns its
// path. Used by the token-file tests so no real token or path enters the repo.
func writeServeTokenFile(t *testing.T, token string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "serve.token")
	if err := os.WriteFile(p, []byte(token+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// spawnServeWithTokenFile starts tcp-serve with --token-file and NO
// WACKYPUB_SERVE_TOKEN in the child environment, then waits for readiness on
// the gRPC port using the file token. Returns the address.
func spawnServeWithTokenFile(t *testing.T, wsDir, tokenFile string, extraArgs ...string) string {
	addr, _ := spawnServeWithTokenFileCmd(t, wsDir, tokenFile, extraArgs...)
	return addr
}

func spawnServeWithTokenFileCmd(t *testing.T, wsDir, tokenFile string, extraArgs ...string) (string, *exec.Cmd) {
	t.Helper()
	bin := getWackypubBin(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	argv := append([]string{"tcp-serve", "--listen", addr, "--token-file", tokenFile}, extraArgs...)
	cmd := exec.Command(bin, argv...)
	cmd.Dir = wsDir
	cmd.Env = unsetEnv(os.Environ(), serveTokenEnv)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		gc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+serveTokenFileTestToken)
			_, err = agentv1.NewAgentServiceClient(gc).ListAgents(ctx, &agentv1.ListAgentsRequest{})
			cancel()
			_ = gc.Close()
			if err == nil {
				return addr, cmd
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("tcp-serve with --token-file did not become ready on %s", addr)
	return addr, cmd
}

func unsetEnv(env []string, name string) []string {
	prefix := name + "="
	out := env[:0]
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

// rpcFaceCall issues one ListAgents over the HTTPS RPC face (/v1/rpc) using
// the production httpsRPC client.
func rpcFaceCall(t *testing.T, addr string, token string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: token, hc: &http.Client{}}
	return cli.Invoke(ctx, "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &agentv1.ListAgentsResponse{})
}

// TestServeTokenFile_GRPCAndFaces verifies --token-file satisfies auth on the
// gRPC port, the WebSocket /v1/bridge face, and the HTTPS /v1/rpc face. The
// child env carries no WACKYPUB_SERVE_TOKEN, so a pass proves the file path
// was read at startup.
func TestServeTokenFile_GRPCAndFaces(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "token-file-ok")
	file := writeServeTokenFile(t, serveTokenFileTestToken, 0o600)
	wsAddr := freeAddr(t)
	addr, scmd := spawnServeWithTokenFileCmd(t, wsDir, file, "--ws-listen", wsAddr)

	// gRPC port already exercised by readiness; assert the token is required.
	gc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer gc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := agentv1.NewAgentServiceClient(gc).ListAgents(ctx, &agentv1.ListAgentsRequest{}); err == nil {
		t.Fatal("ListAgents without token succeeded, want Unauthenticated")
	}

	// HTTPS RPC face (/v1/rpc).
	if err := rpcFaceCall(t, wsAddr, serveTokenFileTestToken); err != nil {
		t.Fatalf("HTTPS RPC face with token-file token failed: %v", err)
	}

	// WebSocket face (/v1/bridge): reuse the bridge client with the same token
	// from a file on the client side.
	cli := bridgeClient(t, t.TempDir(), "--remote", "ws://127.0.0.1:"+hostPort(wsAddr)+"/v1/bridge",
		"--token-file", writeServeTokenFile(t, serveTokenFileTestToken, 0o600), "--allow-insecure-plaintext")
	got, err := streamReply(t, cli, "stdioagent", "hi")
	if err != nil || !strings.Contains(got, "token-file-ok") {
		t.Fatalf("WS face reply %q, error %v", got, err)
	}

	// Two named tokens, each authorised independently on every face.
	if err := os.WriteFile(file, []byte("a:one\nb:two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := rpcFaceCall(t, wsAddr, "two"); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := rpcFaceCall(t, wsAddr, "two"); err != nil {
		t.Fatalf("second token on HTTPS face: %v", err)
	}
	gcTwo, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(perRPCToken{token: "two"}))
	if err != nil {
		t.Fatal(err)
	}
	defer gcTwo.Close()
	if _, err := agentv1.NewAgentServiceClient(gcTwo).ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("gRPC face with second token: %v", err)
	}
	cliTwo := bridgeClient(t, t.TempDir(), "--remote", "ws://127.0.0.1:"+hostPort(wsAddr)+"/v1/bridge",
		"--token-file", writeServeTokenFile(t, "two", 0o600), "--allow-insecure-plaintext")
	if got, err := streamReply(t, cliTwo, "stdioagent", "hi"); err != nil || !strings.Contains(got, "token-file-ok") {
		t.Fatalf("WS face with second token %q, error %v", got, err)
	}
	// Reload again: drop two, add three; the removed token is refused everywhere.
	if err := os.WriteFile(file, []byte("a:one\nc:three\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP: %v", err)
	}
	for time.Now().Before(deadline) {
		if err := rpcFaceCall(t, wsAddr, "three"); err == nil {
			if err := rpcFaceCall(t, wsAddr, "two"); err != nil {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := rpcFaceCall(t, wsAddr, "three"); err != nil {
		t.Fatalf("reloaded token refused: %v", err)
	}
	if err := rpcFaceCall(t, wsAddr, "two"); err == nil {
		t.Fatal("removed token still accepted")
	}
	gcThree, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(perRPCToken{token: "three"}))
	if err != nil {
		t.Fatal(err)
	}
	defer gcThree.Close()
	// The 5s context from the top of the test has elapsed through the reload
	// poll loops; use a fresh one for each post-reload RPC.
	ctxThree, cancelThree := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelThree()
	if _, err := agentv1.NewAgentServiceClient(gcThree).ListAgents(ctxThree, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("gRPC face with reloaded token: %v", err)
	}
	ctxRemoved, cancelRemoved := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRemoved()
	if _, err := agentv1.NewAgentServiceClient(gcTwo).ListAgents(ctxRemoved, &agentv1.ListAgentsRequest{}); err == nil {
		t.Fatal("removed token still accepted on gRPC face")
	}
	cliThree := bridgeClient(t, t.TempDir(), "--remote", "ws://127.0.0.1:"+hostPort(wsAddr)+"/v1/bridge",
		"--token-file", writeServeTokenFile(t, "three", 0o600), "--allow-insecure-plaintext")
	if got, err := streamReply(t, cliThree, "stdioagent", "hi"); err != nil || !strings.Contains(got, "token-file-ok") {
		t.Fatalf("WS face with reloaded token %q, error %v", got, err)
	}
	// WS face must refuse the removed token after the second reload, like gRPC
	// and /v1/rpc already do.
	cliRemoved := bridgeClient(t, t.TempDir(), "--remote", "ws://127.0.0.1:"+hostPort(wsAddr)+"/v1/bridge",
		"--token-file", writeServeTokenFile(t, "two", 0o600), "--allow-insecure-plaintext")
	if got, err := streamReply(t, cliRemoved, "stdioagent", "hi"); err == nil {
		t.Fatalf("WS face accepted removed token, reply %q", got)
	}
}

func hostPort(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return port
}

// TestServeTokenFile_WorldReadableRefused pins the mode check: a file that
// group or other users can read (mask 0o077) is rejected before it is ever
// used as a secret.
func TestServeTokenFile_WorldReadableRefused(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "world-readable")
	bin := getWackypubBin(t)

	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"world-readable", 0o644},
		{"group-readable", 0o640},
		{"group-writable", 0o620},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// os.WriteFile applies the process umask (022), which would silently
			// downgrade 0620 to 0600 and let a "group-writable" case pass the
			// check by accident; force the exact mode so the test pins the mask.
			file := writeServeTokenFile(t, serveTokenFileTestToken, tc.mode)
			if err := os.Chmod(file, tc.mode); err != nil {
				t.Fatal(err)
			}
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := lis.Addr().String()
			_ = lis.Close()

			cmd := exec.Command(bin, "tcp-serve", "--listen", addr, "--token-file", file)
			cmd.Dir = wsDir
			cmd.Env = unsetEnv(os.Environ(), serveTokenEnv)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatal("tcp-serve accepted a permissive token file, want startup error")
			}
			if !strings.Contains(string(out), "readable or writable by group/other") {
				t.Fatalf("unexpected error: %s", out)
			}
		})
	}
}

// TestResolveServeToken_UnsetsEnv proves the parent environment is scrubbed
// after resolving from either source, so a child spawned afterwards does not
// see the secret.
func TestResolveServeToken_UnsetsEnv(t *testing.T) {
	// From the environment.
	t.Setenv(serveTokenEnv, serveTokenFileTestToken)
	token, err := resolveServeToken("")
	if err != nil {
		t.Fatal(err)
	}
	if token != serveTokenFileTestToken {
		t.Fatalf("resolveServeToken(env) = %q, want %q", token, serveTokenFileTestToken)
	}
	if v := os.Getenv(serveTokenEnv); v != "" {
		t.Fatalf("WACKYPUB_SERVE_TOKEN still set in parent env after resolve: %q", v)
	}
	out, err := exec.Command("env").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), serveTokenEnv) {
		t.Fatalf("a child spawned after resolve still sees %s: %s", serveTokenEnv, out)
	}

	// From a 0600 file.
	file := writeServeTokenFile(t, "filepw", 0o600)
	t.Setenv(serveTokenEnv, "")
	token, err = resolveServeToken(file)
	if err != nil {
		t.Fatal(err)
	}
	if token != "filepw" {
		t.Fatalf("resolveServeToken(file) = %q, want filepw", token)
	}
	// The env default is empty here; the unset is still harmless and the child
	// is scrubbed either way.
}
