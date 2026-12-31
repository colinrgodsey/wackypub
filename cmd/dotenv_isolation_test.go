package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

const tcpDotenvIsolationKey = "WACKYPUB_DOTENV_LIVE_ISOLATION_TEST_KEY"

func writeTCPDotenvHook(t *testing.T, agentDir string) {
	t.Helper()
	hookDir := filepath.Join(agentDir, "hooks", adkAgent.EventOnUserMessage)
	if err := os.MkdirAll(hookDir, 0755); err != nil {
		t.Fatalf("create hook directory: %v", err)
	}
	script := `#!/bin/sh
printf '%s' "${WACKYPUB_DOTENV_LIVE_ISOLATION_TEST_KEY-}" > hook-env.txt
printf '{}\n'
`
	hookPath := filepath.Join(hookDir, "00-env.sh")
	if err := os.WriteFile(hookPath, []byte(script), 0755); err != nil {
		t.Fatalf("write hook: %v", err)
	}
}

func TestTCPServe_DotEnvIsolationBetweenAgents(t *testing.T) {
	t.Setenv(tcpDotenvIsolationKey, "process-live-value")
	t.Setenv(adkAgent.EnvHooks, "1")
	wsDir, agentA := stdioWorkspace(t, "live isolation")
	agentB := "agentB"
	agentADir := filepath.Join(wsDir, agentA)
	agentBDir := filepath.Join(wsDir, agentB)
	if err := os.MkdirAll(agentBDir, 0755); err != nil {
		t.Fatalf("create agent B directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentBDir, "AGENTS.md"), []byte("agent B"), 0644); err != nil {
		t.Fatalf("write agent B instructions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentBDir, adkAgent.AllowedAgentsFile), []byte(agentB+"\n"), 0644); err != nil {
		t.Fatalf("write agent B allowlist: %v", err)
	}
	const runtimeJSON = `{"provider":"openai","endpoint":"http://127.0.0.1:1","model":"m","apiKey":"k"}`
	if err := os.WriteFile(filepath.Join(agentBDir, "runtime.json"), []byte(runtimeJSON), 0644); err != nil {
		t.Fatalf("write agent B runtime config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentADir, ".env"), []byte(tcpDotenvIsolationKey+"=agent-live-value\n"), 0644); err != nil {
		t.Fatalf("write agent A dotenv: %v", err)
	}
	writeTCPDotenvHook(t, agentADir)
	writeTCPDotenvHook(t, agentBDir)

	client, _, _ := spawnTCPServe(t, wsDir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, id := range []string{agentA, agentB} {
		if _, err := client.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: id, WorkspaceDir: wsDir}); err != nil {
			t.Fatalf("inspect agent %s failed", id)
		}
	}
	for _, id := range []string{agentA, agentB} {
		if _, err := client.AddUserTurn(ctx, &agentv1.AddUserTurnRequest{AgentId: id, WorkspaceDir: wsDir, Message: "hello"}); err != nil {
			t.Fatalf("add user turn for agent %s failed", id)
		}
	}

	expected := map[string]string{agentA: "agent-live-value", agentB: "process-live-value"}
	for id, agentDir := range map[string]string{agentA: agentADir, agentB: agentBDir} {
		data, err := os.ReadFile(filepath.Join(agentDir, "hook-env.txt"))
		if err != nil {
			t.Fatalf("read hook environment for agent %s failed", id)
		}
		if string(data) != expected[id] {
			t.Errorf("agent %s hook environment mismatch", id)
		}
	}
}
