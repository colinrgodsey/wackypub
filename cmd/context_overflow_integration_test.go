package cmd

import (
	"bytes"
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

const cliRecordedOverflowBody = `{"error":{"code":400,"message":"request (427784 tokens) exceeds the available context size (400128 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":427784,"n_ctx":400128}}`

func cliOverflowResponse(w http.ResponseWriter, tokens int) {
	_ = tokens
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	io.WriteString(w, cliRecordedOverflowBody)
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
	var reqBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqBodies = append(reqBodies, append([]byte(nil), body...))
		mu.Unlock()
		cliOverflowResponse(w, 1500)
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	if err := adkAgent.WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{
		cliPersisted("user", "old question "+strings.Repeat("alpha ", 100), 1),
		cliPersisted("model", "old answer "+strings.Repeat("beta ", 100), 2),
		cliPersisted("user", "new prompt", 3),
	}); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(agentDir, adkAgent.SessionFileName)
	memoryPath := filepath.Join(agentDir, "MEMORY.md")
	sessionBefore, _ := os.ReadFile(sessionPath)
	memoryBefore, _ := os.ReadFile(memoryPath)
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err == nil || !strings.Contains(out, "exceeds the available context size") {
		t.Fatalf("expected provider reason, err=%v out=%s", err, out)
	}
	sessionAfter, _ := os.ReadFile(sessionPath)
	memoryAfter, _ := os.ReadFile(memoryPath)
	if string(sessionBefore) != string(sessionAfter) || string(memoryBefore) != string(memoryAfter) {
		t.Fatal("session or memory changed after failed recovery")
	}
	mu.Lock()
	bodies := append([][]byte(nil), reqBodies...)
	mu.Unlock()
	if len(bodies) < 2 || len(bodies) > 5 {
		t.Fatalf("expected bounded requests (2..5), got %d", len(bodies))
	}
	// Every compaction retry (bodies[1:]) must strictly shrink and never send [cut].
	for i := 2; i < len(bodies); i++ {
		if len(bodies[i]) >= len(bodies[i-1]) {
			t.Fatalf("always-refuses retry %d did not shrink: %d >= %d", i, len(bodies[i]), len(bodies[i-1]))
		}
	}
	for i := 1; i < len(bodies); i++ {
		if !bytes.Contains(bodies[i], []byte("original memory")) {
			t.Fatalf("always-refuses compaction attempt %d lost persistent memory", i)
		}
		if bytes.Contains(bodies[i], []byte("[cut]")) {
			t.Fatalf("always-refuses compaction attempt %d contained [cut]", i)
		}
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
		io.WriteString(w, `{"message":"template error: weird role"}`)
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 1000)
	if err := adkAgent.WritePersistedTurns(agentDir, []adkAgent.PersistedTurn{cliPersisted("user", "Start task", 1)}); err != nil {
		t.Fatal(err)
	}
	out, err := runOverflowCLI(t, wsDir, agentID)
	if err == nil || !strings.Contains(out, "template error: weird role") {
		t.Fatalf("expected provider reason in other 400 output, err=%v out=%s", err, out)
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
		switch c {
		case 1:
			cliOverflowResponse(w, 0)
		case 2, 3:
			cliOverflowResponse(w, 0)
		case 4:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli smaller seed summary"},"finish_reason":"stop"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI retry recovered"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 10000)
	if err := adkAgent.WriteMemoryFile(agentDir, "original memory"); err != nil {
		t.Fatal(err)
	}
	turns := []adkAgent.PersistedTurn{
		cliPersisted("user", "old question "+strings.Repeat("recognizable question ", 200), 1),
		cliPersisted("model", "old answer "+strings.Repeat("recognizable answer ", 200), 2),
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
		if !bytes.Contains(body, []byte("original memory")) || !bytes.Contains(body, []byte("old question")) {
			t.Fatalf("compaction request %d lost real content", i+1)
		}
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

func TestContextOverflowCLIRealBinary180TurnsMultiPassAndRawScratchpad(t *testing.T) {
	var mu sync.Mutex
	var compactionBodies [][]byte
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		callCount++
		c := callCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if c == 1 {
			cliOverflowResponse(w, 0)
			return
		}
		if bytes.Contains(body, []byte("CLI_FINAL_PROMPT_EXACT")) {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"CLI 180-turn recovery complete"},"finish_reason":"stop"}]}`)
			return
		}
		mu.Lock()
		compactionBodies = append(compactionBodies, append([]byte(nil), body...))
		cc := len(compactionBodies)
		mu.Unlock()
		if cc <= 2 {
			cliOverflowResponse(w, 0)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"- cli multi-pass batch summary"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	wsDir, agentID, agentDir := newOverflowCLIWorkspace(t, srv.URL, 400128)
	const memText = "CLI_PERSISTENT_MEMORY_STAY_INTACT"
	if err := adkAgent.WriteMemoryFile(agentDir, memText); err != nil {
		t.Fatal(err)
	}
	// Seed a scratchpad entry to verify macro text in shortened turns is stored raw, never expanded.
	secretSP, err := adkAgent.CreateScratchpad(agentDir, "DO_NOT_EXPAND_THIS_SECRET", "test", true)
	if err != nil {
		t.Fatal(err)
	}
	macro := fmt.Sprintf(`<SCRATCHPAD_DATA id=%q />`, secretSP.ID)

	var turns []adkAgent.PersistedTurn
	seq := int64(1)
	// Include a large tool call/response pair early in the 180-turn session.
	turns = append(turns,
		adkAgent.PersistedTurn{Content: *genai.NewContentFromText("TURN_000_HEAD "+macro+" "+strings.Repeat("alpha ", 120)+" TURN_000_TAIL", "user"), Seq: seq},
		adkAgent.PersistedTurn{Content: genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "tc1", Name: "run_command", Args: map[string]any{"command": "echo"}}}}}, Seq: seq + 1},
		adkAgent.PersistedTurn{Content: genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "tc1", Name: "run_command", Response: map[string]any{"output": "TOOL_BIG_HEAD " + macro + " " + strings.Repeat("toolout ", 1500) + " TOOL_BIG_TAIL"}}}}}, Seq: seq + 2},
		adkAgent.PersistedTurn{Content: *genai.NewContentFromText("MODEL_001_HEAD "+strings.Repeat("beta ", 80)+" MODEL_001_TAIL", "model"), Seq: seq + 3},
	)
	seq += 4
	for i := 0; i < 87; i++ {
		turns = append(turns,
			cliPersisted("user", fmt.Sprintf("U_%03d_START ", i)+strings.Repeat("msg ", 60)+fmt.Sprintf(" U_%03d_END", i), seq),
			cliPersisted("model", fmt.Sprintf("M_%03d_START ", i)+strings.Repeat("ans ", 60)+fmt.Sprintf(" M_%03d_END", i), seq+1),
		)
		seq += 2
	}
	turns = append(turns, cliPersisted("user", "CLI_FINAL_PROMPT_EXACT", seq))
	if err := adkAgent.WritePersistedTurns(agentDir, turns); err != nil {
		t.Fatal(err)
	}

	out, err := runOverflowCLI(t, wsDir, agentID)
	if err != nil {
		t.Fatalf("CLI 180-turn recovery failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "CLI 180-turn recovery complete") {
		t.Fatalf("unexpected CLI output: %s", out)
	}

	mu.Lock()
	bodies := append([][]byte(nil), compactionBodies...)
	mu.Unlock()
	if len(bodies) < 3 {
		t.Fatalf("expected at least 3 compaction requests (2 refused + 1+ accepted), got %d", len(bodies))
	}
	if len(bodies[1]) >= len(bodies[0]) || len(bodies[2]) >= len(bodies[1]) {
		t.Fatalf("compaction retries did not strictly shrink: %d, %d, %d", len(bodies[0]), len(bodies[1]), len(bodies[2]))
	}
	for i := 0; i < 3; i++ {
		if !bytes.Contains(bodies[i], []byte(memText)) {
			t.Fatalf("compaction attempt %d missing persistent memory", i+1)
		}
		if !bytes.Contains(bodies[i], []byte("TURN_000_HEAD")) {
			t.Fatalf("compaction attempt %d missing recognizable archived turn text", i+1)
		}
		if bytes.Contains(bodies[i], []byte("[cut]")) {
			t.Fatalf("compaction attempt %d contained [cut] stub", i+1)
		}
	}

	// Verify any scratchpad created during overflow recovery stored the macro raw without expansion.
	items, _, _, err := adkAgent.ListScratchpads(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	foundRaw := false
	for _, it := range items {
		if it.CreatedBy != "context-overflow-recovery" {
			continue
		}
		txt, err := adkAgent.GetScratchpad(agentDir, it.ID, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(txt, "DO_NOT_EXPAND_THIS_SECRET") {
			t.Fatalf("overflow recovery scratchpad %s expanded macro instead of storing raw", it.ID)
		}
		if strings.Contains(txt, macro) {
			foundRaw = true
		} else {
			var decoded map[string]any
			if err := json.Unmarshal([]byte(txt), &decoded); err == nil {
				if s, _ := decoded["output"].(string); strings.Contains(s, macro) {
					foundRaw = true
				}
			}
		}
	}
	if !foundRaw {
		t.Fatal("expected at least one context-overflow-recovery scratchpad preserving raw macro text")
	}
}
