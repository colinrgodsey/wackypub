package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Read caps for read_session: the turn payload is hard-capped at 32 KiB and
// each turn's content_json is shortened at 8 KiB, so a chat client never
// receives a multi-megabyte session dump. maxWaitSeconds bounds how long a
// read_session wait may sleep before the client polls again.
const (
	mcpReadSessionCap = 32 << 10
	mcpTurnTextCap    = 8 << 10
	mcpMaxWaitSeconds = 45
	mcpPollInterval   = 50 * time.Millisecond
)

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// resolveMCPAgent applies the scope rules for agent arguments: a single-agent
// scope (including a single-element list) takes no argument; a multi-agent
// scope requires one that is inside the scope.
func resolveMCPAgent(scope mcpScope, valid []string, arg *string) (string, error) {
	if !scope.all && len(scope.agents) == 1 {
		if arg != nil && *arg != "" && *arg != scope.agents[0] {
			return "", fmt.Errorf("agent %q is not in this endpoint's scope (%s)", *arg, scope.agents[0])
		}
		return scope.agents[0], nil
	}
	if arg == nil || *arg == "" {
		return "", fmt.Errorf("agent argument is required for this scope (%s)", scopeLabel(scope, valid))
	}
	if scope.all {
		if !slices.Contains(valid, *arg) {
			return "", fmt.Errorf("unknown agent %q", *arg)
		}
		return *arg, nil
	}
	if !slices.Contains(scope.agents, *arg) {
		return "", fmt.Errorf("agent %q is not in this endpoint's scope (%s)", *arg, strings.Join(scope.agents, ", "))
	}
	return *arg, nil
}

func scopeLabel(scope mcpScope, valid []string) string {
	if scope.all {
		return "_all_"
	}
	return strings.Join(scope.agents, ", ")
}

// lastSeq returns the agent's current last seq, reading only the delta since
// the mount's per-agent cursor and advancing it.
func (m *mcpMount) lastSeq(ctx context.Context, agentID string) (int64, error) {
	m.cursorMu.Lock()
	cursor := m.cursors[agentID]
	m.cursorMu.Unlock()
	res, err := m.sdk.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: cursor})
	if err != nil {
		return 0, err
	}
	if len(res.Turns) == 0 {
		return cursor, nil
	}
	last := res.Turns[len(res.Turns)-1].GetSeq()
	m.cursorMu.Lock()
	if last > m.cursors[agentID] {
		m.cursors[agentID] = last
	}
	m.cursorMu.Unlock()
	return last, nil
}

func (m *mcpMount) noteSeq(agentID string, seq int64) {
	m.cursorMu.Lock()
	if seq > m.cursors[agentID] {
		m.cursors[agentID] = seq
	}
	m.cursorMu.Unlock()
}

func (m *mcpMount) isBusy(ctx context.Context, agentID string) bool {
	res, err := m.sdk.InspectAgentLocks(ctx, &agentv1.InspectAgentLocksRequest{})
	if err != nil {
		return false
	}
	for _, o := range res.Observations {
		if o.AgentId == agentID {
			return o.LockExists && o.HolderPidValid && o.HolderAlive
		}
	}
	return false
}

// waitForChange polls until a turn lands beyond afterSeq, the agent goes
// idle (a busy to idle transition), the deadline passes, or shutdown wakes
// the wait. It reports whether a change was seen and whether shutdown
// interrupted the wait.
func (m *mcpMount) waitForChange(ctx context.Context, agentID string, afterSeq int64, maxWait time.Duration) (changed, interrupted bool) {
	deadline := time.Now().Add(maxWait)
	wasBusy := m.isBusy(ctx, agentID)
	ticker := time.NewTicker(mcpPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.runner.stopCh:
			return false, true
		case <-ctx.Done():
			return false, true
		case <-ticker.C:
		}
		if res, err := m.sdk.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: afterSeq}); err == nil && len(res.Turns) > 0 {
			return true, false
		}
		if wasBusy && !m.isBusy(ctx, agentID) {
			return true, false
		}
		if time.Now().After(deadline) {
			return false, false
		}
	}
}

type sendMessageArgs struct {
	Text  string  `json:"text"`
	Agent *string `json:"agent,omitempty"`
}

func (m *mcpMount) sendMessage(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, sendMessageArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args sendMessageArgs) (*mcp.CallToolResult, any, error) {
		agentID, err := resolveMCPAgent(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(args.Text) == "" {
			return nil, nil, fmt.Errorf("text must not be empty")
		}
		seq, err := m.lastSeq(ctx, agentID)
		if err != nil {
			return nil, nil, err
		}
		msg, state, err := m.runner.enqueue(agentID, args.Text, seq)
		if err != nil {
			return nil, nil, err
		}
		body, err := json.Marshal(map[string]any{
			"agent": agentID, "id": msg.id, "seq": msg.seq, "state": string(state),
		})
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(body)), nil, nil
	}
}

