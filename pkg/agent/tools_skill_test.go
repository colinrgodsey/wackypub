package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSkillLabelSanitisesSpacesAndBrackets(t *testing.T) {
	got := skillLabel("my skill", "a(1).png")
	want := "skill_my_skill_a_1_.png"
	if got != want {
		t.Fatalf("skillLabel = %q, want %q", got, want)
	}
	if !validToken(got) {
		t.Fatalf("sanitised label %q rejected by validToken", got)
	}
}

func TestCreateBinaryScratchpadAcceptsSanitisedSkillLabel(t *testing.T) {
	dir := t.TempDir()
	label := skillLabel("my skill", "a(1).png")
	entry, err := CreateBinaryScratchpad(dir, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, label, "image/png")
	if err != nil {
		t.Fatalf("CreateBinaryScratchpad: %v", err)
	}
	if entry.ID == "" {
		t.Fatal("no entry id")
	}
	if _, err := os.Stat(filepath.Join(dir, "scratchpad")); err != nil {
		t.Fatalf("scratchpad dir: %v", err)
	}
}
