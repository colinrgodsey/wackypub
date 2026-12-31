package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestResolvedPathIgnoresTrailingSlashAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	a := resolvedPath(dir + string(filepath.Separator))
	b := resolvedPath(dir)
	if a != b {
		t.Fatalf("trailing slash changed resolution: %q vs %q", a, b)
	}
	if resolvedPath(link) != b {
		t.Fatalf("symlink did not resolve to the served workspace")
	}
}

func TestCheckBoundaryRefusesForeignWorkspaceDir(t *testing.T) {
	served := t.TempDir()
	s := &RoutingServer{sdk: &AgentSDK{WorkspaceDir: served}, Boundary: true}
	if err := s.checkBoundary(""); err != nil {
		t.Fatalf("empty WorkspaceDir must be allowed: %v", err)
	}
	if err := s.checkBoundary(served); err != nil {
		t.Fatalf("own workspace must be allowed: %v", err)
	}
	if err := s.checkBoundary(served + string(filepath.Separator)); err != nil {
		t.Fatalf("own workspace with trailing slash must be allowed: %v", err)
	}
	other := t.TempDir()
	if err := s.checkBoundary(other); err == nil {
		t.Fatal("foreign WorkspaceDir must be refused")
	}
	s.Boundary = false
	if err := s.checkBoundary(other); err != nil {
		t.Fatalf("stdio-serve (Boundary false) must keep passing foreign paths: %v", err)
	}
}

func TestCheckAgentIDRefusesPaths(t *testing.T) {
	if err := checkAgentID("bob"); err != nil {
		t.Fatalf("bare name must pass: %v", err)
	}
	if err := checkAgentID("../bob"); err == nil {
		t.Fatal(".. must be refused")
	}
	if err := checkAgentID("/etc/bob"); err == nil {
		t.Fatal("absolute path must be refused")
	}
}

