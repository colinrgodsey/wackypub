package agent

import (
	"bytes"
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

const recordedOverflowBody = `{"error":{"code":400,"message":"request (427784 tokens) exceeds the available context size (400128 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":427784,"n_ctx":400128}}`

func overflowResponse(w http.ResponseWriter, tokens int) {
	_ = tokens
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	io.WriteString(w, recordedOverflowBody)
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
	memAfter, err := ReadMemoryFile(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if memAfter != "original memory" {
		t.Fatalf("MEMORY.md was modified when there were no archivable turns: %q", memAfter)
	}
	mu.Lock()
	calls := callCount
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("expected 2 requests (overflow + continuation, no empty compaction call), got %d", calls)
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
	if err == nil || !strings.Contains(err.Error(), "exceeds the available context size") {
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
		io.WriteString(w, `{"message":"template error: weird role"}`)
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000)
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fa.GenerateTurn(context.Background()); err == nil || !strings.Contains(err.Error(), "template error: weird role") {
		t.Fatalf("expected provider reason in other 400 error, got %v", err)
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

func TestContextOverflowRetryCarriesRealContentAndShrinks(t *testing.T) {
	var mu sync.Mutex
	callCount := 0
	var compactionBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		callCount++
		c := callCount
		if c >= 2 && c <= 4 {
			compactionBodies = append(compactionBodies, append([]byte(nil), body...))
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch c {
		case 1:
			overflowResponse(w, 0)
		case 2, 3:
			overflowResponse(w, 0)
		case 4:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- real content summary"},"finish_reason":"stop"}]}`)
		default:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"retry content recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 1000000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	toolResult := &genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call1", Name: "run_command", Response: map[string]any{"output": strings.Repeat("tool-output-", 20000)}}}}}
	turns := []PersistedTurn{
		{Content: *genai.NewContentFromText(FormatPersistentMemoryTurn("original memory"), "user"), Seq: 1},
		{Content: *genai.NewContentFromText("old answer one", "model"), Seq: 2},
		{Content: *toolResult, Seq: 3},
		{Content: *genai.NewContentFromText("turn four "+strings.Repeat("recognizable text ", 5000), "user"), Seq: 4},
		{Content: *genai.NewContentFromText("old answer five", "model"), Seq: 5},
		{Content: *genai.NewContentFromText("new prompt", "user"), Seq: 6},
	}
	if err := WritePersistedTurns(agentDir, turns); err != nil {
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
	if !strings.Contains(resp, "retry content recovered") {
		t.Fatalf("unexpected response: %q", resp)
	}
	mu.Lock()
	bodies := append([][]byte(nil), compactionBodies...)
	mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("expected three compaction requests, got %d", len(bodies))
	}
	for i := 1; i < len(bodies); i++ {
		if len(bodies[i]) >= len(bodies[i-1]) {
			t.Fatalf("retry did not shrink: sizes %d, %d", len(bodies[i-1]), len(bodies[i]))
		}
	}
	for i, body := range bodies {
		if !bytes.Contains(body, []byte("original memory")) || !bytes.Contains(body, []byte("old answer")) && !bytes.Contains(body, []byte("turn four")) {
			t.Fatalf("compaction request %d lost real content: %s", i+1, body)
		}
		if bytes.Contains(body, []byte("[cut]")) {
			t.Fatalf("compaction request %d contains marker-only stubs", i+1)
		}
	}
}

func TestOverflowSeedNoRealContentFailsWithoutTouchingMemory(t *testing.T) {
	dir := t.TempDir()
	memory := genai.NewContentFromText(FormatPersistentMemoryTurn("original memory"), "user")
	large := &genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call1", Name: "run_command", Response: map[string]any{"output": strings.Repeat("x", 311000)}}}}}
	originalMemory := ContentText(memory)
	info := &ContextOverflowInfo{Scratchpads: map[string]string{}}
	_, err := prepareOverflowSeed(dir, []*genai.Content{memory, large}, 1, false, info)
	if err == nil {
		t.Fatal("expected no-real-content seed to fail")
	}
	if ContentText(memory) != originalMemory {
		t.Fatal("persistent memory was modified")
	}
}

func TestContextOverflowMultiplePassesCompactFewerTurns(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, append([]byte(nil), body...))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- pass summary"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	wsDir, agentID := writeOverflowAgent(t, srv.URL, 10000)
	agentDir := filepath.Join(wsDir, agentID)
	if err := WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	var turns []PersistedTurn
	for i := 0; i < 80; i++ {
		role := "user"
		if i%2 == 1 {
			role = "model"
		}
		text := fmt.Sprintf("turn-%d ", i) + strings.Repeat("abcde", 400)
		turns = append(turns, PersistedTurn{Content: *genai.NewContentFromText(text, genai.Role(role)), Seq: int64(i + 1)})
	}
	turns = append(turns, PersistedTurn{Content: *genai.NewContentFromText("new prompt", "user"), Seq: 81})
	if err := WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}
	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	fa.UsageTracker.Overflow = &ContextOverflowInfo{ProviderTokens: 427784, Estimate: 100000, Reason: "overflow", Scratchpads: map[string]string{}}
	_ = fa.compactForContinuation(context.Background(), func(string, error) bool { return true })
	mu.Lock()
	got := append([][]byte(nil), bodies...)
	mu.Unlock()
	if len(got) < 2 {
		t.Fatalf("expected multiple compaction passes, got %d requests", len(got))
	}
	if len(got[1]) >= len(got[0]) {
		t.Fatalf("second pass did not compact fewer turns: sizes %d, %d", len(got[0]), len(got[1]))
	}
}

