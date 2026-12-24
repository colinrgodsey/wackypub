package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// Per-agent bounds for the background runner. The queue bound is what keeps
// one chat from burying an agent: a full queue is refused, not silently
// accepted. The recent bound is how long finished and failed messages stay
// reportable through read_session.
const (
	mcpQueueBound  = 8
	mcpRecentBound = 32
)

type mcpMessageState string

const (
	mcpStateQueued   mcpMessageState = "queued"
	mcpStateStarted  mcpMessageState = "started"
	mcpStateFinished mcpMessageState = "finished"
	mcpStateFailed   mcpMessageState = "failed"
)

type mcpMessage struct {
	id    int64
	agent string
	text  string
	seq   int64 // last seq read at send time (the ack seq)
	state mcpMessageState
	err   string
}

type mcpAgentRunner struct {
	mu       sync.Mutex
	queue    []*mcpMessage // FIFO, not yet picked up
	current  *mcpMessage   // picked up by the worker, maybe still waiting for the lock
	landed   *mcpMessage   // current once the user turn has landed (lock held)
	cancel   context.CancelFunc
	recent   []*mcpMessage // finished/failed, oldest first
	nextID   int64
	workerOn bool
}

// mcpRunner runs turns in the background, one worker per agent, detached
// from any HTTP request: a client disconnect never touches a turn. Turns
// run through AddAndGenerateTurnStream under one lock, so no other caller's
// turn can slip between the append and the generation.
type mcpRunner struct {
	sdk *adkAgent.AgentSDK
	// generate runs one turn; onLanded fires when the user turn is durably
	// appended (the lock is held), before generation completes.
	generate func(ctx context.Context, agentID, text string, seq int64, onLanded func()) error
	logf     func(format string, args ...any)

	mu       sync.Mutex
	agents   map[string]*mcpAgentRunner
	stopping bool
	stopCh   chan struct{}
	wg       sync.WaitGroup // running workers
}

func newMCPRunner(sdk *adkAgent.AgentSDK, logf func(format string, args ...any)) *mcpRunner {
	r := &mcpRunner{
		sdk:    sdk,
		logf:   logf,
		agents: map[string]*mcpAgentRunner{},
		stopCh: make(chan struct{}),
	}
	r.generate = r.sdkGenerate
	return r
}

// sdkGenerate runs one turn through AddAndGenerateTurnStream, draining the
// stream to completion. The context is the worker's detached context: it
// outlives the HTTP request that queued the message.
// sdkGenerate runs one turn through AddAndGenerateTurnStream. onLanded fires
// as soon as the user turn is written (the lock is held), before the first
// model chunk, so the message reads started while the model runs.
func (r *mcpRunner) sdkGenerate(ctx context.Context, agentID, text string, seq int64, onLanded func()) error {
	stream := adkAgent.NewInProcessStream[agentv1.AddAndGenerateTurnStreamResponse](ctx, 16)
	errCh := make(chan error, 1)
	go func() {
		defer stream.Close()
		errCh <- r.sdk.AddAndGenerateTurnStream(&agentv1.AddAndGenerateTurnStreamRequest{
			AgentId:     agentID,
			UserMessage: text,
		}, stream)
	}()
	go func() {
		var lastSize int64 = -1
		var lastMod time.Time
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			size, mod := statSession(filepath.Join(r.sdk.WorkspaceDir, agentID, adkAgent.SessionFileName))
			if size == lastSize && mod.Equal(lastMod) {
				continue
			}
			lastSize, lastMod = size, mod
			if res, err := r.sdk.ReadSession(context.Background(), &agentv1.ReadSessionRequest{AgentId: agentID, AfterSeq: seq}); err == nil && len(res.Turns) > 0 {
				onLanded()
				return
			}
		}
	}()
	for range stream.Chunks() {
		// Chunks land in the session; the tool response is the ack, not the turn.
	}
	return <-errCh
}

func (r *mcpRunner) agentRunnerLocked(agentID string) *mcpAgentRunner {
	ar, ok := r.agents[agentID]
	if !ok {
		ar = &mcpAgentRunner{}
		r.agents[agentID] = ar
	}
	return ar
}

