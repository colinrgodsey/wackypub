package agent

import (
	"context"
	"testing"
)

func TestGeminiClientConfigUsesAgentDotEnv(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "process-gemini")
	wsDir := setupDotenvIsolationWorkspace(t)
	agentDir := setupDotenvIsolationAgent(t, wsDir, "agent-a", "GEMINI_API_KEY=agent-gemini\n")
	dotEnv, err := LoadAgentDotEnv(agentDir)
	if err != nil {
		t.Fatalf("load agent dotenv: %v", err)
	}
	clientCfg := geminiClientConfig("", dotEnv)
	if clientCfg.APIKey != "agent-gemini" {
		t.Error("Gemini client did not use the agent's dotenv key")
	}
	if _, err := createGeminiModel(context.Background(), "gemini-test", "", dotEnv); err != nil {
		t.Fatalf("construct Gemini model with agent dotenv: %v", err)
	}
}

func TestGeminiClientConfigDoesNotLeakBetweenAgents(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "process-gemini")
	wsDir := setupDotenvIsolationWorkspace(t)
	agentA := setupDotenvIsolationAgent(t, wsDir, "agent-a", "GEMINI_API_KEY=agent-a-key\n")
	agentB := setupDotenvIsolationAgent(t, wsDir, "agent-b", "")
	valuesA, err := LoadAgentDotEnv(agentA)
	if err != nil {
		t.Fatalf("load agent A dotenv: %v", err)
	}
	valuesB, err := LoadAgentDotEnv(agentB)
	if err != nil {
		t.Fatalf("load agent B dotenv: %v", err)
	}
	cfgA := geminiClientConfig("", valuesA)
	cfgB := geminiClientConfig("", valuesB)
	if cfgA.APIKey != "agent-a-key" {
		t.Error("agent A Gemini config has the wrong key")
	}
	if cfgB.APIKey != "process-gemini" || cfgB.APIKey == "agent-a-key" {
		t.Error("agent B Gemini config inherited agent A's key")
	}
	runtimeCfg := &RuntimeConfig{Provider: "gemini", Model: "gemini-test"}
	if _, err := newModelForRuntime(context.Background(), runtimeCfg, "agent-a", valuesA); err != nil {
		t.Fatalf("construct agent A Gemini model: %v", err)
	}
	if _, err := newModelForRuntime(context.Background(), runtimeCfg, "agent-b", valuesB); err != nil {
		t.Fatalf("construct agent B Gemini model: %v", err)
	}
}

func TestGeminiClientConfigPreservesKeyPrecedence(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	dotEnv := map[string]string{
		"GOOGLE_API_KEY": "agent-google",
		"GEMINI_API_KEY": "agent-gemini",
	}
	clientCfg := geminiClientConfig("", dotEnv)
	if clientCfg.APIKey != "agent-google" {
		t.Error("Gemini client did not preserve GOOGLE_API_KEY precedence")
	}
	clientCfg = geminiClientConfig("runtime-key", dotEnv)
	if clientCfg.APIKey != "runtime-key" {
		t.Error("explicit runtime API key did not take precedence")
	}
}
