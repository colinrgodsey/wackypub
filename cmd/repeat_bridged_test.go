package cmd

import (
	"strings"
	"testing"
)

// Repeat detection lives in the native ADK agent's tool callbacks. A bridged
// turn runs in the harness process, never through them, so it must be
// unaffected: a bridged prompt completes normally.
func TestBridgedAgent_RepeatDetectionUnaffected(t *testing.T) {
	wsDir := setupBridgedWS(t, "repeatbridged", "echo")
	out, err := runBinary(t, wsDir, "agent", "repeatbridged", "prompt", "hello")
	if err != nil {
		t.Fatalf("bridged prompt failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "echo: hello") {
		t.Fatalf("bridged reply = %q, want 'echo: hello'", out)
	}
}
