package cmd

import (
	"context"
		"os"
	"path/filepath"
	"strings"
	"testing"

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

