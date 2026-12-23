package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/genai"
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

// waitForChange polls until the wait condition is met, the deadline passes,
// or shutdown wakes it. until == "turn": a new turn beyond afterSeq.
// until == "idle" (default): the agent is idle and every MCP-sent message
// with ack seq <= afterSeq has finished or failed. The session file is
// stat-checked before parsing, so a quiet session is never re-parsed; the
// lock scan runs every fifth tick instead of every tick.
// waitForChange polls until the wait condition is met, the deadline passes,
// or shutdown wakes it. until == "turn": a new turn beyond afterSeq.
// until == "idle" (default): the agent is idle and every MCP-sent message
// with ack seq <= afterSeq has finished or failed. The session file is
// stat-checked before parsing, so a quiet session is never re-parsed; the
// lock scan runs every fifth tick instead of every tick.
// waitForChange polls until the wait condition is met, the deadline passes,
// or shutdown wakes it. until == "turn": a new turn beyond afterSeq.
// until == "idle" (default): the agent is idle and every MCP-sent message
// with ack seq <= afterSeq has finished or failed. The session file is
// stat-checked before parsing, so a quiet session is never re-parsed; the
// lock scan runs every fifth tick instead of every tick.
// waitForChange polls until the wait condition is met, the deadline passes,
// or shutdown wakes it. until == "turn": a new turn beyond afterSeq.
// until == "idle" (default): the agent is idle and every MCP-sent message
// with ack seq <= afterSeq has finished or failed. The session file is
// stat-checked before parsing, so a quiet session is never re-parsed; the
// lock scan runs every fifth tick instead of every tick.
func (m *mcpMount) waitForChange(ctx context.Context, agentID string, afterSeq int64, maxWait time.Duration, until string) (changed, interrupted bool) {
	deadline := time.Now().Add(maxWait)
	sessionPath := filepath.Join(m.sdk.WorkspaceDir, agentID, adkAgent.SessionFileName)
	baseSize, baseMod := statSession(sessionPath)
	ticks := 0
	stable := 0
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
		ticks++
		size, mod := statSession(sessionPath)
		changed := size != baseSize || !mod.Equal(baseMod)
		if changed {
			baseSize, baseMod = size, mod
			stable = 0
			if until == "turn" {
				m.noteWaitRead()
				if res, err := m.sdk.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: afterSeq}); err == nil && len(res.Turns) > 0 {
					return true, false
				}
			}
		}
		if until == "idle" && ticks%5 == 0 {
			busy := m.isBusy(ctx, agentID)
			settled := m.runner.settled(agentID, afterSeq)
			if !busy && settled {
				stable++
				if stable >= 2 {
					if res, err := m.sdk.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: afterSeq}); err == nil {
						latest, ok := m.runner.latestState(agentID, afterSeq)
						if len(res.Turns) >= 2 || (ok && latest == mcpStateFailed) {
							return true, false
						}
					}
					stable = 0
				}
			} else {
				stable = 0
			}
		}
		if time.Now().After(deadline) {
			return false, false
		}
	}
}

func statSession(path string) (int64, time.Time) {
	fi, err := os.Stat(path)
	if err != nil {
		return -1, time.Time{}
	}
	return fi.Size(), fi.ModTime()
}

func (m *mcpMount) noteWaitRead() {
	m.waitMu.Lock()
	m.waitReads++
	m.waitMu.Unlock()
}

