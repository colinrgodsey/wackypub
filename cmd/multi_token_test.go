package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBearerMatchesAnySetContents(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tok")
	if err := os.WriteFile(f, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fromFile, err := resolveServeTokens(f)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(serveTokenEnv, "tok")
	fromEnv, err := resolveServeTokens("")
	if err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string][]ServeToken{"file": fromFile, "env": fromEnv} {
		t.Logf("%s set = %+v", name, set)
		if !bearerMatchesAny("Bearer tok", set) {
			t.Errorf("%s set rejects Bearer tok", name)
		}
		for _, tk := range set {
			if tk.Value == "" {
				t.Errorf("%s set has an empty token", name)
			}
		}
	}
}

// SIGHUP swaps the accepted set: old tokens refuse, new ones accept.
func TestTokensHolderSwap(t *testing.T) {
	h := &tokensHolder{tk: []ServeToken{{Name: "a", Value: "old"}}}
	if !bearerMatchesAny("Bearer old", h.tokens()) {
		t.Fatal("old token refused before swap")
	}
	h.set([]ServeToken{{Name: "b", Value: "new"}})
	if bearerMatchesAny("Bearer old", h.tokens()) {
		t.Fatal("old token accepted after swap")
	}
	if !bearerMatchesAny("Bearer new", h.tokens()) {
		t.Fatal("new token refused after swap")
	}
}
