package agent

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testJPEGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCreateScratchpadPipedJPEGBecomesBinaryEntry(t *testing.T) {
	dir := t.TempDir()
	jpegBytes := testJPEGBytes(t)
	entry, err := CreateScratchpad(dir, string(jpegBytes), "test", true)
	if err != nil {
		t.Fatalf("create with piped JPEG: %v", err)
	}
	if !entry.IsBinary {
		t.Fatalf("piped JPEG stored as text, want binary entry: %+v", entry)
	}
	if entry.MIMEType != "image/jpeg" {
		t.Fatalf("mime = %q, want image/jpeg", entry.MIMEType)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ScratchpadDirName, entry.ID+"-*.dat"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one .dat entry, got %v (%v)", matches, err)
	}
	data, mimeType, err := GetScratchpadData(dir, filepath.Base(dir), entry.ID)
	if err != nil {
		t.Fatalf("read-data: %v", err)
	}
	if mimeType != "image/jpeg" || !bytes.Equal(data, jpegBytes) {
		t.Fatalf("read-data mime=%q bytes equal=%v", mimeType, bytes.Equal(data, jpegBytes))
	}
}

func TestWronglyStoredJPEGNeverReturnsAsText(t *testing.T) {
	dir := t.TempDir()
	jpegBytes := testJPEGBytes(t)
	spDir := filepath.Join(dir, ScratchpadDirName)
	if err := os.MkdirAll(spDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate the old bug: a JPEG stored as a .txt text entry.
	path := filepath.Join(spDir, "wrg1-10-cli.txt")
	if err := os.WriteFile(path, jpegBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := GetScratchpad(dir, "wrg1", nil, nil); err == nil ||
		!strings.Contains(err.Error(), "cannot be read as text") ||
		!strings.Contains(err.Error(), "image/jpeg") {
		t.Fatalf("GetScratchpad on wrongly stored JPEG = %v", err)
	}
	if _, err := SearchScratchpad(dir, "wrg1", "jpeg", nil, false, 0); err == nil ||
		!strings.Contains(err.Error(), "cannot be read as text") {
		t.Fatalf("SearchScratchpad on wrongly stored JPEG = %v", err)
	}
	data, mimeType, err := GetScratchpadData(dir, filepath.Base(dir), "wrg1")
	if err != nil {
		t.Fatalf("read-data must still work: %v", err)
	}
	if mimeType != "image/jpeg" || !bytes.Equal(data, jpegBytes) {
		t.Fatalf("read-data mime=%q equal=%v", mimeType, bytes.Equal(data, jpegBytes))
	}
}

func TestWronglyStoredOtherBinaryGivesTypeAndSize(t *testing.T) {
	dir := t.TempDir()
	spDir := filepath.Join(dir, ScratchpadDirName)
	if err := os.MkdirAll(spDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := append([]byte{0x00, 0x01, 0x02, 0x03}, bytes.Repeat([]byte{0xFF, 0xFE, 0x00}, 50)...)
	path := filepath.Join(spDir, "wrg2-10-cli.txt")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := GetScratchpad(dir, "wrg2", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot be read as text") ||
		!strings.Contains(err.Error(), "bytes") {
		t.Fatalf("GetScratchpad on wrongly stored binary = %v", err)
	}
	if _, err := SearchScratchpad(dir, "wrg2", "x", nil, false, 0); err == nil {
		t.Fatal("SearchScratchpad on wrongly stored binary must refuse")
	}
	if _, err := diffScratchpadEntriesInDir(dir, filepath.Base(dir), "wrg2", "wrg2"); err == nil ||
		!strings.Contains(err.Error(), "cannot be read as text") {
		t.Fatalf("diff on wrongly stored binary = %v", err)
	}
}

func TestPlainTextStillStoredAsText(t *testing.T) {
	dir := t.TempDir()
	entry, err := CreateScratchpad(dir, "just ordinary prose with <SCRATCHPAD_DATA id=\"abc12345\" /> inside", "test", true)
	if err != nil {
		t.Fatal(err)
	}
	if entry.IsBinary {
		t.Fatalf("plain text misdetected as binary: %+v", entry)
	}
	out, err := GetScratchpad(dir, entry.ID, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ordinary prose") {
		t.Fatalf("read back %q", out)
	}
}

func TestPNGDetectedAsImageToo(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	entry, err := CreateScratchpad(dir, string(buf.Bytes()), "test", true)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.IsBinary || entry.MIMEType != "image/png" {
		t.Fatalf("png entry = %+v", entry)
	}
}

func TestTextFollowedByJPEGNeverReturnsAsText(t *testing.T) {
	dir := t.TempDir()
	jpegBytes := testJPEGBytes(t)
	spDir := filepath.Join(dir, ScratchpadDirName)
	if err := os.MkdirAll(spDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The worst case for a header-only sniff: ordinary text first, JPEG bytes after it.
	hybrid := append([]byte("ordinary text first, then binary: "), jpegBytes...)
	path := filepath.Join(spDir, "wrg3-10-cli.txt")
	if err := os.WriteFile(path, hybrid, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := GetScratchpad(dir, "wrg3", nil, nil); err == nil ||
		!strings.Contains(err.Error(), "cannot be read as text") {
		t.Fatalf("GetScratchpad on hybrid entry = %v", err)
	}
	if _, err := SearchScratchpad(dir, "wrg3", "ordinary", nil, false, 0); err == nil ||
		!strings.Contains(err.Error(), "cannot be read as text") {
		t.Fatalf("SearchScratchpad on hybrid entry = %v", err)
	}
	if _, err := diffScratchpadEntriesInDir(dir, filepath.Base(dir), "wrg3", "wrg3"); err == nil ||
		!strings.Contains(err.Error(), "cannot be read as text") {
		t.Fatalf("diff on hybrid entry = %v", err)
	}
	// The binary path still returns the raw bytes.
	data, _, err := GetScratchpadData(dir, filepath.Base(dir), "wrg3")
	if err != nil {
		t.Fatalf("read-data on hybrid entry: %v", err)
	}
	if !bytes.Equal(data, hybrid) {
		t.Fatal("read-data bytes differ")
	}
}

func TestDetectBinaryDataScansWholePayload(t *testing.T) {
	if isBinary, _ := DetectBinaryData([]byte("plain text only")); isBinary {
		t.Fatal("plain text misdetected")
	}
	hybrid := append([]byte("text "), 0x00, 0x01, 0x02)
	if isBinary, mime := DetectBinaryData(hybrid); !isBinary || mime != "application/octet-stream" {
		t.Fatalf("hybrid detection = %v %q", isBinary, mime)
	}
}
