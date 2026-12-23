package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
)

func mcpTestWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	for _, id := range []string{"dranbo", "archon"} {
		dir := filepath.Join(ws, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# "+id), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// dranbo holds a live session lock (this test process) -> busy; archon has none -> idle.
	lock := fmt.Sprintf("%d\n", os.Getpid())
	if err := os.WriteFile(filepath.Join(ws, "dranbo", "session.lock"), []byte(lock), 0o600); err != nil {
		t.Fatal(err)
	}
	return ws
}

// mcpLogBuffer is a goroutine-safe log sink: concurrent HTTP handlers audit
// through mount.logf, and a plain bytes.Buffer races under -race.
type mcpLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mcpLogBuffer) logf(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fmt.Fprintf(&b.buf, format+"\n", args...)
}

func (b *mcpLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func mcpTestServer(t *testing.T, tokens []ServeToken) (*mcpMount, *httptest.Server, *mcpLogBuffer) {
	t.Helper()
	sdk := adkAgent.NewSDK(mcpTestWorkspace(t))
	holder := &tokensHolder{tk: tokens}
	mount := newMCPMount(holder, sdk)
	logBuf := &mcpLogBuffer{}
	mount.logf = logBuf.logf
	mux := http.NewServeMux()
	mux.Handle(mcpPathPrefix, mount)
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return mount, srv, logBuf
}

func mcpRPC(t *testing.T, client *http.Client, url, token, method string, params any, id any) (int, http.Header, []byte) {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		body["id"] = id
	}
	if params != nil {
		body["params"] = params
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, respBody
}

// mcpJSON extracts the JSON-RPC payload from either a JSON or an SSE response.
func mcpJSON(t *testing.T, header http.Header, body []byte) []byte {
	t.Helper()
	if strings.Contains(header.Get("Content-Type"), "text/event-stream") {
		for _, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(line, "data:") {
				return []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		t.Fatalf("no data line in SSE body: %s", body)
	}
	return body
}

func mcpInitialize(t *testing.T, client *http.Client, base, scope, token string) http.Header {
	t.Helper()
	status, hdr, body := mcpRPC(t, client, base+mcpPathPrefix+scope, token, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test-client", "version": "0.0.1"},
	}, 1)
	if status != http.StatusOK {
		t.Fatalf("initialize %s: status %d body %s", scope, status, body)
	}
	return hdr
}

func mcpListAgents(t *testing.T, client *http.Client, base, scope, token string) []listAgentsEntry {
	t.Helper()
	status, hdr, body := mcpRPC(t, client, base+mcpPathPrefix+scope, token, "tools/call", map[string]any{
		"name":      "list_agents",
		"arguments": map[string]any{},
	}, 2)
	if status != http.StatusOK {
		t.Fatalf("list_agents %s: status %d body %s", scope, status, body)
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mcpJSON(t, hdr, body), &resp); err != nil {
		t.Fatalf("list_agents %s: unmarshal: %v body %s", scope, err, body)
	}
	if len(resp.Result.Content) != 1 {
		t.Fatalf("list_agents %s: expected one content item, got %d", scope, len(resp.Result.Content))
	}
	var entries []listAgentsEntry
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &entries); err != nil {
		t.Fatalf("list_agents %s: entry unmarshal: %v text %s", scope, err, resp.Result.Content[0].Text)
	}
	return entries
}

var mcpTestTokens = []ServeToken{{Name: "mcp", Value: "mcp-secret"}, {Name: "t1", Value: "other-secret"}}

func TestMCPInitializeAndListAgents(t *testing.T) {
	_, srv, _ := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()
	hdr := mcpInitialize(t, client, srv.URL, "_all_", "mcp-secret")
	if hdr.Get("Mcp-Session-Id") != "" {
		t.Error("stateless mode must not issue a session id")
	}
	entries := mcpListAgents(t, client, srv.URL, "_all_", "mcp-secret")
	if len(entries) != 2 {
		t.Fatalf("expected 2 agents, got %v", entries)
	}
	byName := map[string]bool{}
	for _, e := range entries {
		byName[e.Agent] = e.Busy
	}
	if !byName["dranbo"] {
		t.Errorf("dranbo should be busy (live lock holder), entries %v", entries)
	}
	if byName["archon"] {
		t.Errorf("archon should be idle, entries %v", entries)
	}
}

func TestMCPAuth(t *testing.T) {
	_, srv, _ := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()
	url := srv.URL + mcpPathPrefix + "_all_"
	for _, tc := range []struct{ name, token string }{
		{"wrong token", "wrong-secret"},
		{"missing token", ""},
		{"different valid token", "other-secret"},
	} {
		status, _, body := mcpRPC(t, client, url, tc.token, "initialize", map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "t", "version": "0"},
		}, 1)
		if status != http.StatusUnauthorized {
			t.Errorf("%s: expected 401, got %d body %s", tc.name, status, body)
		}
	}
	// The same other-secret IS valid on the other faces: bearerMatchesAny accepts it.
	if _, ok := bearerMatchesAny("Bearer other-secret", mcpTestTokens); !ok {
		t.Error("other-secret should be a valid serve token globally")
	}
}