func TestDetectContextOverflowLlamaCppTypeAndWording(t *testing.T) {
	info, ok := detectContextOverflowRaw([]byte(recordedOverflowBody), http.StatusBadRequest)
	if !ok || info == nil {
		t.Fatalf("expected recorded llama.cpp body to be recognized")
	}
	if info.ProviderTokens != 427784 || info.ProviderContextWindow != 400128 {
		t.Fatalf("unexpected token metadata: prompt=%d ctx=%d", info.ProviderTokens, info.ProviderContextWindow)
	}
	// Type-only match without message wording.
	typeOnly := `{"error":{"code":400,"message":"too big","type":"exceed_context_size_error"}}`
	if _, ok := detectContextOverflowRaw([]byte(typeOnly), http.StatusBadRequest); !ok {
		t.Fatalf("expected type=exceed_context_size_error to match")
	}
	// Wording-only match without type.
	wordingOnly := `{"error":{"code":400,"message":"request exceeds the available context size"}}`
	if _, ok := detectContextOverflowRaw([]byte(wordingOnly), http.StatusBadRequest); !ok {
		t.Fatalf("expected 'exceeds the available context size' wording to match")
	}
	// Non-overflow 400 must not match.
	other := `{"message":"template error: weird role"}`
	if _, ok := detectContextOverflowRaw([]byte(other), http.StatusBadRequest); ok {
		t.Fatalf("unexpectedly matched non-overflow 400")
	}
}