type readSessionArgs struct {
	Agent       *string `json:"agent,omitempty"`
	AfterSeq    int64   `json:"after_seq,omitempty"`
	LastTurns   int     `json:"last_turns,omitempty"`
	WaitSeconds int     `json:"wait_seconds,omitempty"`
}

type readSessionTurn struct {
	Seq         int64  `json:"seq"`
	Role        string `json:"role"`
	ContentJSON string `json:"content_json"`
	Truncated   bool   `json:"truncated,omitempty"`
	FullBytes   int    `json:"full_bytes,omitempty"`
}

type readSessionMessage struct {
	ID    int64  `json:"id"`
	Seq   int64  `json:"seq"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type readSessionResult struct {
	Agent        string               `json:"agent"`
	Turns        []readSessionTurn    `json:"turns"`
	Busy         bool                 `json:"busy"`
	Truncated    bool                 `json:"truncated,omitempty"`
	NextAfterSeq int64                `json:"next_after_seq,omitempty"`
	Interrupted  bool                 `json:"interrupted,omitempty"`
	Messages     []readSessionMessage `json:"messages,omitempty"`
}

func truncateTurnContent(t *agentv1.SessionTurn) readSessionTurn {
	out := readSessionTurn{Seq: t.GetSeq(), Role: t.GetRole(), ContentJSON: t.GetContentJson()}
	if len(out.ContentJSON) > mcpTurnTextCap {
		out.FullBytes = len(out.ContentJSON)
		cut := mcpTurnTextCap
		for cut > 0 && !utf8.ValidString(out.ContentJSON[:cut]) {
			cut--
		}
		out.ContentJSON = out.ContentJSON[:cut]
		out.Truncated = true
	}
	return out
}

// capReadSessionTurns keeps the leading turns that fit the byte cap and
// reports the last kept seq as the paging cursor.
func capReadSessionTurns(turns []readSessionTurn) (kept []readSessionTurn, truncated bool, nextAfterSeq int64) {
	kept = make([]readSessionTurn, 0, len(turns))
	total := 0
	for _, t := range turns {
		b, err := json.Marshal(t)
		if err != nil {
			continue
		}
		if len(kept) > 0 && total+len(b)+2 > mcpReadSessionCap {
			return kept, true, kept[len(kept)-1].Seq
		}
		kept = append(kept, t)
		total += len(b) + 2
	}
	return kept, false, 0
}

func (m *mcpMount) readSession(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, readSessionArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args readSessionArgs) (*mcp.CallToolResult, any, error) {
		agentID, err := resolveMCPAgent(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		if args.LastTurns < 0 || args.WaitSeconds < 0 {
			return nil, nil, fmt.Errorf("last_turns and wait_seconds must be >= 0")
		}
		interrupted := false
		if args.WaitSeconds > 0 {
			wait := time.Duration(min(args.WaitSeconds, mcpMaxWaitSeconds)) * time.Second
			_, interrupted = m.waitForChange(ctx, agentID, args.AfterSeq, wait)
		}
		res, err := m.sdk.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: args.AfterSeq})
		if err != nil {
			return nil, nil, err
		}
		if len(res.Turns) > 0 {
			m.noteSeq(agentID, res.Turns[len(res.Turns)-1].GetSeq())
		}
		turns := res.Turns
		if args.LastTurns > 0 && len(turns) > args.LastTurns {
			turns = turns[len(turns)-args.LastTurns:]
		}
		converted := make([]readSessionTurn, 0, len(turns))
		for _, t := range turns {
			converted = append(converted, truncateTurnContent(t))
		}
		kept, truncated, nextAfterSeq := capReadSessionTurns(converted)
		out := readSessionResult{
			Agent: agentID, Turns: kept, Busy: m.isBusy(ctx, agentID),
			Truncated: truncated, NextAfterSeq: nextAfterSeq, Interrupted: interrupted,
		}
		for _, msg := range m.runner.messages(agentID) {
			out.Messages = append(out.Messages, readSessionMessage{ID: msg.id, Seq: msg.seq, State: string(msg.state), Error: msg.err})
		}
		body, err := json.Marshal(out)
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(body)), nil, nil
	}
}

type cancelTurnArgs struct {
	Agent *string `json:"agent,omitempty"`
}

func (m *mcpMount) cancelTurn(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, cancelTurnArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args cancelTurnArgs) (*mcp.CallToolResult, any, error) {
		agentID, err := resolveMCPAgent(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		hadRunner := m.runner.cancelCurrent(agentID)
		_, sdkErr := m.sdk.CancelTurn(ctx, &agentv1.CancelTurnRequest{AgentId: agentID})
		if sdkErr != nil && !hadRunner {
			return nil, nil, sdkErr
		}
		body, err := json.Marshal(map[string]any{"agent": agentID, "canceled": hadRunner || sdkErr == nil})
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(body)), nil, nil
	}
}
