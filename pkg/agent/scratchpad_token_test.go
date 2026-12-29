package agent

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCreatedByEmptyDefaultsThenValidates(t *testing.T) {
	dir := t.TempDir()
	e, err := CreateScratchpad(dir, "hello", "", true)
	if err != nil {
		t.Fatalf("empty created_by must default, got %v", err)
	}
	if e.CreatedBy != "create_scratchpad" {
		t.Fatalf("default not applied: %q", e.CreatedBy)
	}
}

func TestCreatedByTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	_, err := CreateScratchpad(dir, "hello", "../escape", true)
	if err == nil || !strings.Contains(err.Error(), "invalid created_by") {
		t.Fatalf("traversal token must be rejected, got %v", err)
	}
	if _, err := CreateScratchpad(dir, "hello", ".", true); err == nil {
		t.Fatal("dot token must be rejected")
	}
	if _, err := CreateScratchpad(dir, "hello", "a/b", true); err == nil {
		t.Fatal("slash token must be rejected")
	}
	_ = filepath.Join(dir, "x")
}