// enqueue hands text to the agent's runner. The message is not persisted at
// ack time; it is added when the runner takes it, under the same lock as the
// generation. The returned state is started when the worker begins at once,
// queued when a turn is running.
// enqueue returns the message. The ack state is always queued: the turn
// cannot have landed yet (the worker runs it asynchronously), and a message
// the worker has picked up but not landed - still waiting for the lock - is
// queued too. The state becomes started only when the user turn lands.
func (r *mcpRunner) enqueue(agentID, text string, seq int64) (*mcpMessage, error) {
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		return nil, fmt.Errorf("server is shutting down; not accepting new messages")
	}
	ar := r.agentRunnerLocked(agentID)
	ar.mu.Lock()
	if len(ar.queue) >= mcpQueueBound {
		ar.mu.Unlock()
		r.mu.Unlock()
		return nil, fmt.Errorf("agent %q queue is full (%d pending); try again after the running turn finishes", agentID, mcpQueueBound)
	}
	ar.nextID++
	msg := &mcpMessage{id: ar.nextID, agent: agentID, text: text, seq: seq, state: mcpStateQueued}
	ar.queue = append(ar.queue, msg)
	start := !ar.workerOn
	if start {
		ar.workerOn = true
		r.wg.Add(1)
	}
	ar.mu.Unlock()
	r.mu.Unlock()
	if start {
		go r.worker(agentID, ar)
	}
	return msg, nil
}

func (r *mcpRunner) worker(agentID string, ar *mcpAgentRunner) {
	defer r.wg.Done()
	for {
		ar.mu.Lock()
		if len(ar.queue) == 0 {
			ar.workerOn = false
			ar.mu.Unlock()
			return
		}
		msg := ar.queue[0]
		ar.queue = ar.queue[1:]
		ar.current = msg
		ctx, cancel := context.WithCancel(context.Background())
		ar.cancel = cancel
		ar.mu.Unlock()

		landed := func() {
			ar.mu.Lock()
			if msg.state == mcpStateQueued {
				ar.landed = msg
				msg.state = mcpStateStarted
			}
			ar.mu.Unlock()
		}
		err := r.generate(ctx, agentID, msg.text, msg.seq, landed)

		ar.mu.Lock()
		cancel()
		ar.cancel = nil
		ar.current = nil
		ar.landed = nil
		if err != nil {
			msg.state = mcpStateFailed
			msg.err = err.Error()
		} else {
			msg.state = mcpStateFinished
		}
		ar.recent = append(ar.recent, msg)
		if len(ar.recent) > mcpRecentBound {
			ar.recent = ar.recent[len(ar.recent)-mcpRecentBound:]
		}
		ar.mu.Unlock()
	}
}

// cancelCurrent cancels the agent's landed turn, if any, by cancelling the
// worker's detached context. A message the worker has picked up but not
// landed (still waiting for the lock) is not a target: killing it would
// leave the running turn untouched. Returns whether a landed turn was found.
func (r *mcpRunner) cancelCurrent(agentID string) bool {
	r.mu.Lock()
	ar, ok := r.agents[agentID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.landed == nil || ar.cancel == nil {
		return false
	}
	ar.cancel()
	return true
}

// settled reports whether every message with ack seq <= afterSeq has
// finished or failed (the until=idle wait condition).
func (r *mcpRunner) settled(agentID string, afterSeq int64) bool {
	for _, msg := range r.messages(agentID) {
		if msg.seq <= afterSeq && (msg.state == mcpStateQueued || msg.state == mcpStateStarted) {
			return false
		}
	}
	return true
}

// messages snapshots the agent's recent, current, and queued messages for
// read_session reporting. Values are copies.
func (r *mcpRunner) messages(agentID string) []mcpMessage {
	r.mu.Lock()
	ar, ok := r.agents[agentID]
	r.mu.Unlock()
	if !ok {
		return nil
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	var out []mcpMessage
	for _, msg := range ar.recent {
		out = append(out, *msg)
	}
	if ar.current != nil {
		out = append(out, *ar.current)
	}
	for _, msg := range ar.queue {
		out = append(out, *msg)
	}
	return out
}

// Shutdown stops accepting new messages, wakes every waiting read_session,
// drops queued messages (logged), and waits for the current turns to drain
// like the server's other turns. When idle it returns immediately.
func (r *mcpRunner) Shutdown() {
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		return
	}
	r.stopping = true
	close(r.stopCh)
	agents := make([]*mcpAgentRunner, 0, len(r.agents))
	for _, ar := range r.agents {
		agents = append(agents, ar)
	}
	r.mu.Unlock()
	for _, ar := range agents {
		ar.mu.Lock()
		for _, msg := range ar.queue {
			msg.state = mcpStateFailed
			msg.err = "dropped on shutdown"
			ar.recent = append(ar.recent, msg)
			r.logf("runner: dropped queued message id=%d agent=%s", msg.id, msg.agent)
		}
		if len(ar.recent) > mcpRecentBound {
			ar.recent = ar.recent[len(ar.recent)-mcpRecentBound:]
		}
		ar.queue = nil
		ar.mu.Unlock()
	}
	r.wg.Wait()
}

// stopped reports whether Shutdown has begun.
func (r *mcpRunner) stopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}