// waitReadCount reports how many ReadSession calls waitForChange has made.
func (m *mcpMount) waitReadCount() int {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	return m.waitReads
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
		msg, err := m.runner.enqueue(agentID, args.Text, seq)
		if err != nil {
			return nil, nil, err
		}
		// The ack state is always queued: the turn cannot have landed yet.
		// It becomes started in read_session's message states once it lands.
		body, err := json.Marshal(map[string]any{
			"agent": agentID, "id": msg.id, "seq": msg.seq, "state": string(mcpStateQueued),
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
	Until       string  `json:"until,omitempty"`    // "idle" (default) or "turn"
	TurnSeq     int64   `json:"turn_seq,omitempty"` // fetch one turn, paging within it
	Offset      int     `json:"offset,omitempty"`   // byte offset into that turn's text
}

// readSessionPart is one readable piece of a turn. Text parts are plain
// text; tool calls carry their name and shortened arguments; tool results
// are shortened with their full size noted.
type readSessionPart struct {
	Type      string `json:"type"` // text | thought | tool_call | tool_result | media | other
	Text      string `json:"text,omitempty"`
	Name      string `json:"name,omitempty"`
	Args      string `json:"args,omitempty"`
	FullBytes int    `json:"full_bytes,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

type readSessionNext struct {
	Seq    int64 `json:"seq"`
	Offset int   `json:"offset"` // byte offset into the turn's concatenated text
}

type readSessionTurn struct {
	Seq   int64             `json:"seq"`
	Role  string            `json:"role"`
	Parts []readSessionPart `json:"parts"`
	Next  *readSessionNext  `json:"next,omitempty"`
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
	Omitted      int                  `json:"omitted,omitempty"`
	Interrupted  bool                 `json:"interrupted,omitempty"`
	Messages     []readSessionMessage `json:"messages,omitempty"`
}

const (
	mcpToolArgCap    = 1024
	mcpToolResultCap = 4096
)

func shortenJSON(v any, cap int) (string, bool, int) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", false, 0
	}
	if len(b) <= cap {
		return string(b), false, len(b)
	}
	cut := cap
	for cut > 0 && !utf8.ValidString(string(b[:cut])) {
		cut--
	}
	return string(b[:cut]), true, len(b)
}

// renderTurn converts a persisted turn into readable parts. Unparseable
// content_json is surfaced as raw text rather than dropped.
func renderTurn(t *agentv1.SessionTurn) readSessionTurn {
	out := readSessionTurn{Seq: t.GetSeq(), Role: t.GetRole(), Parts: []readSessionPart{}}
	var content genai.Content
	if err := json.Unmarshal([]byte(t.GetContentJson()), &content); err != nil {
		if t.GetContentJson() != "" {
			out.Parts = append(out.Parts, readSessionPart{Type: "text", Text: t.GetContentJson()})
		}
		return out
	}
	for _, p := range content.Parts {
		switch {
		case p.Text != "":
			typ := "text"
			if p.Thought {
				typ = "thought"
			}
			out.Parts = append(out.Parts, readSessionPart{Type: typ, Text: p.Text})
		case p.FunctionCall != nil:
			args, trunc, full := shortenJSON(p.FunctionCall.Args, mcpToolArgCap)
			out.Parts = append(out.Parts, readSessionPart{Type: "tool_call", Name: p.FunctionCall.Name, Args: args, FullBytes: full, Truncated: trunc})
		case p.FunctionResponse != nil:
			body, trunc, full := shortenJSON(p.FunctionResponse.Response, mcpToolResultCap)
			out.Parts = append(out.Parts, readSessionPart{Type: "tool_result", Name: p.FunctionResponse.Name, Text: body, FullBytes: full, Truncated: trunc})
		case p.InlineData != nil:
			out.Parts = append(out.Parts, readSessionPart{Type: "media", Name: p.InlineData.MIMEType})
		case p.ExecutableCode != nil || p.CodeExecutionResult != nil:
			out.Parts = append(out.Parts, readSessionPart{Type: "other"})
		}
	}
	return out
}

// turnText concatenates a rendered turn's text parts in order.
func turnText(turn readSessionTurn) string {
	var sb strings.Builder
	for _, p := range turn.Parts {
		if p.Type == "text" || p.Type == "thought" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

// cutTurnText replaces a turn's text parts with a single text part holding
// text[:budget] and points Next at the remainder, if any.
func cutTurnText(turn readSessionTurn, budget int) readSessionTurn {
	text := turnText(turn)
	if budget >= len(text) {
		return turn
	}
	if budget < 0 {
		budget = 0
	}
	for budget > 0 && !utf8.ValidString(text[:budget]) {
		budget--
	}
	var parts []readSessionPart
	for _, p := range turn.Parts {
		if p.Type != "text" && p.Type != "thought" {
			parts = append(parts, p)
		}
	}
	parts = append(parts, readSessionPart{Type: "text", Text: text[:budget]})
	out := turn
	out.Parts = parts
	if budget < len(text) {
		out.Next = &readSessionNext{Seq: turn.Seq, Offset: budget}
	}
	return out
}

// fitTurns applies the byte cap. Forward (after_seq > 0) keeps leading
// turns and pages via next_after_seq; newest-first keeps the newest turns
// that fit and reports how many older ones were left out. A turn whose text
// alone overflows is included with its text cut and Next set.
func fitTurns(turns []readSessionTurn, newestFirst bool) (kept []readSessionTurn, truncated bool, nextAfterSeq int64, omitted int) {
	order := make([]int, len(turns))
	for i := range turns {
		order[i] = i
	}
	if newestFirst {
		slices.Reverse(order)
	}
	total := 0
	var firstKept int = -1
	for _, idx := range order {
		t := turns[idx]
		b, err := json.Marshal(t)
		if err != nil {
			continue
		}
		if total+len(b)+2 <= mcpReadSessionCap {
			kept = append(kept, t)
			total += len(b) + 2
			if firstKept == -1 {
				firstKept = idx
			}
			continue
		}
		// Overflow: cut this turn's text until it marshals under the cap.
		// JSON escaping can inflate the cut, so shrink until it fits.
		for budget := mcpReadSessionCap - total - 512; budget >= 256; budget -= budget / 4 {
			cut := cutTurnText(t, budget)
			if cb, err := json.Marshal(cut); err == nil && total+len(cb)+2 <= mcpReadSessionCap {
				kept = append(kept, cut)
				if firstKept == -1 {
					firstKept = idx
				}
				truncated = true
				if !newestFirst {
					nextAfterSeq = cut.Seq
				}
				break
			}
		}
		break
	}
	if newestFirst {
		if firstKept == -1 {
			omitted = len(turns)
		} else {
			omitted = firstKept
		}
		// Restore chronological order.
		slices.SortFunc(kept, func(a, b readSessionTurn) int { return int(a.Seq - b.Seq) })
		return kept, truncated, 0, omitted
	}
	if len(kept) < len(turns) {
		truncated = true
		if nextAfterSeq == 0 && len(kept) > 0 {
			nextAfterSeq = kept[len(kept)-1].Seq
		}
	}
	return kept, truncated, nextAfterSeq, 0
}

func (m *mcpMount) readSession(scope mcpScope, valid []string) func(context.Context, *mcp.CallToolRequest, readSessionArgs) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, args readSessionArgs) (*mcp.CallToolResult, any, error) {
		agentID, err := resolveMCPAgent(scope, valid, args.Agent)
		if err != nil {
			return nil, nil, err
		}
		if args.LastTurns < 0 || args.WaitSeconds < 0 || args.Offset < 0 {
			return nil, nil, fmt.Errorf("last_turns, wait_seconds, and offset must be >= 0")
		}
		switch args.Until {
		case "", "idle", "turn":
		default:
			return nil, nil, fmt.Errorf("until must be \"idle\" or \"turn\"")
		}
		interrupted := false
		if args.WaitSeconds > 0 {
			wait := time.Duration(min(args.WaitSeconds, mcpMaxWaitSeconds)) * time.Second
			until := args.Until
			if until == "" {
				until = "idle"
			}
			_, interrupted = m.waitForChange(ctx, agentID, args.AfterSeq, wait, until)
		}
		if args.TurnSeq != 0 {
			turn, err := m.readTurnFromOffset(ctx, agentID, args.TurnSeq, args.Offset)
			if err != nil {
				return nil, nil, err
			}
			out := readSessionResult{Agent: agentID, Turns: []readSessionTurn{turn}, Busy: m.isBusy(ctx, agentID), Interrupted: interrupted}
			for _, msg := range m.runner.messages(agentID) {
				out.Messages = append(out.Messages, readSessionMessage{ID: msg.id, Seq: msg.seq, State: string(msg.state), Error: msg.err})
			}
			body, err := json.Marshal(out)
			if err != nil {
				return nil, nil, err
			}
			return textResult(string(body)), nil, nil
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
			converted = append(converted, renderTurn(t))
		}
		kept, truncated, nextAfterSeq, omitted := fitTurns(converted, args.AfterSeq == 0)
		out := readSessionResult{
			Agent: agentID, Turns: kept, Busy: m.isBusy(ctx, agentID),
			Truncated: truncated, NextAfterSeq: nextAfterSeq, Omitted: omitted, Interrupted: interrupted,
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

// readTurnFromOffset returns one turn, paging within its text. Non-text
// parts are included only at offset 0.
func (m *mcpMount) readTurnFromOffset(ctx context.Context, agentID string, seq int64, offset int) (readSessionTurn, error) {
	res, err := m.sdk.ReadSession(ctx, &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: seq - 1})
	if err != nil {
		return readSessionTurn{}, err
	}
	for _, t := range res.Turns {
		if t.GetSeq() != seq {
			continue
		}
		rendered := renderTurn(t)
		text := turnText(rendered)
		if offset > len(text) {
			offset = len(text)
		}
		chunk := text[offset:]
		if len(chunk) > mcpReadSessionCap {
			cut := mcpReadSessionCap
			for cut > 0 && !utf8.ValidString(chunk[:cut]) {
				cut--
			}
			chunk = chunk[:cut]
		}
		out := readSessionTurn{Seq: seq, Role: rendered.Role, Parts: []readSessionPart{}}
		if offset == 0 {
			for _, p := range rendered.Parts {
				if p.Type != "text" && p.Type != "thought" {
					out.Parts = append(out.Parts, p)
				}
			}
		}
		out.Parts = append(out.Parts, readSessionPart{Type: "text", Text: chunk})
		if offset+len(chunk) < len(text) {
			out.Next = &readSessionNext{Seq: seq, Offset: offset + len(chunk)}
		}
		return out, nil
	}
	return readSessionTurn{}, fmt.Errorf("turn %d not found for agent %q", seq, agentID)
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
		res := map[string]any{"agent": agentID}
		switch {
		case hadRunner:
			res["canceled"] = true
			res["target"] = "runner"
		case sdkErr == nil:
			res["canceled"] = true
			res["target"] = "sdk"
		default:
			res["canceled"] = false
			res["target"] = "none"
			res["note"] = "no in-flight turn found in this process; the running turn may belong to another process"
		}
		body, err := json.Marshal(res)
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(body)), nil, nil
	}
}
