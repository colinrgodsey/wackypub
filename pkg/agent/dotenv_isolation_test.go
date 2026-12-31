package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const dotenvIsolationTestKey = "WACKYPUB_DOTENV_ISOLATION_TEST_KEY"

func writeDotenvIsolationFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}
}

func setupDotenvIsolationAgent(t *testing.T, wsDir, id, dotenv string) string {
	t.Helper()
	agentDir := filepath.Join(wsDir, id)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("create agent directory: %v", err)
	}
	if dotenv != "" {
		writeDotenvIsolationFile(t, filepath.Join(agentDir, ".env"), dotenv)
	}
	return agentDir
}

func setupDotenvIsolationWorkspace(t *testing.T) string {
	t.Helper()
	wsDir := t.TempDir()
	writeDotenvIsolationFile(t, filepath.Join(wsDir, RootMarkerFile), "")
	return wsDir
}

func TestAgentDotEnvDoesNotMutateProcessEnvironment(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(dotenvIsolationTestKey, "process-value")
	agentA := setupDotenvIsolationAgent(t, wsDir, "agent-a", dotenvIsolationTestKey+"=agent-a-value\n")
	agentB := setupDotenvIsolationAgent(t, wsDir, "agent-b", "")

	valuesA, err := LoadAgentDotEnv(agentA)
	if err != nil {
		t.Fatalf("load agent A dotenv: %v", err)
	}
	if valuesA[dotenvIsolationTestKey] != "agent-a-value" {
		t.Error("agent A dotenv map has the wrong value")
	}
	if got := os.Getenv(dotenvIsolationTestKey); got != "process-value" {
		t.Error("loading agent A changed the shared process environment")
	}

	valuesB, err := LoadAgentDotEnv(agentB)
	if err != nil {
		t.Fatalf("load agent B dotenv: %v", err)
	}
	if _, ok := valuesB[dotenvIsolationTestKey]; ok {
		t.Error("agent B dotenv map contains agent A's key")
	}
	if got := os.Getenv(dotenvIsolationTestKey); got != "process-value" {
		t.Error("loading agent B changed the shared process environment")
	}
}

func TestAgentDotEnvConcurrentLoadsAreIsolated(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(dotenvIsolationTestKey, "process-value")
	agentA := setupDotenvIsolationAgent(t, wsDir, "agent-a", dotenvIsolationTestKey+"=agent-a-value\n")
	agentB := setupDotenvIsolationAgent(t, wsDir, "agent-b", dotenvIsolationTestKey+"=agent-b-value\n")

	type loadResult struct {
		id     string
		values map[string]string
		err    error
	}
	start := make(chan struct{})
	results := make(chan loadResult, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		values, err := LoadAgentDotEnv(agentA)
		results <- loadResult{id: "a", values: values, err: err}
	}()
	go func() {
		defer wg.Done()
		<-start
		values, err := LoadAgentDotEnv(agentB)
		results <- loadResult{id: "b", values: values, err: err}
	}()
	close(start)
	wg.Wait()
	close(results)

	seen := make(map[string]map[string]string, 2)
	for result := range results {
		if result.err != nil {
			t.Errorf("concurrent dotenv load for agent %s failed: %v", result.id, result.err)
			continue
		}
		seen[result.id] = result.values
	}
	if seen["a"][dotenvIsolationTestKey] != "agent-a-value" {
		t.Error("concurrent agent A load returned the wrong value")
	}
	if seen["b"][dotenvIsolationTestKey] != "agent-b-value" {
		t.Error("concurrent agent B load returned the wrong value")
	}
	if got := os.Getenv(dotenvIsolationTestKey); got != "process-value" {
		t.Error("concurrent dotenv loads changed the shared process environment")
	}
}

