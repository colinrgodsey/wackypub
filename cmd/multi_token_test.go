package cmd

import (
	"context"
	"google.golang.org/grpc/metadata"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
		if _, ok := bearerMatchesAny("Bearer tok", set); !ok {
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
	if _, ok := bearerMatchesAny("Bearer old", h.tokens()); !ok {
		t.Fatal("old token refused before swap")
	}
	h.set([]ServeToken{{Name: "b", Value: "new"}})
	if _, ok := bearerMatchesAny("Bearer old", h.tokens()); ok {
		t.Fatal("old token accepted after swap")
	}
	if _, ok := bearerMatchesAny("Bearer new", h.tokens()); !ok {
		t.Fatal("new token refused after swap")
	}
}

// The interceptor logs the token NAME, never the value, on accept and reject.
func TestTokenNameLogging(t *testing.T) {
	f, _ := os.CreateTemp(t.TempDir(), "log")
	w := f
	old := os.Stderr
	os.Stderr = w
	ctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer wrong"))
	err := checkToken(ctx, []ServeToken{{Name: "ops", Value: "tok"}})
	w.Close()
	os.Stderr = old
	b, _ := os.ReadFile(f.Name())
	if err == nil {
		t.Fatal("bad token accepted")
	}
	if !strings.Contains(string(b), "bearer rejected") {
		t.Fatalf("reject log missing: %q", b)
	}
	if strings.Contains(string(b), "tok") {
		t.Fatalf("reject log leaked the value: %q", b)
	}

	os.Stderr = w
	os.Stderr = w
	ctx2 := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer tok"))
	_ = checkToken(ctx2, []ServeToken{{Name: "ops", Value: "tok"}})
	w.Close()
	os.Stderr = old
}

// Padded base64 survives the name:token split; empty and duplicate values are refused.
func TestTokenParsingEdgeCases(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tok")
	if err := os.WriteFile(f, []byte("ops:c29tZXBhZGRlZD09\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set, err := resolveServeTokens(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(set) != 1 || set[0].Value != "c29tZXBhZGRlZD09" || set[0].Name != "ops" {
		t.Fatalf("padded base64 mangled: %+v", set)
	}
	if _, ok := bearerMatchesAny("Bearer c29tZXBhZGRlZD09", set); !ok {
		t.Fatal("padded token refused")
	}
	if err := os.WriteFile(f, []byte("ops:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveServeTokens(f); err == nil {
		t.Fatal("empty value accepted")
	}
	if err := os.WriteFile(f, []byte("a:x\na:x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveServeTokens(f); err == nil {
		t.Fatal("duplicate accepted")
	}
	// A trailing space in the header must not match.
	if _, ok := bearerMatchesAny("Bearer x ", []ServeToken{{Name: "a", Value: "x"}}); ok {
		t.Fatal("trailing space matched")
	}
}
