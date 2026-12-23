package cmd

import (
	"context"
	"fmt"
	"sync"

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
	queue    []*mcpMessage // FIFO, not yet started
	current  *mcpMessage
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
	sdk      *adkAgent.AgentSDK
	generate func(ctx context.Context, agentID, text string) error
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
func (r *mcpRunner) sdkGenerate(ctx context.Context, agentID, text string) error {
	stream := adkAgent.NewInProcessStream[agentv1.AddAndGenerateTurnStreamResponse](ctx, 16)
	errCh := make(chan error, 1)
	go func() {
		defer stream.Close()
		errCh <- r.sdk.AddAndGenerateTurnStream(&agentv1.AddAndGenerateTurnStreamRequest{
			AgentId:     agentID,
			UserMessage: text,
		}, stream)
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
// enqueue returns the message and the state it starts in (started when the
// worker begins at once, queued behind a running turn). The state is
// returned as a value: the worker mutates msg.state under the agent lock, so
// callers must not read the field after enqueue returns.
func (r *mcpRunner) enqueue(agentID, text string, seq int64) (*mcpMessage, mcpMessageState, error) {
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		return nil, "", fmt.Errorf("server is shutting down; not accepting new messages")
	}
	ar := r.agentRunnerLocked(agentID)
	ar.mu.Lock()
	if len(ar.queue) >= mcpQueueBound {
		ar.mu.Unlock()
		r.mu.Unlock()
		return nil, "", fmt.Errorf("agent %q queue is full (%d pending); try again after the running turn finishes", agentID, mcpQueueBound)
	}
	ar.nextID++
	msg := &mcpMessage{id: ar.nextID, agent: agentID, text: text, seq: seq, state: mcpStateQueued}
	ar.queue = append(ar.queue, msg)
	start := !ar.workerOn
	state := mcpMessageState(mcpStateQueued)
	if start {
		ar.workerOn = true
		msg.state = mcpStateStarted
		state = mcpStateStarted
		r.wg.Add(1)
	}
	ar.mu.Unlock()
	r.mu.Unlock()
	if start {
		go r.worker(agentID, ar)
	}
	return msg, state, nil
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
		msg.state = mcpStateStarted
		ctx, cancel := context.WithCancel(context.Background())
		ar.cancel = cancel
		ar.mu.Unlock()

		err := r.generate(ctx, agentID, msg.text)

		ar.mu.Lock()
		cancel()
		ar.cancel = nil
		ar.current = nil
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

// cancelCurrent cancels the agent's running turn, if any, by cancelling the
// worker's detached context. Returns whether a current turn was found.
func (r *mcpRunner) cancelCurrent(agentID string) bool {
	r.mu.Lock()
	ar, ok := r.agents[agentID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.current == nil || ar.cancel == nil {
		return false
	}
	ar.cancel()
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
