package cmd

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpPathPrefix = "/mcp/"
	mcpExactPath  = "/mcp"
	mcpTokenName  = "mcp"
)

type mcpAudit struct {
	firstArg string
}

type mcpAuditKey struct{}

type mcpMount struct {
	holder *tokensHolder
	inner  *mcp.StreamableHTTPHandler
	logf   func(format string, args ...any)
	runner *mcpCLIRunner
}

func newMCPMount(holder *tokensHolder, workspaceDir string) *mcpMount {
	m := &mcpMount{
		holder: holder,
		logf:   func(format string, args ...any) { fmt.Fprintf(os.Stderr, "tcp-serve: mcp: "+format+"\n", args...) },
	}
	m.runner = newMCPCLIRunner(workspaceDir)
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
		m.audit(r, http.StatusUnauthorized, nil)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	path := r.URL.Path
	if path != mcpExactPath && path != mcpPathPrefix && path != mcpPathPrefix+"_all_" {
		m.audit(r, http.StatusNotFound, nil)
		http.Error(w, "scoped MCP paths are not supported: the agent is part of the command", http.StatusNotFound)
		return
	}

	audit := &mcpAudit{}
	sw := &mcpStatusWriter{ResponseWriter: w}
	ctx := context.WithValue(r.Context(), mcpAuditKey{}, audit)
	m.inner.ServeHTTP(sw, r.WithContext(ctx))
	m.audit(r, sw.statusCode(), audit)
}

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

func (m *mcpMount) mcpToken() (string, bool) {
	for _, t := range m.holder.tokens() {
		if t.Name == mcpTokenName {
			return t.Value, true
		}
	}
	return "", false
}

func (m *mcpMount) audit(r *http.Request, status int, audit *mcpAudit) {
	arg := ""
	if audit != nil {
		arg = audit.firstArg
	}
	m.logf("request method=%s path=%q token=%q arg=%q status=%d", r.Method, r.URL.Path, mcpTokenName, arg, status)
}

func (m *mcpMount) serverForRequest(r *http.Request) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "wackypub", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "wackypub",
		Description: "Run the wackypub CLI in the served workspace. args is an array of CLI arguments; optional stdin or stdin_base64 supplies input. wait_seconds bounds only how long this call waits. A running command returns a run id that can be polled with run.",
	}, m.wackypub)
	return server
}

func (m *mcpMount) Shutdown() { m.runner.Shutdown() }

func (m *mcpMount) redactResult(res *mcp.CallToolResult) {
	if res == nil {
		return
	}
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			text.Text = m.redact(text.Text)
		}
	}
}

func (m *mcpMount) redact(s string) string {
	for _, t := range m.holder.tokens() {
		if t.Value != "" {
			s = strings.ReplaceAll(s, t.Value, "[redacted]")
		}
	}
	return s
}
