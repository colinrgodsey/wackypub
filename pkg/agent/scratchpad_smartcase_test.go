package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSearchScratchpadSmartCase(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "a")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "Hello world\nsecond line\n"
	ent, err := CreateScratchpad(agentDir, body, "test", true)
	if err != nil {
		t.Fatal(err)
	}
	res, err := SearchScratchpad(agentDir, ent.ID, "hello", nil, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 1 {
		t.Fatalf("lowercase query must match case-insensitively, got %d", res.TotalMatches)
	}
	res, err = SearchScratchpad(agentDir, ent.ID, "Hello", nil, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 1 {
		t.Fatalf("uppercase query must match, got %d", res.TotalMatches)
	}
	res, err = SearchScratchpad(agentDir, ent.ID, "HELLO", nil, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 0 {
		t.Fatalf("uppercase query must be case-sensitive, got %d", res.TotalMatches)
	}
	if res.Note == "" {
		t.Fatal("zero-match result must carry the case-insensitive note")
	}
	f := false
	res, err = SearchScratchpad(agentDir, ent.ID, "HELLO", &f, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 1 {
		t.Fatalf("explicit case_sensitive=false must match, got %d", res.TotalMatches)
	}
}

func TestSearchScratchpadRegexSmartCase(t *testing.T) {
	dir := t.TempDir()
	agentDir := dir + "/a"
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ent, err := CreateScratchpad(agentDir, "hello world\n", "test", true)
	if err != nil {
		t.Fatal(err)
	}
	res, err := SearchScratchpad(agentDir, ent.ID, `\W`, nil, true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 1 {
		t.Fatalf("escape uppercase must not make a regex case-sensitive, got %d", res.TotalMatches)
	}
	res, err = SearchScratchpad(agentDir, ent.ID, `^HELLO`, nil, true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 0 || res.Note == "" {
		t.Fatalf("regex zero match must carry a note, got %d %q", res.TotalMatches, res.Note)
	}
}
