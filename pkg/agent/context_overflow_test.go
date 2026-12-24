package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"google.golang.org/genai"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeOverflowAgent(t *testing.T, endpoint string, contextWindow int) (string, string) {
	t.Helper()
	wsDir := t.TempDir()
	agentID := "overflow-bot"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(filepath.Join(agentDir, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	lineFile := filepath.Join(wsDir, "lines.txt")
	script := fmt.Sprintf("#!/bin/sh\necho line >> %s\necho done\n", lineFile)
	if err := os.WriteFile(filepath.Join(agentDir, "tools", "append_line.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AppendSessionTurn(agentDir, "user", "Start task"); err != nil {
		t.Fatal(err)
	}
	runtimeCfg := &RuntimeConfig{Provider: "openai", Model: "test-model", Endpoint: endpoint, ContextWindow: contextWindow}
	data, _ := json.Marshal(runtimeCfg)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return wsDir, agentID
}

func overflowResponse(w http.ResponseWriter, tokens int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, `{"error":{"code":"exceed_context_size_error","message":"context size exceeded","n_prompt_tokens":%d,"n_ctx":1000}}`, tokens)
}

func TestContextOverflowMidTurnThreeToolCalls(t *testing.T) {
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
			overflowResponse(w, 1500)
		case 5:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- overflow summary"},"finish_reason":"stop"}]}`)
		default:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Task finished after overflow recovery."},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000)
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn: %v", err)
	}
	if !strings.Contains(resp, "Task finished after overflow recovery.") {
		t.Fatalf("unexpected response: %q", resp)
	}
	data, err := os.ReadFile(filepath.Join(wsDir, "lines.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(strings.TrimSpace(string(data)), "\n") + 1; lines != 3 {
		t.Fatalf("expected exactly 3 lines, got %d: %q", lines, data)
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	if count < 6 {
		t.Fatalf("expected model, three tool turns, overflow, compaction and continuation; got %d calls", count)
	}
}

func TestContextOverflowFirstCallKeepsUserMessage(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			overflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- first call summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"answered the new message"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := AppendSessionTurn(agentDir, "model", "old answer"); err != nil {
		t.Fatal(err)
	}
	const newMessage = "new unique message word for word"
	if err := AppendSessionTurn(agentDir, "user", newMessage); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp, "answered the new message") {
		t.Fatalf("unexpected response: %q", resp)
	}
	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, trn := range turns {
		if trn.Role == "user" && ContentText(trn) == newMessage {
			found = true
		}
	}
	if !found {
		t.Fatalf("new user message was not preserved: %+v", turns)
	}
}

func TestContextOverflowPhineasJunkResult(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			overflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- junk summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"recovered junk case"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.WriteFile(filepath.Join(agentDir, SessionFileName), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	junk := strings.Repeat("j", 311000)
	const prompt = "next prompt after junk"
	persisted := []PersistedTurn{
		{Content: *genai.NewContentFromText(FormatPersistentMemoryTurn("original memory"), "user"), Seq: 1},
		{Content: *genai.NewContentFromText(junk, "user"), Seq: 2},
		{Content: *genai.NewContentFromText(prompt, "user"), Seq: 3},
	}
	if err := WritePersistedTurns(agentDir, persisted); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp, "recovered junk case") {
		t.Fatalf("unexpected response: %q", resp)
	}
	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var sessionText string
	for _, trn := range turns {
		sessionText += ContentText(trn)
	}
	if strings.Contains(sessionText, junk) {
		t.Fatal("full junk result remained inline in session")
	}
	if !strings.Contains(sessionText, "chars cut; full text in scratchpad") {
		t.Fatalf("junk result was not shortened with scratchpad reference: %s", sessionText)
	}
	if !strings.Contains(sessionText, prompt) {
		t.Fatal("new prompt was lost")
	}
}

func TestContextOverflowCompactionRetriesSmallerSeed(t *testing.T) {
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
			overflowResponse(w, 1500)
		case 2:
			overflowResponse(w, 1600)
		case 3:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- smaller seed summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"recovered after smaller seed"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 10000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := AppendSessionTurn(agentDir, "model", "old answer"); err != nil {
		t.Fatal(err)
	}
	if err := AppendSessionTurn(agentDir, "user", "new prompt"); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp, "recovered after smaller seed") {
		t.Fatalf("unexpected response: %q", resp)
	}
	mu.Lock()
	sizes := append([]int(nil), compactionSizes...)
	mu.Unlock()
	if len(sizes) != 2 || sizes[1] >= sizes[0] {
		t.Fatalf("expected a smaller compaction retry seed, got %v", sizes)
	}
}

func TestContextOverflowAlwaysRefusesLeavesSessionUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		overflowResponse(w, 1500)
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := WritePersistedTurns(agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("old question", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("old answer", "model"), Seq: 2},
		{Content: *genai.NewContentFromText("new prompt", "user"), Seq: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(agentDir, SessionFileName)
	memoryPath := filepath.Join(agentDir, "MEMORY.md")
	sessionBefore, _ := os.ReadFile(sessionPath)
	memoryBefore, _ := os.ReadFile(memoryPath)
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fa.GenerateTurn(context.Background())
	if err == nil || !strings.Contains(err.Error(), "context size exceeded") {
		t.Fatalf("expected provider reason in error, got %v", err)
	}
	sessionAfter, _ := os.ReadFile(sessionPath)
	memoryAfter, _ := os.ReadFile(memoryPath)
	if string(sessionBefore) != string(sessionAfter) || string(memoryBefore) != string(memoryAfter) {
		t.Fatal("session or memory changed after failed recovery")
	}
}

func TestContextOverflowOther400DoesNotCompact(t *testing.T) {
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
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000)
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fa.GenerateTurn(context.Background()); err == nil {
		t.Fatal("expected other 400 to fail")
	}
	mu.Lock()
	count := callCount
	mu.Unlock()
	if count != 1 {
		t.Fatalf("other 400 triggered compaction; calls=%d", count)
	}
}

func TestContextOverflowFreshUnansweredOnlyRecovers(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			overflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- fresh summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"fresh unanswered recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000000)
	agentDir := filepath.Join(wsDir, agentID)
	junk := strings.Repeat("x", 311000)
	if err := WritePersistedTurns(agentDir, []PersistedTurn{{Content: *genai.NewContentFromText(junk, "user"), Seq: 1}}); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp, "fresh unanswered recovered") {
		t.Fatalf("unexpected response: %q", resp)
	}
	turns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var sessionText string
	for _, trn := range turns {
		sessionText += ContentText(trn)
	}
	if strings.Contains(sessionText, junk) || !strings.Contains(sessionText, "chars cut; full text in scratchpad") {
		t.Fatal("fresh unanswered turn was not shortened with scratchpad reference")
	}
}

