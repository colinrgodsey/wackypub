package agent

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for x := 0; x < 2; x++ {
		for y := 0; y < 2; y++ {
			img.Set(x, y, color.RGBA{R: 0xff, A: 0xff})
		}
	}
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func setupScratchDataAgent(t *testing.T) (*AgentSDK, string) {
	t.Helper()
	tempDir := t.TempDir()
	sdk := NewSDK(tempDir)
	agentID := "data_agent"
	agentDir := sdk.AgentDir(agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, AllowedAgentsFile), []byte(agentID+"\n"), 0644); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	origCwd, _ := os.Getwd()
	if err := os.Chdir(agentDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origCwd) })
	return sdk, agentID
}

// TestGetScratchpadDataBinaryRoundTrip pins the D125 contract: a binary entry created
// over the protocol comes back byte-for-byte with its detected mime type.
func TestGetScratchpadDataBinaryRoundTrip(t *testing.T) {
	sdk, agentID := setupScratchDataAgent(t)
	pngData := testPNG(t)

	createResp, err := sdk.CreateScratchpad(context.Background(), &agentv1.CreateScratchpadRequest{
		AgentId: agentID,
		Data:    pngData,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	entryID := createResp.GetEntry().GetEntryId()

	resp, err := sdk.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: agentID,
		EntryId: entryID,
	})
	if err != nil {
		t.Fatalf("get data: %v", err)
	}
	if !bytes.Equal(resp.GetData(), pngData) {
		t.Fatalf("bytes differ: got %d bytes, want %d", len(resp.GetData()), len(pngData))
	}
	if resp.GetMimeType() != "image/png" {
		t.Errorf("mime = %q, want image/png", resp.GetMimeType())
	}
	if resp.GetSize() != int64(len(pngData)) {
		t.Errorf("size = %d, want %d", resp.GetSize(), len(pngData))
	}
}

func TestGetScratchpadDataOpaqueBlob(t *testing.T) {
	sdk, agentID := setupScratchDataAgent(t)
	blob := make([]byte, 300)
	for i := range blob {
		blob[i] = byte(i * 7)
	}
	createResp, err := sdk.CreateScratchpad(context.Background(), &agentv1.CreateScratchpadRequest{
		AgentId: agentID,
		Data:    blob,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	resp, err := sdk.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: agentID,
		EntryId: createResp.GetEntry().GetEntryId(),
	})
	if err != nil {
		t.Fatalf("get data: %v", err)
	}
	if !bytes.Equal(resp.GetData(), blob) {
		t.Fatal("blob bytes differ")
	}
	if resp.GetMimeType() == "" {
		t.Error("mime type empty for binary entry")
	}
}

func TestGetScratchpadDataTextEntry(t *testing.T) {
	sdk, agentID := setupScratchDataAgent(t)
	text := "line one\nline two\n"
	createResp, err := sdk.CreateScratchpad(context.Background(), &agentv1.CreateScratchpadRequest{
		AgentId: agentID,
		Text:    text,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	resp, err := sdk.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: agentID,
		EntryId: createResp.GetEntry().GetEntryId(),
	})
	if err != nil {
		t.Fatalf("get data: %v", err)
	}
	if string(resp.GetData()) != text {
		t.Fatalf("text bytes = %q, want %q", string(resp.GetData()), text)
	}
	if resp.GetMimeType() != "text/plain" {
		t.Errorf("mime = %q, want text/plain", resp.GetMimeType())
	}
}

func TestGetScratchpadDataMissingEntry(t *testing.T) {
	sdk, agentID := setupScratchDataAgent(t)
	_, err := sdk.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: agentID,
		EntryId: "zzzzzzzz",
	})
	if err == nil {
		t.Fatal("expected error for missing entry")
	}
	if code := status.Code(err); code != codes.NotFound {
		t.Fatalf("status code = %v, want NotFound (%v)", code, err)
	}
}

func TestGetScratchpadDataOverCap(t *testing.T) {
	sdk, agentID := setupScratchDataAgent(t)
	old := MaxScratchpadDataReadBytes
	MaxScratchpadDataReadBytes = 1024
	t.Cleanup(func() { MaxScratchpadDataReadBytes = old })

	big := make([]byte, 4096)
	for i := range big {
		big[i] = 0
	}
	createResp, err := sdk.CreateScratchpad(context.Background(), &agentv1.CreateScratchpadRequest{
		AgentId: agentID,
		Data:    big,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = sdk.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: agentID,
		EntryId: createResp.GetEntry().GetEntryId(),
	})
	if err == nil {
		t.Fatal("expected error for oversized entry")
	}
	if code := status.Code(err); code != codes.ResourceExhausted {
		t.Fatalf("status code = %v, want ResourceExhausted (%v)", code, err)
	}
}

func TestGetScratchpadDataUnauthorized(t *testing.T) {
	tempDir := t.TempDir()
	sdk := NewSDK(tempDir)
	for _, id := range []string{"caller_agent", "target_agent"} {
		if err := os.MkdirAll(filepath.Join(tempDir, id), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", id, err)
		}
		if err := os.WriteFile(filepath.Join(tempDir, id, "AGENTS.md"), []byte("Prompt"), 0644); err != nil {
			t.Fatalf("agents.md %s: %v", id, err)
		}
	}
	// The caller's directory has no WACKYPUB_ALLOWED_AGENTS file: cross-agent
	// reads are refused before any store access.
	origCwd, _ := os.Getwd()
	if err := os.Chdir(filepath.Join(tempDir, "caller_agent")); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origCwd) })

	_, err := sdk.GetScratchpadData(context.Background(), &agentv1.GetScratchpadDataRequest{
		AgentId: "target_agent",
		EntryId: "abcd",
	})
	if err == nil || !strings.Contains(err.Error(), "has no WACKYPUB_ALLOWED_AGENTS allowlist") {
		t.Fatalf("expected the allowlist refusal, got: %v", err)
	}
	// Refused exactly the way GetScratchpad is refused.
	_, err = sdk.GetScratchpad(context.Background(), &agentv1.GetScratchpadRequest{
		AgentId: "target_agent",
		EntryId: "abcd",
	})
	if err == nil || !strings.Contains(err.Error(), "has no WACKYPUB_ALLOWED_AGENTS allowlist") {
		t.Fatalf("expected GetScratchpad to fail with missing allowlist, got: %v", err)
	}
}
