package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	"google.golang.org/genai"
)

func newOverflowCLIWorkspace(t *testing.T, endpoint string, contextWindow int) (string, string, string) {
	t.Helper()
	wsDir, agentID := stdioWorkspace(t, "answer")
	agentDir := filepath.Join(wsDir, agentID)
	runtimeCfg := &adkAgent.RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: endpoint, APIKey: "k", ContextWindow: contextWindow}
	data, _ := json.Marshal(runtimeCfg)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agentDir, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	lineFile := filepath.Join(wsDir, "lines.txt")
	script := fmt.Sprintf("#!/bin/sh\necho line >> %s\necho done\n", lineFile)
	if err := os.WriteFile(filepath.Join(agentDir, "tools", "append_line.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wsDir, agentID, agentDir
}

func cliPersisted(role, text string, seq int64) adkAgent.PersistedTurn {
	return adkAgent.PersistedTurn{Content: *genai.NewContentFromText(text, genai.Role(role)), Seq: seq}
}

func runOverflowCLI(t *testing.T, wsDir, agentID string) (string, error) {
	t.Helper()
	bin := getWackypubBin(t)
	cmd := exec.Command(bin, "agent", "generate", agentID)
	cmd.Dir = wsDir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func cliOverflowResponse(w http.ResponseWriter, tokens int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, `{"error":{"code":"exceed_context_size_error","message":"context size exceeded","n_prompt_tokens":%d,"n_ctx":1000}}`, tokens)
}

func TestContextOverflowCLIRealBinaryMidTurn(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch c {
		case 1, 2, 3:
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"run_command","arguments":"{\"command\":\"append_line.sh\",\"args\":[]}"}}]}}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`, c)
		case 4:
			cliOverflowResponse(w, 1500)
		case 5:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli overflow summary"},"finish_reason":"stop"}]}`)
		default:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI overflow recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{cliPersisted("user", "Start task", 1)}); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("generate failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI overflow recovered") {
		t.Fatalf("unexpected output: %s", out)
	}
	data, err := os.ReadFile(filepath.Join(wsDir, "lines.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(strings.TrimSpace(string(data)), "\n") + 1; lines != 3 {
		t.Fatalf("expected exactly 3 lines, got %d", lines)
	}
}

func TestContextOverflowCLIRealBinaryFirstCall(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			cliOverflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- first call summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI first call answered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	const newMessage = "CLI new message word for word"
	turns := []adkAgent.PersistedTurn{
		cliPersisted("user", "old question", 1),
		cliPersisted("model", "old answer", 2),
		cliPersisted("user", newMessage, 3),
	}
	if err := adkAgent.WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("generate failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI first call answered") {
		t.Fatalf("unexpected output: %s", out)
	}
	sessionTurns, err := adkAgent.ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, trn := range sessionTurns {
		if trn.Role == "user" && adkAgent.ContentText(trn) == newMessage {
			found = true
		}
	}
	if !found {
		t.Fatal("new user message was not preserved")
	}
}

func TestContextOverflowCLIRealBinaryPhineas(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			cliOverflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli junk summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI junk recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000000)
	if err := adkAgent.WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	junk := strings.Repeat("j", 311000)
	const prompt = "CLI next prompt after junk"
	turns := []adkAgent.PersistedTurn{
		cliPersisted("user", adkAgent.FormatPersistentMemoryTurn("original memory"), 1),
		cliPersisted("user", junk, 2),
		cliPersisted("user", prompt, 3),
	}
	if err := adkAgent.WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("generate failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI junk recovered") {
		t.Fatalf("unexpected output: %s", out)
	}
	sessionTurns, err := adkAgent.ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var sessionText string
	for _, trn := range sessionTurns {
		sessionText += adkAgent.ContentText(trn)
	}
	if strings.Contains(sessionText, junk) || !strings.Contains(sessionText, "chars cut; full text in scratchpad") || !strings.Contains(sessionText, prompt) {
		t.Fatalf("junk recovery did not preserve and shorten correctly")
	}
}

func TestContextOverflowCLIRealBinaryAlwaysRefuses(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		mu.Unlock()
		cliOverflowResponse(w, 1500)
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	if err := adkAgent.WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{
		cliPersisted("user", "old question", 1),
		cliPersisted("model", "old answer", 2),
		cliPersisted("user", "new prompt", 3),
	}); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(agentDir, adkAgent.SessionFileName)
	memoryPath := filepath.Join(agentDir, "MEMORY.md")
	sessionBefore, _ := os.ReadFile(sessionPath)
	memoryBefore, _ := os.ReadFile(memoryPath)
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err == nil || !strings.Contains(out, "context size exceeded") {
		t.Fatalf("expected provider reason, err=%v out=%s", err, out)
	}
	sessionAfter, _ := os.ReadFile(sessionPath)
	memoryAfter, _ := os.ReadFile(memoryPath)
	if string(sessionBefore) != string(sessionAfter) || string(memoryBefore) != string(memoryAfter) {
		t.Fatal("session or memory changed after failed recovery")
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	if count > 5 {
		t.Fatalf("expected bounded requests, got %d", count)
	}
}