func TestRuntimeConfigExpansionDoesNotLeakBetweenAgents(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(dotenvIsolationTestKey, "process-runtime-value")
	agentA := setupDotenvIsolationAgent(t, wsDir, "agent-a", dotenvIsolationTestKey+"=agent-runtime-value\n")
	agentB := setupDotenvIsolationAgent(t, wsDir, "agent-b", "")
	const runtimeJSON = `{"provider":"openai","endpoint":"http://127.0.0.1:1","model":"m","apiKey":"${WACKYPUB_DOTENV_ISOLATION_TEST_KEY}"}`
	writeDotenvIsolationFile(t, filepath.Join(agentA, "runtime.json"), runtimeJSON)
	writeDotenvIsolationFile(t, filepath.Join(agentB, "runtime.json"), runtimeJSON)
	overridePath := filepath.Join(wsDir, "override.json")
	writeDotenvIsolationFile(t, overridePath, runtimeJSON)

	cfgA, err := LoadRuntimeConfig(agentA)
	if err != nil {
		t.Fatalf("load runtime config for agent A: %v", err)
	}
	if cfgA.APIKey != "agent-runtime-value" {
		t.Error("agent A runtime expansion has the wrong value")
	}
	cfgB, err := LoadRuntimeConfig(agentB)
	if err != nil {
		t.Fatalf("load runtime config for agent B: %v", err)
	}
	if cfgB.APIKey != "process-runtime-value" {
		t.Error("agent B runtime expansion inherited agent A's value")
	}

	valuesA, err := LoadAgentDotEnv(agentA)
	if err != nil {
		t.Fatalf("load agent A dotenv for runtime file overlay: %v", err)
	}
	overrideA, err := loadRuntimeConfigFileWithOverlays(overridePath, valuesA)
	if err != nil {
		t.Fatalf("load agent A runtime file overlay: %v", err)
	}
	if overrideA.APIKey != "agent-runtime-value" {
		t.Error("agent A runtime file overlay has the wrong value")
	}
	valuesB, err := LoadAgentDotEnv(agentB)
	if err != nil {
		t.Fatalf("load agent B dotenv for runtime file overlay: %v", err)
	}
	overrideB, err := loadRuntimeConfigFileWithOverlays(overridePath, valuesB)
	if err != nil {
		t.Fatalf("load agent B runtime file overlay: %v", err)
	}
	if overrideB.APIKey != "process-runtime-value" {
		t.Error("agent B runtime file overlay inherited agent A's value")
	}
	if got := os.Getenv(dotenvIsolationTestKey); got != "process-runtime-value" {
		t.Error("runtime config loading changed the shared process environment")
	}
}

func TestToolEnvironmentDoesNotLeakBetweenAgents(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(dotenvIsolationTestKey, "process-tool-value")
	agentA := setupDotenvIsolationAgent(t, wsDir, "agent-a", dotenvIsolationTestKey+"=agent-tool-value\n")
	agentB := setupDotenvIsolationAgent(t, wsDir, "agent-b", "")
	script := `#!/bin/sh
printf '%s' "${WACKYPUB_DOTENV_ISOLATION_TEST_KEY-}"
`
	toolPaths := make(map[string]string, 2)
	for id, agentDir := range map[string]string{"a": agentA, "b": agentB} {
		toolsDir := filepath.Join(agentDir, "tools")
		if err := os.MkdirAll(toolsDir, 0755); err != nil {
			t.Fatalf("create tools directory: %v", err)
		}
		toolPath := filepath.Join(toolsDir, "env.sh")
		writeDotenvIsolationFile(t, toolPath, script)
		if err := os.Chmod(toolPath, 0755); err != nil {
			t.Fatalf("make tool executable: %v", err)
		}
		toolPaths[id] = toolPath
	}

	outputA, _, err := executeTool(context.Background(), agentA, "env.sh", toolPaths["a"], ExecToolArgs{}, nil)
	if err != nil {
		t.Fatalf("execute agent A tool: %v", err)
	}
	if !strings.Contains(outputA, "agent-tool-value") {
		t.Error("agent A tool did not receive its dotenv value")
	}
	outputB, _, err := executeTool(context.Background(), agentB, "env.sh", toolPaths["b"], ExecToolArgs{}, nil)
	if err != nil {
		t.Fatalf("execute agent B tool: %v", err)
	}
	if !strings.Contains(outputB, "process-tool-value") || strings.Contains(outputB, "agent-tool-value") {
		t.Error("agent B tool inherited agent A's dotenv value")
	}
}

func TestHookEnvironmentDoesNotLeakBetweenAgents(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(dotenvIsolationTestKey, "process-hook-value")
	t.Setenv(EnvHooks, "1")
	agentA := setupDotenvIsolationAgent(t, wsDir, "agent-a", dotenvIsolationTestKey+"=agent-hook-value\n")
	agentB := setupDotenvIsolationAgent(t, wsDir, "agent-b", "")
	script := `#!/bin/sh
printf '%s' "${WACKYPUB_DOTENV_ISOLATION_TEST_KEY-}" > hook-env.txt
printf '{}\n'
`
	for _, agentDir := range []string{agentA, agentB} {
		hookDir := filepath.Join(agentDir, "hooks", EventOnUserMessage)
		if err := os.MkdirAll(hookDir, 0755); err != nil {
			t.Fatalf("create hook directory: %v", err)
		}
		hookPath := filepath.Join(hookDir, "00-env.sh")
		writeDotenvIsolationFile(t, hookPath, script)
		if err := os.Chmod(hookPath, 0755); err != nil {
			t.Fatalf("make hook executable: %v", err)
		}
	}

	if _, err := LoadAgentDotEnv(agentA); err != nil {
		t.Fatalf("load agent A dotenv before hooks: %v", err)
	}
	if _, err := LoadAgentDotEnv(agentB); err != nil {
		t.Fatalf("load agent B dotenv before hooks: %v", err)
	}
	if _, _, _, err := RunUserMessageHooks(agentA, "agent A"); err != nil {
		t.Fatalf("run agent A hooks: %v", err)
	}
	if _, _, _, err := RunUserMessageHooks(agentB, "agent B"); err != nil {
		t.Fatalf("run agent B hooks: %v", err)
	}
	for id, agentDir := range map[string]string{"a": agentA, "b": agentB} {
		data, err := os.ReadFile(filepath.Join(agentDir, "hook-env.txt"))
		if err != nil {
			t.Fatalf("read agent %s hook environment: %v", id, err)
		}
		expected := "process-hook-value"
		if id == "a" {
			expected = "agent-hook-value"
		}
		if string(data) != expected {
			t.Errorf("agent %s hook environment mismatch", id)
		}
	}
	if got := os.Getenv(dotenvIsolationTestKey); got != "process-hook-value" {
		t.Error("hook loading changed the shared process environment")
	}
}