func TestContextOverflowStructuredFunctionResponseShortened(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		switch c {
		case 1:
			overflowResponse(w, 1500)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- structured summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"structured result recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000000)
	agentDir := filepath.Join(wsDir, agentID)
	modelTurn := &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "call1", Name: "run_command", Args: map[string]any{}}}}}
	responseTurn := &genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call1", Name: "run_command", Response: map[string]any{"output": strings.Repeat("x", 311000)}}}}}
	promptTurn := genai.NewContentFromText("next prompt", "user")
	if err := WritePersistedTurns(agentDir, []PersistedTurn{
		{Content: *modelTurn, Seq: 1},
		{Content: *responseTurn, Seq: 2},
		{Content: *promptTurn, Seq: 3},
	}); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp, "structured result recovered") {
		t.Fatalf("unexpected response: %q", resp)
	}
	turns, err := ReadSessionTurns(agentDir)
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
	id, _ := found.Response["scratchpad_id"].(string)
	if id == "" || found.Response["cut_chars"] == nil || found.Response["truncated"] == nil {
		t.Fatalf("structured response was not shortened with scratchpad metadata: %+v", found.Response)
	}
	text, err := GetScratchpad(agentDir, id, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, strings.Repeat("x", 1000)) {
		t.Fatal("full structured response was not stored in scratchpad")
	}
}

func TestContextOverflowBudgetStopSyntheticSummaryRejected(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if c == 1 {
			overflowResponse(w, 1500)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"[Accumulated tool context reached ~100 tokens (measured by estimate; exceeding 800 budget threshold for 1000 contextWindow) - stopping turn early to allow session compaction.]"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := WritePersistedTurns(agentDir, []PersistedTurn{
		{Content: *genai.NewContentFromText("old question", "user"), Seq: 1},
		{Content: *genai.NewContentFromText("old answer", "model"), Seq: 2},
		{Content: *genai.NewContentFromText("new prompt", "user"), Seq: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(agentDir, SessionFileName)
	memoryPath := filepath.Join(agentDir, "MEMORY.md")
	sessionBefore, _ := os.ReadFile(sessionPath)
	memoryBefore, _ := os.ReadFile(memoryPath)
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fa.GenerateTurn(context.Background())
	if err == nil {
		t.Fatal("expected budget-stop synthetic summary to be rejected")
	}
	sessionAfter, _ := os.ReadFile(sessionPath)
	memoryAfter, _ := os.ReadFile(memoryPath)
	if string(sessionBefore) != string(sessionAfter) || string(memoryBefore) != string(memoryAfter) {
		t.Fatal("session or memory changed after rejected synthetic summary")
	}
}

func TestCompactionNoticeAccountingOffsetsOneTurnRemoval(t *testing.T) {
	before := []*genai.Content{
		{Role: "user", Parts: []*genai.Part{{Text: "old turn one"}}},
		{Role: "user", Parts: []*genai.Part{{Text: "old turn two"}}},
	}
	after := []*genai.Content{
		{Role: "user", Parts: []*genai.Part{{Text: "<COMPACTION_NOTICE>\nsummary\n</COMPACTION_NOTICE>"}}},
		{Role: "user", Parts: []*genai.Part{{Text: "new turn"}}},
	}
	beforeNotices, beforeNoticeTokens := compactionNoticeAccounting(before, false)
	afterNotices, afterNoticeTokens := compactionNoticeAccounting(after, false)
	usedBefore := int64(EstimateTokens(before, false))
	usedAfter := int64(EstimateTokens(after, false))
	hasReduction := len(after)-afterNotices < len(before)-beforeNotices || usedAfter-afterNoticeTokens < usedBefore-beforeNoticeTokens
	if !hasReduction {
		t.Fatal("compaction notice offset a one-turn removal and hid the reduction")
	}
}
