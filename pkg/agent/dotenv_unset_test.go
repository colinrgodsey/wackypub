package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseDotEnvUnsetAndEmptyLastLineWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "A=first\nunset A\nA=\nB=first\nB=second\nunset B\nC=\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write dotenv fixture: %v", err)
	}
	values, err := ParseDotEnv(path)
	if err != nil {
		t.Fatalf("parse dotenv: %v", err)
	}
	if value, ok := values["A"]; !ok || value != "" {
		t.Error("final empty assignment was not preserved")
	}
	if value, ok := values["B"]; !ok || value != dotEnvUnsetValue {
		t.Error("final unset operation was not preserved")
	}
	if value, ok := values["C"]; !ok || value != "" {
		t.Error("empty assignment was confused with unset")
	}
}

func TestDotEnvUnsetOverridesWorkspaceProcessAndCallEnv(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv("DOTENV_TEST_UNSET", "process-value")
	t.Setenv("DOTENV_TEST_EMPTY", "process-empty")
	rootEnv := "DOTENV_TEST_UNSET=workspace-value\nDOTENV_TEST_EMPTY=workspace-empty\n"
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte(rootEnv), 0644); err != nil {
		t.Fatalf("write workspace dotenv: %v", err)
	}
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "unset DOTENV_TEST_UNSET\nDOTENV_TEST_EMPTY=\n")
	values, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		t.Fatalf("load agent dotenv: %v", err)
	}
	if values["DOTENV_TEST_UNSET"] != dotEnvUnsetValue {
		t.Error("agent unset did not override workspace and process values")
	}
	if got := envValueWithOverlays([]map[string]string{values}, "DOTENV_TEST_UNSET"); got != "" {
		t.Error("runtime expansion inherited a value after unset")
	}

	base := []string{"DOTENV_TEST_UNSET=process-value", "DOTENV_TEST_EMPTY=process-empty", "PATH=/process", "HOME=/home"}
	harness := harnessEnvFromBase(base)
	env := childEnv(base, harness, values)
	if _, ok := testEnvValue(env, "DOTENV_TEST_UNSET"); ok {
		t.Error("child environment retained an unset variable")
	}
	if value, ok := testEnvValue(env, "DOTENV_TEST_EMPTY"); !ok || value != "" {
		t.Error("child environment did not preserve an empty variable")
	}
	if value, ok := testEnvValue(env, "PATH"); !ok || value != "/process" {
		t.Error("locked PATH was changed")
	}
	if value, ok := testEnvValue(env, "HOME"); !ok || value != "/home" {
		t.Error("locked HOME was changed")
	}

	env = childEnv(base, harness, values, map[string]string{"DOTENV_TEST_UNSET": "call-value"})
	if value, ok := testEnvValue(env, "DOTENV_TEST_UNSET"); !ok || value != "call-value" {
		t.Error("call environment did not restore the variable after unset")
	}
}

func TestDotEnvLockedNamesCannotBeSetOrUnset(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	lockedValues := map[string]string{
		"PATH": "/process-path", "HOME": "/process-home", "TMPDIR": "/process-tmp", "LANG": "C",
		Agent2AgentEnvVar: "process-agent", CallChainEnvVar: "process-chain",
	}
	for name, value := range lockedValues {
		t.Setenv(name, value)
	}
	rootEnv := "PATH=/workspace-path\nHOME=/workspace-home\nTMPDIR=/workspace-tmp\nLANG=workspace-lang\n" + Agent2AgentEnvVar + "=workspace-agent\n" + CallChainEnvVar + "=workspace-chain\n"
	agentEnv := "unset PATH\nunset HOME\nunset TMPDIR\nunset LANG\nunset " + Agent2AgentEnvVar + "\nunset " + CallChainEnvVar + "\nWACKYPUB_BRIDGE_HOPS=99\n"
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte(rootEnv), 0644); err != nil {
		t.Fatalf("write workspace dotenv: %v", err)
	}
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", agentEnv)
	values, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		t.Fatalf("load agent dotenv: %v", err)
	}
	for name := range lockedValues {
		if _, ok := values[name]; ok {
			t.Errorf("locked name %s was loaded from dotenv", name)
		}
		if got := envValueWithOverlays([]map[string]string{values}, name); got != lockedValues[name] {
			t.Errorf("locked name %s did not use the process value", name)
		}
	}
	env := bridgeEnv(4, values)
	if got := testEnvValueMust(env, "WACKYPUB_BRIDGE_HOPS"); got != "4" {
		t.Error("bridge hop count was controlled by dotenv")
	}
	for name, value := range lockedValues {
		if got := testEnvValueMust(env, name); got != value {
			t.Errorf("bridge changed locked name %s", name)
		}
	}
}