func TestOverflowSeedShortensToolResultsBeforeTextKeepsEndsAndStoresRaw(t *testing.T) {
	dir := t.TempDir()
	// Create a real scratchpad entry that a macro would expand if CreateScratchpad were used.
	secretEntry, err := createScratchpadRaw(dir, "EXPANDED_SECRET_VALUE_MUST_NOT_APPEAR", "test")
	if err != nil {
		t.Fatal(err)
	}
	macro := fmt.Sprintf(`<SCRATCHPAD_DATA id=%q />`, secretEntry.ID)

	memory := genai.NewContentFromText(FormatPersistentMemoryTurn("KEEP_MEMORY_INTACT_VERBATIM"), "user")
	toolPayload := "TOOL_START_MARKER_" + macro + "_" + strings.Repeat("t", 4000) + "_TOOL_END_MARKER"
	textPayload := "TEXT_START_MARKER_" + macro + "_" + strings.Repeat("w", 2000) + "_TEXT_END_MARKER"

	turns := []*genai.Content{
		memory,
		{Role: "user", Parts: []*genai.Part{{Text: textPayload}}},
		{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "run_command", Args: map[string]any{"command": "echo"}}}}},
		{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "run_command", Response: map[string]any{"output": toolPayload}}}}},
	}

	info := &ContextOverflowInfo{Scratchpads: map[string]string{}}
	// Budget small enough to force shortening the 4k tool result, but large enough
	// that the 2k text part does not need shortening yet.
	seed, err := prepareOverflowSeed(dir, turns, 900, false, info)
	if err != nil {
		t.Fatalf("prepareOverflowSeed: %v", err)
	}
	if ContentText(seed[0]) != ContentText(memory) {
		t.Fatalf("persistent memory was modified: got %q", ContentText(seed[0]))
	}
	// Text turn must remain intact while the larger tool result was shortened first.
	if seed[1].Parts[0].Text != textPayload {
		t.Fatalf("expected text turn to stay intact while tool result was shortened first")
	}
	fr := seed[3].Parts[0].FunctionResponse
	trunc, _ := fr.Response["truncated"].(string)
	spID, _ := fr.Response["scratchpad_id"].(string)
	if spID == "" || !strings.Contains(trunc, "TOOL_START_MARKER_") || !strings.Contains(trunc, "_TOOL_END_MARKER") {
		t.Fatalf("tool result did not keep start/end or scratchpad id: %+v", fr.Response)
	}
	rawStored, err := GetScratchpad(dir, spID, nil, nil)
	if err != nil {
		t.Fatalf("GetScratchpad(%s): %v", spID, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(rawStored), &decoded); err != nil {
		t.Fatalf("stored tool response is not valid JSON: %v", err)
	}
	if gotOut, _ := decoded["output"].(string); gotOut != toolPayload {
		t.Fatalf("shortened tool result was not stored raw verbatim: got %q", gotOut)
	}
	if strings.Contains(rawStored, "EXPANDED_SECRET_VALUE_MUST_NOT_APPEAR") {
		t.Fatalf("shortened tool result expanded macro instead of storing raw: %q", rawStored)
	}

	// Now tighten budget further so text is also shortened, keeping its start and end,
	// and verify the text scratchpad is also stored raw without macro expansion.
	info.LastSeedBytes = seedBytes(seed)
	seed2, err := prepareOverflowSeed(dir, turns, 250, false, info)
	if err != nil {
		t.Fatalf("second prepareOverflowSeed: %v", err)
	}
	if seedBytes(seed2) >= info.LastSeedBytes {
		t.Fatalf("second seed did not shrink: %d >= %d", seedBytes(seed2), info.LastSeedBytes)
	}
	if ContentText(seed2[0]) != ContentText(memory) {
		t.Fatalf("persistent memory was modified on tighter budget")
	}
	shortText := seed2[1].Parts[0].Text
	if !strings.HasPrefix(shortText, "TEXT_START_MARKER_") || !strings.HasSuffix(shortText, "_TEXT_END_MARKER") {
		t.Fatalf("shortened text did not preserve start and end: %q", shortText)
	}
	// Ensure no nested cut markers appear even after repeated halving.
	if strings.Count(shortText, "full text in scratchpad") != 1 {
		t.Fatalf("expected exactly one scratchpad cut marker, got %q", shortText)
	}
	// Verify the stored raw text scratchpad preserved the literal macro verbatim.
	foundRawText := false
	for _, id := range info.Scratchpads {
		stored, err := GetScratchpad(dir, id, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stored, "EXPANDED_SECRET_VALUE_MUST_NOT_APPEAR") {
			t.Fatalf("scratchpad %s expanded macro instead of storing raw", id)
		}
		if stored == textPayload {
			foundRawText = true
		}
	}
	if !foundRawText {
		t.Fatal("expected raw text scratchpad matching original textPayload verbatim")
	}
}

func TestSeedHasRealContentRejectsMemoryOnlyAndMarkerOnlySeeds(t *testing.T) {
	memory := genai.NewContentFromText(FormatPersistentMemoryTurn("important memory"), "user")
	if seedHasRealContent([]*genai.Content{memory}) {
		t.Fatal("memory-only seed must not count as real archived content")
	}
	if seedHasRealContent([]*genai.Content{
		memory,
		genai.NewContentFromText("[cut]", "user"),
		genai.NewContentFromText("[cut]", "model"),
	}) {
		t.Fatal("[cut]-only seed must not count as real archived content")
	}
	if seedHasRealContent([]*genai.Content{
		memory,
		genai.NewContentFromText("[...part dropped for compaction seed budget - original part was 5000 chars...]", "user"),
	}) {
		t.Fatal("drop-marker-only seed must not count as real archived content")
	}
	if !seedHasRealContent([]*genai.Content{
		memory,
		genai.NewContentFromText("real start\n...[100 chars cut; full text in scratchpad abcd1234]...\nreal end", "user"),
	}) {
		t.Fatal("shortened text with real start and end must count as real content")
	}
}

