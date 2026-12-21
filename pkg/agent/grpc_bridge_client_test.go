package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// TestBridgeClientGetScratchpadDataOver4MiB reads a payload bigger than
// grpc-go's 4 MiB client receive default through the real bridge client path
// (ResolveAgentClient -> dialBridge -> grpc.NewClient), the path a bridged or
// remote agent's scratchpad read-data must use (D125).
func TestBridgeClientGetScratchpadDataOver4MiB(t *testing.T) {
	wsDir := t.TempDir()
	shim := getShimBin(t)

	manifestContent := fmt.Sprintf("scratchdataagent: %s --behavior=scratchdata\n", shim)
	if err := os.WriteFile(filepath.Join(wsDir, RemoteManifestFile), []byte(manifestContent), 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	sdk := NewSDK(wsDir)
	client, cleanup, err := ResolveAgentClient(context.Background(), sdk, "scratchdataagent")
	if err != nil {
		t.Fatalf("ResolveAgentClient: %v", err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Errorf("cleanup returned error: %v", err)
		}
	}()

	resp, err := client.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: "scratchdataagent",
		EntryId: "abcd",
	})
	if err != nil {
		t.Fatalf("GetScratchpadData via bridge: %v", err)
	}
	const wantSize = 5 << 20
	if resp.GetSize() != wantSize || len(resp.GetData()) != wantSize {
		t.Fatalf("size = %d (len %d), want %d", resp.GetSize(), len(resp.GetData()), wantSize)
	}
	for i, b := range resp.GetData() {
		if b != byte(i%251) {
			t.Fatalf("payload byte mismatch at offset %d", i)
		}
	}
	if resp.GetMimeType() != "application/octet-stream" {
		t.Errorf("mime = %q, want application/octet-stream", resp.GetMimeType())
	}
}
