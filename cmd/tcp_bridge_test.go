package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	cmd := tcpBridgeCmd
	cmd.Flags().Set("remote", "example.invalid:8423")
	err := runTcpBridge(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "plaintext") {
		t.Fatalf("plaintext to non-loopback must be refused, got %v", err)
	}
	cmd.Flags().Set("allow-insecure-plaintext", "true")
	err = runTcpBridge(cmd, nil)
	if err != nil && strings.Contains(err.Error(), "plaintext") {
		t.Fatalf("flag must lift the refusal, got %v", err)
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

func TestForwardedRPCReachesServerWithEmptyWorkspace(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(srv any, stream grpc.ServerStream) error {
		m, _ := grpc.Method(stream.Context())
		in := &rawMsg{}
		if err := stream.RecvMsg(in); err != nil {
			return err
		}
		got <- m + ":" + string(in.b)
		return stream.SendMsg(&rawMsg{b: []byte("ok")})
	}))
	go func() { _ = srv.Serve(lis) }()
	defer srv.GracefulStop()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	out := &rawMsg{}
	if err := conn.Invoke(context.Background(), "/wackypub.agent.v1.AgentService/ListAgents", &rawMsg{b: []byte("{}")}, out, grpc.ForceCodecV2(bytesCodec{})); err != nil {
		t.Fatal(err)
	}
	if <-got != "/wackypub.agent.v1.AgentService/ListAgents:{}" {
		t.Fatal("payload not forwarded")
	}
	if string(out.b) != "ok" {
		t.Fatal("response not forwarded")
	}
}
