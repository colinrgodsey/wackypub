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

// mcpSessionHeader is the streamable-HTTP session header the go-sdk uses.
const mcpSessionHeader = "Mcp-Session-Id"

type mcpScope struct {
	all       bool
	agents    []string // sorted agent ids when !all
	canonical string   // session-binding key: "_all_" or sorted, comma-joined ids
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

	mu           sync.Mutex
	sessionScope map[string]string // session id -> canonical scope it was opened on
}

func newMCPMount(holder *tokensHolder, sdk *adkAgent.AgentSDK) *mcpMount {
	m := &mcpMount{
		holder:       holder,
		sdk:          sdk,
		logf:         func(format string, args ...any) { fmt.Fprintf(os.Stderr, "tcp-serve: mcp: "+format+"\n", args...) },
		sessionScope: map[string]string{},
	}
	// DNS-rebinding protection stays off: the bearer token is the gate (the other
	// faces have no Host check either), and a loopback listener behind a tunnel
	// sees the public Host header, which this protection would refuse.
	m.inner = mcp.NewStreamableHTTPHandler(m.serverForRequest, &mcp.StreamableHTTPOptions{
		DisableLocalhostProtection: true,
	})
	return m
}

func (m *mcpMount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, has := m.mcpToken()
	if !has || !bearerMatches(r.Header.Get("Authorization"), token) {
		m.audit(r, "unauthorized")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	valid, err := m.validAgents(r.Context())
	if err != nil {
		m.audit(r, "error")
		http.Error(w, "list agents: "+err.Error(), http.StatusInternalServerError)
		return
	}
	scope, err := parseMCPScope(r.URL.Path, valid)
	if err != nil {
		var herr *mcpHTTPError
		if errors.As(err, &herr) {
			m.audit(r, "scope-refused")
			http.Error(w, herr.msg, herr.status)
			return
		}
		m.audit(r, "error")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	sessionID := r.Header.Get(mcpSessionHeader)
	if sessionID != "" {
		m.mu.Lock()
		bound, ok := m.sessionScope[sessionID]
		m.mu.Unlock()
		if !ok || bound != scope.canonical {
			m.audit(r, "session-scope-mismatch")
			http.Error(w, "session is bound to a different scope", http.StatusNotFound)
			return
		}
	}

	ctx := context.WithValue(r.Context(), mcpScopeKey{}, scope)
	m.inner.ServeHTTP(w, r.WithContext(ctx))

	if sessionID == "" {
		if id := w.Header().Get(mcpSessionHeader); id != "" {
			m.mu.Lock()
			m.sessionScope[id] = scope.canonical
			m.mu.Unlock()
		}
	} else if r.Method == http.MethodDelete {
		m.mu.Lock()
		delete(m.sessionScope, sessionID)
		m.mu.Unlock()
	}
	m.audit(r, "ok")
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

// audit logs method, path, Origin and result. It never sees or logs the
// Authorization header, so tokens cannot leak into the log.
func (m *mcpMount) audit(r *http.Request, result string) {
	m.logf("request method=%s path=%s origin=%q result=%s", r.Method, r.URL.Path, r.Header.Get("Origin"), result)
}

func (m *mcpMount) validAgents(ctx context.Context) ([]string, error) {
	res, err := m.sdk.ListAgents(ctx, &agentv1.ListAgentsRequest{})
	if err != nil {
		return nil, err
	}
	return res.AgentIds, nil
}

// serverForRequest is the go-sdk's per-session server factory. The wrapper has
// already validated the scope and stored it on the request context.
func (m *mcpMount) serverForRequest(r *http.Request) *mcp.Server {
	scope, _ := r.Context().Value(mcpScopeKey{}).(mcpScope)
	server := mcp.NewServer(&mcp.Implementation{Name: "wackypub", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_agents",
		Description: "List the agents in this endpoint's path scope with their busy state (a live session-lock holder means a turn is in flight).",
	}, m.listAgents(scope))
	return server
}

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
		var entries []listAgentsEntry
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
		return mcpScope{all: true, canonical: "_all_"}, nil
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
	return mcpScope{agents: parts, canonical: strings.Join(parts, ",")}, nil
}