func TestMCPScope(t *testing.T) {
	_, srv, _ := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()

	entries := mcpListAgents(t, client, srv.URL, "dranbo", "mcp-secret")
	if len(entries) != 1 || entries[0].Agent != "dranbo" {
		t.Errorf("single scope: expected only dranbo, got %v", entries)
	}

	for _, scope := range []string{"dranbo,archon", "dranbo%2Carchon"} {
		entries := mcpListAgents(t, client, srv.URL, scope, "mcp-secret")
		if len(entries) != 2 {
			t.Errorf("scope %s: expected 2 agents, got %v", scope, entries)
		}
	}

	for _, tc := range []struct {
		scope string
		want  int
	}{
		{"nope", http.StatusNotFound},
		{"", http.StatusBadRequest},
		{"_all_,dranbo", http.StatusBadRequest},
	} {
		status, _, body := mcpRPC(t, client, srv.URL+mcpPathPrefix+tc.scope, "mcp-secret", "initialize", map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "t", "version": "0"},
		}, 1)
		if status != tc.want {
			t.Errorf("scope %q: expected %d, got %d body %s", tc.scope, tc.want, status, body)
		}
	}
}

// In stateless mode there is no session to switch: every request re-resolves
// its scope from its own path, so consecutive calls on different paths each
// see exactly their own agents.
func TestMCPStatelessScopePerRequest(t *testing.T) {
	_, srv, _ := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()

	entries := mcpListAgents(t, client, srv.URL, "dranbo", "mcp-secret")
	if len(entries) != 1 || entries[0].Agent != "dranbo" {
		t.Errorf("dranbo scope: expected only dranbo, got %v", entries)
	}
	entries = mcpListAgents(t, client, srv.URL, "archon", "mcp-secret")
	if len(entries) != 1 || entries[0].Agent != "archon" {
		t.Errorf("archon scope: expected only archon, got %v", entries)
	}
	entries = mcpListAgents(t, client, srv.URL, "_all_", "mcp-secret")
	if len(entries) != 2 {
		t.Errorf("_all_ scope: expected 2 agents, got %v", entries)
	}
}

func TestMCPNoTokenLineFailClosed(t *testing.T) {
	_, srv, _ := mcpTestServer(t, []ServeToken{{Name: "t1", Value: "other-secret"}})
	client := srv.Client()
	status, _, _ := mcpRPC(t, client, srv.URL+mcpPathPrefix+"_all_", "other-secret", "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "t", "version": "0"},
	}, 1)
	if status != http.StatusUnauthorized {
		t.Errorf("no mcp line: expected 401, got %d", status)
	}
	// The rest of the mux still serves.
	resp, err := client.Get(srv.URL + "/other")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("other route: expected 200, got %d", resp.StatusCode)
	}
}

func TestMCPHotReload(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "tokens")
	writeTokens := func(content string) {
		t.Helper()
		if err := os.WriteFile(tokenFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTokens("mcp:mcp-secret\nt1:other-secret\n")
	tokens, err := resolveServeTokens(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	sdk := adkAgent.NewSDK(mcpTestWorkspace(t))
	holder := &tokensHolder{tk: tokens}
	mount := newMCPMount(holder, sdk)
	mux := http.NewServeMux()
	mux.Handle(mcpPathPrefix, mount)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := srv.Client()

	mcpInitialize(t, client, srv.URL, "_all_", "mcp-secret")

	// Remove the mcp line and reload: the mount goes to 401.
	writeTokens("t1:other-secret\n")
	if err := reloadTokens(holder, tokenFile); err != nil {
		t.Fatal(err)
	}
	status, _, _ := mcpRPC(t, client, srv.URL+mcpPathPrefix+"_all_", "mcp-secret", "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "t", "version": "0"},
	}, 1)
	if status != http.StatusUnauthorized {
		t.Errorf("after removing mcp line: expected 401, got %d", status)
	}

	// Add a new mcp line and reload: the new value works, the old one does not.
	writeTokens("mcp:new-secret\nt1:other-secret\n")
	if err := reloadTokens(holder, tokenFile); err != nil {
		t.Fatal(err)
	}
	status, _, _ = mcpRPC(t, client, srv.URL+mcpPathPrefix+"_all_", "mcp-secret", "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "t", "version": "0"},
	}, 1)
	if status != http.StatusUnauthorized {
		t.Errorf("old token after rotation: expected 401, got %d", status)
	}
	mcpInitialize(t, client, srv.URL, "_all_", "new-secret")
}

