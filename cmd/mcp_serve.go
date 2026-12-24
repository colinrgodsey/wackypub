package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpPathPrefix is the subtree the MCP mount lives under on the ws listener's mux.
const mcpPathPrefix = "/mcp/"

// mcpTokenName is the token-file line name that authorizes the MCP mount. The
// mount fails closed without it: every request gets 401 while the rest of the
// server keeps serving.
const mcpTokenName = "mcp"

type mcpScope struct {
	all    bool
	agents []string // sorted agent ids when !all
}

type mcpHTTPError struct {
	status int
	msg    string
}

func (e *mcpHTTPError) Error() string { return e.msg }

// mcpMount serves MCP streamable HTTP under /mcp/<scope>. Auth is against the
// single "mcp" token line only; every other serve token is refused here even
// though the other faces accept it. The Origin is logged, never the token.
type mcpMount struct {
	holder *tokensHolder
	sdk    *adkAgent.AgentSDK
	inner  *mcp.StreamableHTTPHandler
	logf   func(format string, args ...any)
	runner *mcpRunner

	cursorMu sync.Mutex
	cursors  map[string]int64 // last seq seen per agent, for delta reads

	waitMu    sync.Mutex
	waitReads int // ReadSession calls made by waitForChange (test observability)
}

func newMCPMount(holder *tokensHolder, sdk *adkAgent.AgentSDK) *mcpMount {
	logf := func(format string, args ...any) { fmt.Fprintf(os.Stderr, "tcp-serve: mcp: "+format+"\n", args...) }
	m := &mcpMount{
		holder:  holder,
		sdk:     sdk,
		logf:    logf,
		cursors: map[string]int64{},
	}
	m.runner = newMCPRunner(sdk, logf)
	// DNS-rebinding protection stays off: the bearer token is the gate (the other
	// faces have no Host check either), and a loopback listener behind a tunnel
	// sees the public Host header, which this protection would refuse.
	//
	// Stateless mode is deliberate: each request gets a temporary session that is
	// closed when the request completes. Stateful sessions let an open client
	// stream block server shutdown, race new clients into random refusals, and
	// are never released. With no sessions there is also nothing to bind a scope
	// to - the path scope is re-resolved on every request.
	m.inner = mcp.NewStreamableHTTPHandler(m.serverForRequest, &mcp.StreamableHTTPOptions{
		DisableLocalhostProtection: true,
		Stateless:                  true,
		MaxRequestBodyBytes:        mcpMaxRequestBodyBytes,
	})
	return m
}

func (m *mcpMount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, has := m.mcpToken()
	if !has || !bearerMatches(r.Header.Get("Authorization"), token) {
		m.audit(r, http.StatusUnauthorized)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	valid, err := m.validAgents(r.Context())
	if err != nil {
		m.audit(r, http.StatusInternalServerError)
		http.Error(w, "list agents: "+err.Error(), http.StatusInternalServerError)
		return
	}
	scope, err := parseMCPScope(r.URL.Path, valid)
	if err != nil {
		var herr *mcpHTTPError
		if errors.As(err, &herr) {
			m.audit(r, herr.status)
			http.Error(w, herr.msg, herr.status)
			return
		}
		m.audit(r, http.StatusInternalServerError)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	sw := &mcpStatusWriter{ResponseWriter: w}
	ctx := context.WithValue(r.Context(), mcpScopeKey{}, scope)
	m.inner.ServeHTTP(sw, r.WithContext(ctx))
	m.audit(r, sw.statusCode())
}

// mcpStatusWriter captures the response status so the audit log records what
// the go-sdk actually answered, not an assumed success. Unwrap and Flush keep
// the optional interfaces the streamable handler relies on.
type mcpStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *mcpStatusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *mcpStatusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *mcpStatusWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *mcpStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mcpStatusWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

type mcpScopeKey struct{}

func (m *mcpMount) mcpToken() (string, bool) {
	for _, t := range m.holder.tokens() {
		if t.Name == mcpTokenName {
			return t.Value, true
		}
	}
	return "", false
}

// audit logs method, path, Origin and HTTP status. It never sees or logs the
// Authorization header, so tokens cannot leak into the log.
func (m *mcpMount) audit(r *http.Request, status int) {
	m.logf("request method=%s path=%q origin=%q status=%d", r.Method, r.URL.Path, r.Header.Get("Origin"), status)
}

func (m *mcpMount) validAgents(ctx context.Context) ([]string, error) {
	res, err := m.sdk.ListAgents(ctx, &agentv1.ListAgentsRequest{})
	if err != nil {
		return nil, err
	}
	return res.AgentIds, nil
}

// serverForRequest is the go-sdk's per-request server factory (stateless
// mode). The wrapper has already validated the scope and stored it on the
// request context.
func (m *mcpMount) serverForRequest(r *http.Request) *mcp.Server {
	scope, _ := r.Context().Value(mcpScopeKey{}).(mcpScope)
	valid, err := m.validAgents(r.Context())
	if err != nil {
		return nil
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "wackypub", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_agents",
		Description: "List the agents in this endpoint's path scope with their busy state (a live session-lock holder means a turn is in flight).",
	}, m.listAgents(scope))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "send_message",
		Description: "Send a message to an agent and return at once with the current last seq and the message state (queued; it becomes started once the turn lands). The turn runs in the background. Then call read_session with after_seq set to the returned seq and wait_seconds set, repeatedly, until the reply appears.",
	}, m.sendMessage(scope, valid))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "read_session",
		Description: "Read an agent's session turns as readable parts. With no arguments, return the most recent turns that fit (omitted reports how many earlier turns were left out); last_turns bounds the count; after_seq pages forward via next_after_seq; turn_seq plus offset pages within one turn's text (next). With wait_seconds set (max 45), wait with until=idle (default: the agent is idle and the sent message has finished or failed) or until=turn (a new turn lands). Reports the agent's busy state and the state of messages sent through MCP.",
	}, m.readSession(scope, valid))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "cancel_turn",
		Description: "Cancel the agent's in-flight turn.",
	}, m.cancelTurn(scope, valid))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "read_scratchpad",
		Description: "Read a scratchpad entry in the endpoint's path scope. Text is returned as text capped at 32 KiB per call with offset pagination, even for one very long line. Images return MCP image content scaled to at most 1568 px and about 700 KB, with original type and size. Other binary entries return only type and size.",
	}, m.readScratchpad(scope, valid))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "search_scratchpad",
		Description: "Search a scratchpad entry in the endpoint's path scope using the CLI matching rules. Output is capped and truncated is set when matches were cut.",
	}, m.searchScratchpad(scope, valid))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_scratchpad",
		Description: "Create a scratchpad entry in the endpoint's path scope. Exactly one of text or image_base64 is required. Text is stored verbatim without macro expansion. Images are verified from their bytes and limited to the 10 MB media cap. Returns id, type and size.",
	}, m.createScratchpad(scope, valid))

	return server
}

