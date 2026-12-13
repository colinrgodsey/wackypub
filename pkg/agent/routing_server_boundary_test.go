package agent

import (
	"os"
	"path/filepath"
	"testing"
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
	_, _, err := dialBridgeConn(nil, t.TempDir(), "bob", RemoteRoute{Command: "true"})
	if err == nil {
		t.Fatal("hop limit must fail fast")
	}
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "7")
	_, _, err = dialBridgeConn(nil, t.TempDir(), "bob", RemoteRoute{Command: "true"})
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