func TestMCPOriginLoggedTokensNever(t *testing.T) {
	_, srv, logBuf := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()

	req, err := http.NewRequest(http.MethodPost, srv.URL+mcpPathPrefix+"_all_", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer mcp-secret")
	req.Header.Set("Origin", "https://claude.example")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// A refused request with a wrong token is logged too - without the token.
	status, _, _ := mcpRPC(t, client, srv.URL+mcpPathPrefix+"_all_", "wrong-secret", "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "t", "version": "0"},
	}, 1)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", status)
	}

	log := logBuf.String()
	if !strings.Contains(log, "https://claude.example") {
		t.Errorf("origin not logged; log: %s", log)
	}
	if !strings.Contains(log, "status=200") || !strings.Contains(log, "status=401") {
		t.Errorf("audit log must record real statuses; log: %s", log)
	}
	for _, secret := range []string{"mcp-secret", "wrong-secret", "other-secret"} {
		if strings.Contains(log, secret) {
			t.Errorf("token %q leaked into log: %s", secret, log)
		}
	}
}

func TestMCPFlagOffNoRoute(t *testing.T) {
	holder := &tokensHolder{tk: mcpTestTokens}
	l, err := listenWS("127.0.0.1:0", holder, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// No mount registered: /mcp/... is simply not routed.
	resp, err := http.Get("http://" + l.Addr().String() + mcpPathPrefix + "_all_")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("flag off: expected 404 (no route), got %d", resp.StatusCode)
	}

	// With the mount registered, the same path is routed (and refuses without a token).
	l2, err := listenWS("127.0.0.1:0", holder, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	sdk := adkAgent.NewSDK(mcpTestWorkspace(t))
	l2.mount(mcpPathPrefix, newMCPMount(holder, sdk))
	resp2, err := http.Get("http://" + l2.Addr().String() + mcpPathPrefix + "_all_")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Errorf("flag on, no token: expected 401, got %d", resp2.StatusCode)
	}
}

// Concurrent clients must never be refused at random: stateless mode keeps no
// session state that could race a new arrival.
func TestMCPConcurrentClients(t *testing.T) {
	_, srv, _ := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			scope := "_all_"
			if i%2 == 0 {
				scope = "dranbo"
			}
			url := srv.URL + mcpPathPrefix + scope
			body := map[string]any{"jsonrpc": "2.0", "id": i, "method": "initialize", "params": map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "t", "version": "0"},
			}}
			raw, _ := json.Marshal(body)
			req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer mcp-secret")
			resp, err := client.Do(req)
			if err != nil {
				errs <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("worker %d initialize: status %d", i, resp.StatusCode)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Stateless mode serves POST only: no client can open a long-lived GET stream
// that would block server shutdown.
func TestMCPStatelessRefusesGET(t *testing.T) {
	_, srv, _ := mcpTestServer(t, mcpTestTokens)
	req, err := http.NewRequest(http.MethodGet, srv.URL+mcpPathPrefix+"_all_", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer mcp-secret")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET with valid token: expected 405, got %d", resp.StatusCode)
	}
}

// An encoded newline in the path must not forge log lines: the audit log
// quotes the decoded path, so the whole request stays on one line.
func TestMCPLogPathIsQuoted(t *testing.T) {
	_, srv, logBuf := mcpTestServer(t, mcpTestTokens)
	client := srv.Client()
	status, _, _ := mcpRPC(t, client, srv.URL+mcpPathPrefix+"x%0Atcp-serve:%20mcp:%20FORGED", "", "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "t", "version": "0"},
	}, 1)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", status)
	}
	log := logBuf.String()
	if strings.Contains(log, "\ntcp-serve: mcp: FORGED") {
		t.Errorf("forged log line injected; log: %q", log)
	}
	if !strings.Contains(log, `path="/mcp/x\ntcp-serve: mcp: FORGED"`) {
		t.Errorf("path was not quoted; log: %q", log)
	}
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if len(lines) != 1 {
		t.Errorf("expected exactly one log line, got %d: %q", len(lines), log)
	}
}

// An empty workspace yields an empty JSON array, not null.
func TestMCPListAgentsEmptyIsArray(t *testing.T) {
	sdk := adkAgent.NewSDK(t.TempDir()) // no agent dirs at all
	holder := &tokensHolder{tk: mcpTestTokens}
	mount := newMCPMount(holder, sdk)
	mux := http.NewServeMux()
	mux.Handle(mcpPathPrefix, mount)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := srv.Client()
	mcpInitialize(t, client, srv.URL, "_all_", "mcp-secret")
	status, hdr, body := mcpRPC(t, client, srv.URL+mcpPathPrefix+"_all_", "mcp-secret", "tools/call", map[string]any{
		"name":      "list_agents",
		"arguments": map[string]any{},
	}, 2)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d body %s", status, body)
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mcpJSON(t, hdr, body), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(resp.Result.Content))
	}
	if resp.Result.Content[0].Text != "[]" {
		t.Errorf("expected [] for an empty workspace, got %q", resp.Result.Content[0].Text)
	}
}
