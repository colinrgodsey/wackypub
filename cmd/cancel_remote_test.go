package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

// TestAgentCancelCmd_BridgedAgentRoutesThroughManifest proves the CLI cancel
// for a REMOTE_MANIFEST-routed agent goes through the bridge's CancelTurn RPC
// instead of only checking the local in-process registry / session.lock.
// The shim replies to CancelTurn with success; cancel must succeed, which a
// local-only attempted cancel would never do (no local session.lock, no
// in-process turn).
func TestAgentCancelCmd_BridgedAgentRoutesThroughManifest(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RootMarkerFile), nil, 0644); err != nil {
		t.Fatalf("write workspace marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.AllowedAgentsFile), []byte("remoteagent\n"), 0644); err != nil {
		t.Fatalf("write allowlist: %v", err)
	}

	shim := getShim(t)
	manifestContent := fmt.Sprintf("remoteagent: %s --behavior=echo\n", shim)
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RemoteManifestFile), []byte(manifestContent), 0644); err != nil {
		t.Fatalf("write REMOTE_MANIFEST: %v", err)
	}

	RootCmd.SetArgs([]string{"--ws", wsDir, "agent", "remoteagent", "cancel"})
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("cancel through bridged route failed: %v", err)
	}
}

// TestAgentCancelCmd_NativeAgentStillUsesLocalPath reproduces the pre-change
// behaviour for a native (non-bridged) agent: cancel with no in-flight turn is
// a "no in-flight turn" error, not an attempt to dial a bridge.
func TestAgentCancelCmd_NativeAgentStillUsesLocalPath(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, adkAgent.RootMarkerFile), nil, 0644); err != nil {
		t.Fatalf("write workspace marker: %v", err)
	}
	agentDir := filepath.Join(wsDir, "nativeagent")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("create agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("native"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, adkAgent.AllowedAgentsFile), []byte("nativeagent\n"), 0644); err != nil {
		t.Fatalf("write allowlist: %v", err)
	}
	t.Chdir(agentDir)

	RootCmd.SetArgs([]string{"--ws", wsDir, "agent", "nativeagent", "cancel"})
	err := RootCmd.Execute()
	if err == nil {
		t.Fatal("native cancel with no turn running returned nil, want the no-in-flight-turn error")
	}
	if !strings.Contains(err.Error(), `no in-flight turn for agent "nativeagent"`) {
		t.Fatalf("error = %v, want the local no-in-flight-turn error (native path preserved)", err)
	}
}

var bridgedCancelOnce sync.Once
