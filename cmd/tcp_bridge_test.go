package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func TestTokenPrecedenceFileOverEnv(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tok")
	os.WriteFile(f, []byte("filetok\n"), 0o600)
	t.Setenv("WACKYPUB_SERVE_TOKEN", "envtok")
	got, err := tokenFor(f)
	if err != nil || got != "filetok" {
		t.Fatalf("file must win: %q %v", got, err)
	}
	got, err = tokenFor("")
	if err != nil || got != "envtok" {
		t.Fatalf("env must be used when no file: %q %v", got, err)
	}
}

func TestPlaintextRefusalToNonLoopback(t *testing.T) {
	if err := refusePlaintext("example.invalid", false, false); err == nil {
		t.Fatal("plaintext to non-loopback must be refused")
	}
	if err := refusePlaintext("example.invalid", false, true); err != nil {
		t.Fatalf("flag must lift the refusal: %v", err)
	}
	if err := refusePlaintext("127.0.0.1", false, false); err != nil {
		t.Fatalf("loopback must be allowed: %v", err)
	}
	if err := refusePlaintext("example.invalid", true, false); err != nil {
		t.Fatalf("TLS must be allowed: %v", err)
	}
}

func TestLoopbackDetection(t *testing.T) {
	if !isLoopbackHost("127.0.0.1") || !isLoopbackHost("localhost") {
		t.Fatal("loopback hosts must be detected")
	}
	if isLoopbackHost("example.invalid") {
		t.Fatal("non-loopback must not be detected")
	}
}

func TestHopsForwardedFromIncomingMetadata(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("wackypub-bridge-hops", "5"))
	if got := hopsFromContext(ctx); got != "5" {
		t.Fatalf("hop not forwarded: %q", got)
	}
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "2")
	if got := hopsFromContext(context.Background()); got != "2" {
		t.Fatalf("env hop not used: %q", got)
	}
}

// startTCPServe runs tcp-serve on a free loopback port and waits until it accepts connections.
func startTCPServe(t *testing.T, ws string, extra ...string) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	srv := exec.Command(getWackypubBin(t), append([]string{"tcp-serve", "--listen", addr}, extra...)...)
	srv.Dir = ws
	srv.Stderr = os.Stderr
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Process.Kill(); _, _ = srv.Process.Wait() })
	for i := 0; i < 100; i++ {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			return addr
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("tcp-serve did not start on %s", addr)
	return ""
}

// bridgeClient spawns tcp-bridge in dir and returns a client that talks through it.
func bridgeClient(t *testing.T, dir string, args ...string) agentv1.AgentServiceClient {
	t.Helper()
	bridge := exec.Command(getWackypubBin(t), append([]string{"tcp-bridge"}, args...)...)
	bridge.Dir = dir
	bridge.Stderr = os.Stderr
	conn, err := stdio.DialCommand(context.Background(), bridge, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	gconn, err := grpc.NewClient("passthrough:///bridge",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return conn, nil }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gconn.Close() })
	return agentv1.NewAgentServiceClient(gconn)
}

func TestEndToEndBridgeWithDifferentWorkspaces(t *testing.T) {
	served, agentID := stdioWorkspace(t, "bridge-answer")
	client := t.TempDir()
	cli := bridgeClient(t, client, "--remote", startTCPServe(t, served))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Every request names the client's own path, as the CLI does. The server must never see it.
	if _, err := cli.AddUserTurn(ctx, &agentv1.AddUserTurnRequest{AgentId: agentID, Message: "first", WorkspaceDir: client}); err != nil {
		t.Fatalf("AddUserTurn: %v", err)
	}
	stream, err := cli.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: agentID, UserMessage: "hi", WorkspaceDir: client})
	if err != nil {
		t.Fatalf("AddAndGenerateTurnStream: %v", err)
	}
	var text strings.Builder
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		text.WriteString(ev.GetText())
	}
	if !strings.Contains(text.String(), "bridge-answer") {
		t.Fatalf("reply %q does not contain the model's answer", text.String())
	}
	if _, err := os.Stat(filepath.Join(served, agentID, "session.jsonl")); err != nil {
		t.Fatalf("session must be written in the served workspace: %v", err)
	}
	entries, err := os.ReadDir(client)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("client workspace must stay empty, saw %v", entries)
	}
}

func TestEndToEndFingerprintPin(t *testing.T) {
	served, agentID := stdioWorkspace(t, "unused")
	cert := filepath.Join(t.TempDir(), "cert.pem")
	addr := startTCPServe(t, served, "--tls-self-signed", "--tls-cert-out", cert)
	raw, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatal("no PEM block in the server certificate")
	}
	sum := sha256.Sum256(block.Bytes)
	good := hex.EncodeToString(sum[:])
	bad := strings.Repeat("0", len(good))
	for _, tc := range []struct {
		name string
		args []string
		ok   bool
	}{
		{"right fingerprint", []string{"--tls-fingerprint", good}, true},
		{"fingerprint as tcp-serve logs it", []string{"--tls-fingerprint", "sha256:" + good}, true},
		{"wrong fingerprint", []string{"--tls-fingerprint", bad}, false},
		{"CA and right fingerprint", []string{"--tls-ca", cert, "--tls-fingerprint", good}, true},
		{"CA and wrong fingerprint", []string{"--tls-ca", cert, "--tls-fingerprint", bad}, false},
		{"system roots only", []string{"--tls"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := bridgeClient(t, t.TempDir(), append([]string{"--remote", addr}, tc.args...)...)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := cli.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: agentID})
			if (err == nil) != tc.ok {
				t.Fatalf("want success=%v, got error %v", tc.ok, err)
			}
		})
	}
}