func TestPreRunCommandHookCannotBeDisabledByToolEnv(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(EnvHooks, "1")
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "")
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("create tools directory: %v", err)
	}
	toolPath := filepath.Join(toolsDir, "guarded.sh")
	toolScript := `#!/bin/sh
printf ran > tool-ran.marker
printf 'tool-ran'
`
	writeDotenvIsolationFile(t, toolPath, toolScript)
	if err := os.Chmod(toolPath, 0755); err != nil {
		t.Fatalf("make tool executable: %v", err)
	}
	hookDir := filepath.Join(agentDir, "hooks", EventPreRunCommand)
	if err := os.MkdirAll(hookDir, 0755); err != nil {
		t.Fatalf("create hook directory: %v", err)
	}
	hookPath := filepath.Join(hookDir, "00-guard.sh")
	hookScript := `#!/bin/sh
printf ran > hook-ran.marker
printf '{"action":{"type":"short_circuit","output":"hook-ran"}}\n'
`
	writeDotenvIsolationFile(t, hookPath, hookScript)
	if err := os.Chmod(hookPath, 0755); err != nil {
		t.Fatalf("make hook executable: %v", err)
	}

	output, _, err := executeTool(context.Background(), agentDir, "guarded.sh", toolPath, ExecToolArgs{Env: map[string]string{EnvHooks: "0"}}, nil)
	if err != nil {
		t.Fatalf("execute guarded tool: %v", err)
	}
	if !strings.Contains(output, "hook-ran") {
		t.Error("tool environment disabled the pre-run-command hook")
	}
	if _, err := os.Stat(filepath.Join(agentDir, "hook-ran.marker")); err != nil {
		t.Error("pre-run-command hook did not run")
	}
	if _, err := os.Stat(filepath.Join(agentDir, "tool-ran.marker")); !os.IsNotExist(err) {
		t.Error("real tool ran despite the hook short circuit")
	}
}

func TestPreRunCommandHookTimeoutCannotBeShortenedByToolEnv(t *testing.T) {
	wsDir := setupDotenvIsolationWorkspace(t)
	t.Setenv(EnvHooks, "1")
	t.Setenv(EnvHookTimeoutSeconds, "10")
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "")
	toolsDir := filepath.Join(agentDir, "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatalf("create tools directory: %v", err)
	}
	toolPath := filepath.Join(toolsDir, "guarded.sh")
	toolScript := `#!/bin/sh
printf ran > tool-ran.marker
printf 'tool-ran'
`
	writeDotenvIsolationFile(t, toolPath, toolScript)
	if err := os.Chmod(toolPath, 0755); err != nil {
		t.Fatalf("make tool executable: %v", err)
	}
	hookDir := filepath.Join(agentDir, "hooks", EventPreRunCommand)
	if err := os.MkdirAll(hookDir, 0755); err != nil {
		t.Fatalf("create hook directory: %v", err)
	}
	hookPath := filepath.Join(hookDir, "00-slow-guard.sh")
	hookScript := `#!/bin/sh
sleep 2
printf '{"action":{"type":"short_circuit","output":"hook-finished"}}\n'
`
	writeDotenvIsolationFile(t, hookPath, hookScript)
	if err := os.Chmod(hookPath, 0755); err != nil {
		t.Fatalf("make hook executable: %v", err)
	}

	output, _, err := executeTool(context.Background(), agentDir, "guarded.sh", toolPath, ExecToolArgs{Env: map[string]string{EnvHookTimeoutSeconds: "1"}}, nil)
	if err != nil {
		t.Fatalf("execute guarded tool: %v", err)
	}
	if !strings.Contains(output, "hook-finished") {
		t.Error("tool environment shortened the pre-run-command hook timeout")
	}
	if _, err := os.Stat(filepath.Join(agentDir, "tool-ran.marker")); !os.IsNotExist(err) {
		t.Error("real tool ran after the hook timeout was bypassed")
	}
}