func TestContextOverflowCLIOther400DoesNotCompact(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"code":"invalid_request","message":"bad request"}}`)
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{cliPersisted("user", "Start task", 1)}); err != nil {
		t.Fatal(err)
	}
	_, err := runOverflowCLI(t, wsDir, agentID)
	if err == nil {
		t.Fatal("expected other 400 to fail")
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	if count != 1 {
		t.Fatalf("other 400 triggered compaction; calls=%d", count)
	}
}

func TestContextOverflowCLIRealBinaryCompactionRetry(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	var compactionSizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		callCount++
		c := callCount
		if c == 2 || c == 3 {
			compactionSizes = append(compactionSizes, len(body))
		}
		mu.Unlock()
		switch c {
		case 1:
			cliOverflowResponse(w, 1500)
		case 2:
			cliOverflowResponse(w, 1600)
		case 3:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli smaller seed summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI retry recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 10000)
	turns := []adkAgent.PersistedTurn{
		cliPersisted("user", "old question", 1),
		cliPersisted("model", "old answer", 2),
		cliPersisted("user", "new prompt", 3),
	}
	if err := adkAgent.WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("generate failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI retry recovered") {
		t.Fatalf("unexpected output: %s", out)
	}
	mu.Lock()
	sizes := append([]int(nil), compactionSizes...)
	mu.Unlock()
	if len(sizes) != 2 || sizes[1] >= sizes[0] {
		t.Fatalf("expected smaller retry seed, got %v", sizes)
	}
}

func TestContextOverflowCLIFreshUnansweredOnly(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			cliOverflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli fresh summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI fresh recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000000)
	junk := strings.Repeat("x", 311000)
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{cliPersisted("user", junk, 1)}); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("generate failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI fresh recovered") {
		t.Fatalf("unexpected output: %s", out)
	}
	turns, err := adkAgent.ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var sessionText string
	for _, trn := range turns {
		sessionText += adkAgent.ContentText(trn)
	}
	if strings.Contains(sessionText, junk) || !strings.Contains(sessionText, "chars cut; full text in scratchpad") {
		t.Fatal("fresh unanswered turn was not shortened")
	}
}

func TestContextOverflowCLIStructuredFunctionResponse(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			cliOverflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli structured summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI structured recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000000)
	modelTurn := &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "call1", Name: "run_command", Args: map[string]any{}}}}}
	responseTurn := &genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call1", Name: "run_command", Response: map[string]any{"output": strings.Repeat("x", 311000)}}}}}
	promptTurn := genai.NewContentFromText("next prompt", "user")
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{
		{Content: *modelTurn, Seq: 1},
		{Content: *responseTurn, Seq: 2},
		{Content: *promptTurn, Seq: 3},
	}); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("generate failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI structured recovered") {
		t.Fatalf("unexpected output: %s", out)
	}
	turns, err := adkAgent.ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var found *genai.FunctionResponse
	for _, trn := range turns {
		for _, p := range trn.Parts {
			if p != nil && p.FunctionResponse != nil {
				found = p.FunctionResponse
			}
		}
	}
	if found == nil || found.Name != "run_command" || found.ID != "call1" {
		t.Fatalf("function response name or ID changed: %+v", found)
	}
	if found.Response["scratchpad_id"] == nil || found.Response["cut_chars"] == nil || found.Response["truncated"] == nil {
		t.Fatalf("structured response was not shortened: %+v", found.Response)
	}
}

func TestContextOverflowCLIBudgetStopSyntheticRejected(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if c == 1 {
			cliOverflowResponse(w, 1500)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"[Accumulated tool context reached ~100 tokens (measured by estimate; exceeding 800 budget threshold for 1000 contextWindow) - stopping turn early to allow session compaction.]"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	turns := []adkAgent.PersistedTurn{
		cliPersisted("user", "old question", 1),
		cliPersisted("model", "old answer", 2),
		cliPersisted("user", "new prompt", 3),
	}
	if err := adkAgent.WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}
	if err := adkAgent.WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(agentDir, adkAgent.SessionFileName)
	memoryPath := filepath.Join(agentDir, "MEMORY.md")
	sessionBefore, _ := os.ReadFile(sessionPath)
	memoryBefore, _ := os.ReadFile(memoryPath)
	_, err := runOverflowCLI(t, wsDir, agentID)
	if err == nil {
		t.Fatal("expected budget-stop synthetic summary to be rejected")
	}
	sessionAfter, _ := os.ReadFile(sessionPath)
	memoryAfter, _ := os.ReadFile(memoryPath)
	if string(sessionBefore) != string(sessionAfter) || string(memoryBefore) != string(memoryAfter) {
		t.Fatal("session or memory changed after rejected synthetic summary")
	}
}
