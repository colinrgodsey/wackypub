package cmd

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

// cleanCmdEnv removes the A2A call-chain metadata from the test process environment so the real
// binary does not reject its own agent target as a cycle.
func cleanCmdEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "AGENT2AGENT=") || strings.HasPrefix(e, "WACKYPUB_CALL_CHAIN=") {
			continue
		}
		env = append(env, e)
	}
	return env
}

// TestScratchpadBinaryRealBinary drives the real wackypub binary: a piped JPEG must become an
// image entry, a text read must refuse it without leaking bytes, and read-data must return it.
func TestScratchpadBinaryRealBinary(t *testing.T) {
	bin := getWackypubBin(t)
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(wsDir, "rusty")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	jpegBytes := buf.Bytes()

	createCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "create")
	createCmd.Dir = wsDir
	createCmd.Env = cleanCmdEnv()
	createCmd.Stdin = bytes.NewReader(jpegBytes)
	if out, err := createCmd.CombinedOutput(); err != nil {
		t.Fatalf("piped JPEG create: %v\n%s", err, out)
	}

	items, _, _, err := adkAgent.ListScratchpads(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("entries = %+v", items)
	}
	it := items[0]
	if !it.IsBinary || it.MIMEType != "image/jpeg" {
		t.Fatalf("piped JPEG entry = %+v, want binary image/jpeg", it)
	}

	readCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "read", it.ID)
	readCmd.Dir = wsDir
	readCmd.Env = cleanCmdEnv()
	readOut, readErr := readCmd.CombinedOutput()
	if readErr == nil {
		t.Fatalf("text read of an image entry succeeded: %s", readOut)
	}
	if !strings.Contains(string(readOut), "cannot be read as text") {
		t.Fatalf("text read error = %s", readOut)
	}
	if bytes.Contains(readOut, jpegBytes) {
		t.Fatal("binary bytes leaked into the text read output")
	}

	dataCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "read-data", it.ID)
	dataCmd.Dir = wsDir
	dataCmd.Env = cleanCmdEnv()
	dataOut, err := dataCmd.Output()
	if err != nil {
		t.Fatalf("read-data: %v", err)
	}
	if !bytes.Equal(dataOut, jpegBytes) {
		t.Fatalf("read-data bytes differ: got %d want %d", len(dataOut), len(jpegBytes))
	}
}

// TestScratchpadWronglyStoredJPEGRealBinary covers entries already stored as .txt: the text read
// must refuse them and read-data must still return the image bytes with the right type.
func TestScratchpadWronglyStoredJPEGRealBinary(t *testing.T) {
	bin := getWackypubBin(t)
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(wsDir, "rusty")
	spDir := filepath.Join(agentDir, adkAgent.ScratchpadDirName)
	if err := os.MkdirAll(spDir, 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	jpegBytes := buf.Bytes()
	if err := os.WriteFile(filepath.Join(spDir, "wrg1-10-cli.txt"), jpegBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	readCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "read", "wrg1")
	readCmd.Dir = wsDir
	readCmd.Env = cleanCmdEnv()
	readOut, readErr := readCmd.CombinedOutput()
	if readErr == nil {
		t.Fatalf("text read of wrongly stored JPEG succeeded: %s", readOut)
	}
	if !strings.Contains(string(readOut), "cannot be read as text") ||
		!strings.Contains(string(readOut), "image/jpeg") {
		t.Fatalf("text read error = %s", readOut)
	}
	if bytes.Contains(readOut, jpegBytes) {
		t.Fatal("binary bytes leaked into the text read output")
	}

	dataCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "read-data", "wrg1")
	dataCmd.Dir = wsDir
	dataCmd.Env = cleanCmdEnv()
	dataOut, err := dataCmd.Output()
	if err != nil {
		t.Fatalf("read-data: %v", err)
	}
	if !bytes.Equal(dataOut, jpegBytes) {
		t.Fatalf("read-data bytes differ: got %d want %d", len(dataOut), len(jpegBytes))
	}
}

// TestScratchpadCreatePlainTextRealBinary guards the text path: ordinary piped text still becomes
// a .txt entry and reads back unchanged.
func TestScratchpadCreatePlainTextRealBinary(t *testing.T) {
	bin := getWackypubBin(t)
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(wsDir, "rusty")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "create")
	createCmd.Dir = wsDir
	createCmd.Env = cleanCmdEnv()
	createCmd.Stdin = strings.NewReader("ordinary piped prose\n")
	if out, err := createCmd.CombinedOutput(); err != nil {
		t.Fatalf("text create: %v\n%s", err, out)
	}
	items, _, _, err := adkAgent.ListScratchpads(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].IsBinary {
		t.Fatalf("text entry = %+v", items)
	}
	readCmd := exec.Command(bin, "agent", "rusty", "scratchpad", "read", items[0].ID)
	readCmd.Dir = wsDir
	readCmd.Env = cleanCmdEnv()
	out, err := readCmd.Output()
	if err != nil {
		t.Fatalf("text read: %v", err)
	}
	if !strings.Contains(string(out), "ordinary piped prose") {
		t.Fatalf("read back %q", out)
	}
}