func TestBridgeHopGuardCapsRecursion(t *testing.T) {
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "8")
	_, cleanup, err := dialBridgeConn(context.TODO(), t.TempDir(), "bob", RemoteRoute{Command: "true"})
	if cleanup != nil {
		t.Cleanup(func() { _ = cleanup() })
	}
	if err == nil {
		t.Fatal("hop limit must fail fast")
	}
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "7")
	_, _, err = dialBridgeConn(context.TODO(), t.TempDir(), "bob", RemoteRoute{Command: "true"})
	if err != nil && err.Error() != "" && contains(err.Error(), "hop limit") {
		t.Fatalf("7 hops must still spawn: %v", err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestBridgeEnvReplacesExistingHopCount(t *testing.T) {
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "3")
	env := bridgeEnv(4)
	n := 0
	for _, e := range env {
		if strings.HasPrefix(e, "WACKYPUB_BRIDGE_HOPS=") {
			n++
			if e != "WACKYPUB_BRIDGE_HOPS=4" {
				t.Fatalf("hop env not replaced: %s", e)
			}
		}
	}
	if n != 1 {
		t.Fatalf("expected exactly one hop env, got %d", n)
	}
}

func TestSpawnedChildPollsForIncrementedHops(t *testing.T) {
	out := filepath.Join(t.TempDir(), "hops.txt")
	script := filepath.Join(t.TempDir(), "probe.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho $WACKYPUB_BRIDGE_HOPS > "+out+"\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "2")
	_, cleanup, _ := dialBridgeConn(context.TODO(), t.TempDir(), "bob", RemoteRoute{Command: script})
	if cleanup != nil {
		t.Cleanup(func() { _ = cleanup() })
	}
	var b []byte
	var err error
	for i := 0; i < 40; i++ {
		b, err = os.ReadFile(out)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("child never wrote its hop count: %v", err)
	}
	if strings.TrimSpace(string(b)) != "3" {
		t.Fatalf("child saw hop %q, want 3", string(b))
	}
}

func TestSelfBridgeChild(t *testing.T) {
	if os.Getenv("WACKYPUB_SELF_BRIDGE") == "" {
		t.Skip("not a bridge child")
	}
	log := os.Getenv("WACKYPUB_SELF_LOG")
	if log != "" {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = f.WriteString(os.Getenv("WACKYPUB_BRIDGE_HOPS") + "\n")
			_ = f.Close()
		}
	}
	_, cleanup, err := dialBridgeConn(context.TODO(), pkgDir(t), "bob", RemoteRoute{Command: selfExe(t), Args: []string{"-test.run=TestSelfBridgeChild"}})
	if cleanup != nil {
		t.Cleanup(func() { _ = cleanup() })
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

func TestNestedSpawnHaltsAtMaxHops(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hops.log")
	t.Setenv("WACKYPUB_SELF_BRIDGE", "1")
	t.Setenv("WACKYPUB_SELF_LOG", log)
	t.Setenv("WACKYPUB_PKG_DIR", pkgDir(t))
	_, cleanup, err := dialBridgeConn(context.TODO(), pkgDir(t), "bob", RemoteRoute{Command: selfExe(t), Args: []string{"-test.run=TestSelfBridgeChild"}})
	if cleanup != nil {
		t.Cleanup(func() { _ = cleanup() })
	}
	if err != nil {
		t.Fatalf("first hop failed: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var lines []string
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(log); err == nil {
			lines = strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) >= MaxBridgeHops {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(lines) != MaxBridgeHops {
		t.Fatalf("chain ran %d hops, want %d: %v", len(lines), MaxBridgeHops, lines)
	}
}

func selfExe(t *testing.T) string {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func pkgDir(t *testing.T) string {
	_, file, _, ok := runtime.Caller(1)
	if !ok {
		t.Fatal("no caller")
	}
	return filepath.Dir(file)
}

func TestBoundaryAcceptsOwnAndEmptyWithNilError(t *testing.T) {
	addr, sdk := startBoundaryServer(t, true)
	for _, ws := range []string{"", sdk.WorkspaceDir} {
		if err := invokePrompt(t, addr, "bob", ws); err != nil {
			t.Fatalf("WorkspaceDir %q must be accepted with no error, got %v", ws, err)
		}
	}
}

func TestSdkForReusesSdkOnTrailingSlash(t *testing.T) {
	ws := t.TempDir()
	s := &RoutingServer{sdk: &AgentSDK{WorkspaceDir: ws}, Boundary: true}
	if s.sdkFor(ws+string(filepath.Separator)) != s.sdk {
		t.Fatal("trailing-slash served path must reuse s.sdk")
	}
	s.Boundary = false
	if s.sdkFor(ws) != s.sdk {
		t.Fatal("exact served path must reuse s.sdk")
	}
}

func TestResolvedPathPreservesNonExistentTail(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "served", "nonexistent")
	if got := resolvedPath(missing); got != missing {
		t.Fatalf("resolvedPath dropped the tail: %q", got)
	}
}

func TestCheckAgentIDInRejectsSymlinkEscape(t *testing.T) {
	served := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(served, "evil")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	s := &RoutingServer{sdk: &AgentSDK{WorkspaceDir: served}, Boundary: true}
	if err := s.checkAgentIDIn("evil"); err == nil {
		t.Fatal("symlink escape must be rejected")
	}
	if err := s.checkAgentIDIn("ok"); err != nil {
		t.Fatalf("in-workspace agent must pass: %v", err)
	}
}

func TestCheckAgentIDRejectsSlashAndDot(t *testing.T) {
	if err := checkAgentID("foo/bar"); err == nil {
		t.Fatal("slash must be rejected")
	}
	if err := checkAgentID("."); err == nil {
		t.Fatal("dot must be rejected")
	}
}

func TestInsideServedRejectsOutsideRuntimePath(t *testing.T) {
	served := t.TempDir()
	s := &RoutingServer{sdk: &AgentSDK{WorkspaceDir: served}, Boundary: true}
	if insideServed(s, filepath.Join(served, "runtime.json")) != true {
		t.Fatal("in-workspace runtime_path must be inside")
	}
	if insideServed(s, "/etc/passwd") != false {
		t.Fatal("outside runtime_path must not be inside")
	}
}
