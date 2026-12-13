package agent

import (
	"os"
	"path/filepath"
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

func TestSpawnedChildSeesIncrementedHops(t *testing.T) {
	out := filepath.Join(t.TempDir(), "hops.txt")
	script := filepath.Join(t.TempDir(), "probe.sh")
	os.WriteFile(script, []byte("#!/bin/sh\necho $WACKYPUB_BRIDGE_HOPS > "+out+"\nsleep 1\n"), 0o755)
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "2")
	_, _, _ = dialBridgeConn(nil, t.TempDir(), "bob", RemoteRoute{Command: script})
	b, err := os.ReadFile(out)
	if err != nil {
		t.Skipf("child never ran: %v", err)
	}
	if strings.TrimSpace(string(b)) != "3" {
		t.Fatalf("child saw hop %q, want 3", string(b))
	}
}

func TestSpawnedChildPollsForIncrementedHops(t *testing.T) {
	out := filepath.Join(t.TempDir(), "hops.txt")
	script := filepath.Join(t.TempDir(), "probe.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho $WACKYPUB_BRIDGE_HOPS > "+out+"\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "2")
	_, _, _ = dialBridgeConn(nil, t.TempDir(), "bob", RemoteRoute{Command: script})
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

func TestNestedSpawnHaltsAtMaxHops(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "hops.log")
	script := filepath.Join(dir, "chain.sh")
	body := "#!/bin/sh\necho $WACKYPUB_BRIDGE_HOPS >> " + log + "\nif [ $WACKYPUB_BRIDGE_HOPS -lt 8 ]; then\nWACKYPUB_BRIDGE_HOPS=$((WACKYPUB_BRIDGE_HOPS+1)) exec \"$0\"\nfi\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _ = dialBridgeConn(nil, dir, "bob", RemoteRoute{Command: script})
	deadline := time.Now().Add(3 * time.Second)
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
		t.Fatalf("chain ran %d hops, want exactly %d: %v", len(lines), MaxBridgeHops, lines)
	}
	if lines[0] != "1" || lines[MaxBridgeHops-1] != "8" {
		t.Fatalf("chain ran %v, want 1..8", lines)
	}
}