// Shutdown drains the runner on SIGTERM: in-flight turns finish, queued
// messages are dropped and logged, and waiting read_session calls return at
// once. Called by tcp-serve alongside the other listeners' drains.
func (m *mcpMount) Shutdown() { m.runner.Shutdown() }

type listAgentsArgs struct{}

type listAgentsEntry struct {
	Agent string `json:"agent"`
	Busy  bool   `json:"busy"`
}

func (m *mcpMount) listAgents(scope mcpScope) func(context.Context, *mcp.CallToolRequest, listAgentsArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args listAgentsArgs) (*mcp.CallToolResult, any, error) {
		agents, err := m.sdk.ListAgents(ctx, &agentv1.ListAgentsRequest{})
		if err != nil {
			return nil, nil, err
		}
		locks, err := m.sdk.InspectAgentLocks(ctx, &agentv1.InspectAgentLocksRequest{})
		if err != nil {
			return nil, nil, err
		}
		busy := map[string]bool{}
		for _, o := range locks.Observations {
			busy[o.AgentId] = o.LockExists && o.HolderPidValid && o.HolderAlive
		}
		entries := []listAgentsEntry{}
		for _, id := range agents.AgentIds {
			if !scope.all && !slices.Contains(scope.agents, id) {
				continue
			}
			entries = append(entries, listAgentsEntry{Agent: id, Busy: busy[id]})
		}
		slices.SortFunc(entries, func(a, b listAgentsEntry) int { return strings.Compare(a.Agent, b.Agent) })
		body, err := json.Marshal(entries)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}, nil, nil
	}
}

// parseMCPScope decodes the scope from the request path. r.URL.Path is already
// percent-decoded, so both a raw comma and %2C split the same way.
func parseMCPScope(path string, valid []string) (mcpScope, error) {
	rest := strings.TrimPrefix(path, mcpPathPrefix)
	if rest == "" || rest == path {
		return mcpScope{}, &mcpHTTPError{status: http.StatusBadRequest, msg: "scope required: /mcp/_all_, /mcp/<agent>, or /mcp/<a>,<b>"}
	}
	var parts []string
	for _, p := range strings.Split(rest, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			return mcpScope{}, &mcpHTTPError{status: http.StatusBadRequest, msg: "empty agent in scope"}
		}
		parts = append(parts, p)
	}
	if len(parts) == 1 && parts[0] == "_all_" {
		return mcpScope{all: true}, nil
	}
	for _, p := range parts {
		if p == "_all_" {
			return mcpScope{}, &mcpHTTPError{status: http.StatusBadRequest, msg: "_all_ is reserved and cannot be mixed with agent ids"}
		}
		if !slices.Contains(valid, p) {
			return mcpScope{}, &mcpHTTPError{status: http.StatusNotFound, msg: fmt.Sprintf("unknown agent %q", p)}
		}
	}
	slices.Sort(parts)
	return mcpScope{agents: parts}, nil
}