func TestDotEnvUnsetRuntimeExpansion(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv("DOTENV_TEST_RUNTIME", "process-value")
	rootEnv := "DOTENV_TEST_RUNTIME=workspace-value\n"
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte(rootEnv), 0644); err != nil {
		t.Fatalf("write workspace dotenv: %v", err)
	}
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "unset DOTENV_TEST_RUNTIME\n")
	const runtimeJSON = `{"provider":"openai","endpoint":"http://127.0.0.1:1","model":"m","apiKey":"${DOTENV_TEST_RUNTIME}"}`
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(runtimeJSON), 0644); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	cfg, err := LoadRuntimeConfig(agentDir)
	if err != nil {
		t.Fatalf("load runtime config: %v", err)
	}
	if cfg.APIKey != "" {
		t.Error("runtime expansion inherited a value after unset")
	}
}

func TestDotEnvUnsetHooksAndDefaultHooksOn(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv("DOTENV_TEST_HOOK", "process-value")
	t.Setenv("DOTENV_TEST_HOOK_EMPTY", "process-empty")
	t.Setenv(EnvHooks, "0")
	rootEnv := "DOTENV_TEST_HOOK=workspace-value\nDOTENV_TEST_HOOK_EMPTY=workspace-empty\nWACKYPUB_HOOKS=0\n"
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte(rootEnv), 0644); err != nil {
		t.Fatalf("write workspace dotenv: %v", err)
	}
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "unset DOTENV_TEST_HOOK\nDOTENV_TEST_HOOK_EMPTY=\nunset WACKYPUB_HOOKS\n")
	hookDir := filepath.Join(agentDir, "hooks", EventOnUserMessage)
	if err := os.MkdirAll(hookDir, 0755); err != nil {
		t.Fatalf("create hook directory: %v", err)
	}
	hookScript := `#!/bin/sh
if [ "${DOTENV_TEST_HOOK+x}" = x ]; then printf 'present\n' > hook-state.txt; else printf 'missing\n' > hook-state.txt; fi
if [ "${DOTENV_TEST_HOOK_EMPTY+x}" = x ] && [ -z "${DOTENV_TEST_HOOK_EMPTY}" ]; then printf 'empty=present\n' >> hook-state.txt; else printf 'empty=missing\n' >> hook-state.txt; fi
printf '{}\n'
`
	hookPath := filepath.Join(hookDir, "00-state.sh")
	if err := os.WriteFile(hookPath, []byte(hookScript), 0755); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	if _, _, _, err := RunUserMessageHooks(agentDir, "hello"); err != nil {
		t.Fatalf("run hooks: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(agentDir, "hook-state.txt"))
	if err != nil {
		t.Fatalf("read hook state: %v", err)
	}
	if string(data) != "missing\nempty=present\n" {
		t.Error("hook environment did not preserve unset and empty semantics")
	}
}

func TestDotEnvUnsetDoesNotReenterGeminiProcessFallback(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv("GOOGLE_API_KEY", "process-google")
	t.Setenv("GEMINI_API_KEY", "process-gemini")
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "unset GOOGLE_API_KEY\nunset GEMINI_API_KEY\n")
	values, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		t.Fatalf("load agent dotenv: %v", err)
	}
	if got := geminiClientConfig("", values).APIKey; got != "" {
		t.Error("Gemini config inherited a process key after unset")
	}
	if _, err := createGeminiModel(context.Background(), "gemini-test", "", values); err == nil {
		t.Error("Gemini construction fell back to a process key after unset")
	}
}

func testEnvValue(env []string, name string) (string, bool) {
	var value string
	found := false
	for _, entry := range env {
		if envEntryName(entry) == name {
			value = strings.TrimPrefix(entry, name+"=")
			found = true
		}
	}
	return value, found
}

func testEnvValueMust(env []string, name string) string {
	value, _ := testEnvValue(env, name)
	return value
}

func TestBridgeRejectsAgentIDPathBeforeReadingDotEnv(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	if _, _, err := dialBridgeConn(context.Background(), wsDir, "../other", RemoteRoute{Command: "true"}); err == nil {
		t.Error("bridge accepted an agent ID path")
	}
}