func TestContextOverflow180TurnsRefusedCompactionMultiPassRecovery(t *testing.T) {
	var mu sync.Mutex
	var reqBodies [][]byte
	compactionCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqBodies = append(reqBodies, append([]byte(nil), body...))
		idx := len(reqBodies)
		isCompact := bytes.Contains(body, []byte("compaction")) || bytes.Contains(body, []byte("MEMORY")) || bytes.Contains(body, []byte("Consolidate")) || idx > 1
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if idx == 1 {
			overflowResponse(w, 0)
			return
		}
		// Refuse the first two compaction requests if they exceed a tight threshold,
		// forcing retries to shrink with real content and multiple passes.
		if isCompact {
			mu.Lock()
			compactionCalls++
			cc := compactionCalls
			mu.Unlock()
			if cc <= 2 {
				overflowResponse(w, 0)
				return
			}
			if bytes.Contains(body, []byte("FINAL_PROMPT_WORD_FOR_WORD")) {
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"180-turn session recovered cleanly"},"finish_reason":"stop"}]}`)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- archived turn batch summary"},"finish_reason":"stop"}]}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"180-turn session recovered cleanly"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	wsDir, agentID := writeOverflowAgent(t, srv.URL, 400128)
	agentDir := filepath.Join(wsDir, agentID)
	const memText = "SACRED_PERSISTENT_MEMORY_ANCHOR"
	if err := WriteMemoryFile(agentDir, memText); err != nil {
		t.Fatal(err)
	}
	var turns []PersistedTurn
	seq := int64(1)
	for i := 0; i < 89; i++ {
		turns = append(turns,
			PersistedTurn{Content: *genai.NewContentFromText(fmt.Sprintf("USER_TURN_%03d_START ", i)+strings.Repeat("payload ", 80)+fmt.Sprintf(" USER_TURN_%03d_END", i), "user"), Seq: seq},
			PersistedTurn{Content: *genai.NewContentFromText(fmt.Sprintf("MODEL_TURN_%03d_START ", i)+strings.Repeat("reply ", 80)+fmt.Sprintf(" MODEL_TURN_%03d_END", i), "model"), Seq: seq + 1},
		)
		seq += 2
	}
	turns = append(turns, PersistedTurn{Content: *genai.NewContentFromText("FINAL_PROMPT_WORD_FOR_WORD", "user"), Seq: seq})
	if err := WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}

	fa, err := LoadFolderAgent(wsDir, agentID, DefaultMaxToolTurns)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fa.GenerateTurn(context.Background())
	if err != nil {
		t.Fatalf("GenerateTurn failed on 180-turn session: %v", err)
	}
	if !strings.Contains(resp, "180-turn session recovered cleanly") {
		t.Fatalf("unexpected response: %q", resp)
	}

	mu.Lock()
	bodies := append([][]byte(nil), reqBodies...)
	mu.Unlock()
	if len(bodies) < 5 {
		t.Fatalf("expected initial overflow + 3 compaction attempts + continuation, got %d requests", len(bodies))
	}
	// Compaction attempts are bodies[1], bodies[2], bodies[3] — each retry must strictly shrink
	// and carry persistent memory + real archived content, never [cut].
	for i := 2; i <= 3; i++ {
		if len(bodies[i]) >= len(bodies[i-1]) {
			t.Fatalf("compaction retry %d did not shrink: %d >= %d", i, len(bodies[i]), len(bodies[i-1]))
		}
	}
	for i := 1; i <= 3; i++ {
		if !bytes.Contains(bodies[i], []byte(memText)) {
			t.Fatalf("compaction request %d lost persistent memory", i)
		}
		if !bytes.Contains(bodies[i], []byte("USER_TURN_000_START")) {
			t.Fatalf("compaction request %d lost recognizable archived turn text", i)
		}
		if bytes.Contains(bodies[i], []byte("[cut]")) {
			t.Fatalf("compaction request %d contained destructive [cut] marker", i)
		}
	}
	// New prompt survived word-for-word.
	afterTurns, err := ReadSessionTurns(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	foundPrompt := false
	for _, trn := range afterTurns {
		if trn.Role == "user" && ContentText(trn) == "FINAL_PROMPT_WORD_FOR_WORD" {
			foundPrompt = true
		}
	}
	if !foundPrompt {
		t.Fatal("final prompt did not survive word-for-word")
	}
}
