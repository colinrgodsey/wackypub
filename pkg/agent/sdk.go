// Package agent provides the Go implementation for folder-based agent orchestration.
//
// NOTE(D112): Authoritative behavior and contract documentation for AgentSDK methods
// lives in the protobuf service definition at proto/wackypub/v1/agent.proto.
// That file is canonical; this file provides the concrete in-process Go implementation.
// Method godocs for service interface methods are pointers, not standalone definitions.
//
// NOTE(D112): the former *Legacy methods are gone - the dead ones deleted (zero
// production callers) and the live generation/streaming implementations renamed
// (generateTurnStreamImpl, generateTurnImpl, addAndGenerateTurnStreamImpl,
// addAndGenerateTurnImpl). History and inventory:
// git-kb note/wackypub/d112-phase5-consumer-inventory.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// errAgentIDRequired is the single source of the agent-id validation message the RPC
// and iterator surfaces return; the text is part of the CLI contract, so it is named
// rather than repeated per call site.
var errAgentIDRequired = errors.New("agentID cannot be empty")

// AgentSDK provides a clean, programmatic Go API for orchestrating folder-based agents.
// In D112, AgentSDK directly satisfies the generated AgentServiceServer interface.
type AgentSDK struct {
	agentv1.UnimplementedAgentServiceServer

	WorkspaceDir          string
	MaxToolTurns          int
	CommandTimeoutSeconds int
	lastHookEnvMu         sync.Mutex
	lastHookEnv           map[string]map[string]string
	// Watch-stream registry: live SubscribeSession cancellations and the
	// sticky shutdown flag. Scoped to this instance so two SDKs in one
	// process never cancel each other's watches.
	watchMu       sync.Mutex
	watchCancels  map[uint64]context.CancelFunc
	watchShutdown bool
	nextWatchID   uint64
}

var _ agentv1.AgentServiceServer = (*AgentSDK)(nil)

// NewSDK creates an SDK instance bound to a workspace directory.
func NewSDK(workspaceDir string) *AgentSDK {
	if workspaceDir == "" {
		workspaceDir = "."
	}
	return &AgentSDK{
		WorkspaceDir:          workspaceDir,
		MaxToolTurns:          DefaultMaxToolTurns,
		CommandTimeoutSeconds: DefaultCommandTimeoutSeconds,
		lastHookEnv:           make(map[string]map[string]string),
	}
}

// UserTurnResult contains the stored session content, final text, and any hook warnings from AddUserTurn.
type UserTurnResult struct {
	Content  *genai.Content `json:"content,omitempty"`
	Text     string         `json:"text"`
	Warnings []string       `json:"warnings,omitempty"`
}

// Note: setLastHookEnv stores only the most recent turn's hook env per agentID (D87 single-last-env design; queued turns overwrite).
func (s *AgentSDK) setLastHookEnv(agentID string, hookEnv map[string]string) {
	s.lastHookEnvMu.Lock()
	defer s.lastHookEnvMu.Unlock()
	if s.lastHookEnv == nil {
		s.lastHookEnv = make(map[string]map[string]string)
	}
	if len(hookEnv) == 0 {
		delete(s.lastHookEnv, agentID)
	} else {
		s.lastHookEnv[agentID] = hookEnv
	}
}

func (s *AgentSDK) popLastHookEnv(agentID string) map[string]string {
	s.lastHookEnvMu.Lock()
	defer s.lastHookEnvMu.Unlock()
	if s.lastHookEnv == nil {
		return nil
	}
	env := s.lastHookEnv[agentID]
	delete(s.lastHookEnv, agentID)
	return env
}

// AgentDir returns the absolute or relative path for an agent folder (<ws_dir>/<agent_id>).
func (s *AgentSDK) AgentDir(agentID string) string {
	return filepath.Join(s.WorkspaceDir, agentID)
}

// AddUserTurn implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) AddUserTurn(ctx context.Context, req *agentv1.AddUserTurnRequest) (*agentv1.AddUserTurnResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	message := req.GetMessage()
	if message == "" {
		return nil, fmt.Errorf("message cannot be empty")
	}

	if _, err := ValidateAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create agent directory %s: %w", agentDir, err)
	}

	lock, err := AcquireSessionLockContext(ctx, agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire session lock: %w", err)
	}
	defer lock.Release()

	// hook failures arrive as warnings; RunHookChain returns a nil error by
	// construction (every path funnels through emitWarning), so there is no error to check.
	finalMsg, hookEnv, warnings, _ := RunUserMessageHooks(agentDir, message)

	content := genai.NewContentFromText(finalMsg, "user")
	seq, report, err := AppendSessionContentGetSeq(agentDir, content)
	if err != nil {
		return nil, err
	}
	logPersistReport(agentID, "user", report)

	s.setLastHookEnv(agentID, hookEnv)

	warnWorkspaceEventCommit(agentID, traceEventUser, CommitWorkspaceEvent(wsDir, agentID, traceEventUser))

	turn := &agentv1.SessionTurn{
		Role: "user",
		Parts: []*agentv1.SessionPart{
			{
				Text: finalMsg,
			},
		},
		Seq: seq,
	}
	if contentJSON, err := json.Marshal(content); err == nil {
		turn.ContentJson = string(contentJSON)
	}
	return &agentv1.AddUserTurnResponse{
		Turn:     turn,
		Text:     finalMsg,
		Warnings: warnings,
	}, nil
}

// AddMedia implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) AddMedia(ctx context.Context, req *agentv1.AddMediaRequest) (*agentv1.AddMediaResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	data := req.GetMediaData()
	if len(data) == 0 {
		return nil, fmt.Errorf("image reader cannot be nil")
	}
	if len(data) > MaxMediaPayloadBytes {
		return nil, fmt.Errorf("media payload exceeds 10MB limit (%d bytes > %d bytes)", len(data), MaxMediaPayloadBytes)
	}

	if _, err := ValidateAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create agent directory %s: %w", agentDir, err)
	}

	lock, err := AcquireSessionLockContext(ctx, agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire session lock: %w", err)
	}
	defer lock.Release()

	runtimeCfg, err := LoadRuntimeConfig(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load runtime config for agent %q: %w", agentID, err)
	}
	if runtimeCfg.MaxImageDimension <= 0 {
		return nil, fmt.Errorf("image attachments disabled by runtime config for agent %q (maxImageDimension is not set or <= 0)", agentID)
	}

	jpegBytes, mimeType, err := NormalizeAndResizeImage(bytes.NewReader(data), runtimeCfg.MaxImageDimension)
	if err != nil {
		return nil, fmt.Errorf("failed to process image attachment for agent %q: %w", agentID, err)
	}

	content := &genai.Content{
		Role: "user",
		Parts: []*genai.Part{
			{
				InlineData: &genai.Blob{
					MIMEType: mimeType,
					Data:     jpegBytes,
				},
			},
		},
	}

	seq, report, err := AppendSessionContentGetSeq(agentDir, content)
	if err != nil {
		return nil, fmt.Errorf("failed to append image turn: %w", err)
	}
	if report.Dropped() {
		// The attachment was accepted, normalized, and appended - but the persisted
		// line lost the image. Returning success would be the silent-drop bug itself:
		// the caller gets a delivered-confirmation for content that is not in the
		// session. The banner version of the turn is in the file; the caller gets
		// the failure it needs to retry with a smaller image.
		return nil, fmt.Errorf("image attachment for agent %q was dropped at persist: the marshaled turn exceeded the %d-byte persist cap (image was %d bytes after normalization). Re-attach a smaller image", agentID, MaxPersistTurnBytes, len(jpegBytes))
	}
	logPersistReport(agentID, "user (media)", report)

	warnWorkspaceEventCommit(agentID, traceEventUserMedia, CommitWorkspaceEvent(wsDir, agentID, traceEventUserMedia))

	turn := &agentv1.SessionTurn{
		Role: "user",
		Parts: []*agentv1.SessionPart{
			{
				InlineData: jpegBytes,
				MimeType:   mimeType,
			},
		},
		Seq: seq,
	}
	if contentJSON, err := json.Marshal(content); err == nil {
		turn.ContentJson = string(contentJSON)
	}
	return &agentv1.AddMediaResponse{
		Turn:     turn,
		MimeType: mimeType,
		RawSize:  int64(len(jpegBytes)),
	}, nil
}

// inFlightTurnEntry tracks an active turn cancellation handle (D85).
type inFlightTurnEntry struct {
	cancel context.CancelFunc
	// startedAt stamps the registration so the lock-hold alarm can report how long the
	// turn has been in flight (a wedged turn announcing itself before the watchdog bound).
	startedAt time.Time
}

var (
	inFlightTurnsMu sync.Mutex
	// inFlightTurns is a FIFO queue per agent: entries are appended in
	// arrival order and CancelTurn cancels the head (the turn actually
	// running). Bridged streams are forwarded before the owning server
	// takes the session lock, so a waiting prompt can arrive while the
	// running turn is still in flight; replacing a single entry would
	// make CancelTurn end the waiting prompt instead.
	inFlightTurns = make(map[string][]*inFlightTurnEntry)
)

// registerInFlightTurn appends a cancel function for agentID to the FIFO
// queue. Returns a cleanup function that deregisters this entry (by
// pointer identity, keeping remaining entries in arrival order) and
// invokes cancel.
func registerInFlightTurn(agentID string, cancel context.CancelFunc) func() {
	entry := &inFlightTurnEntry{cancel: cancel, startedAt: time.Now()}
	inFlightTurnsMu.Lock()
	inFlightTurns[agentID] = append(inFlightTurns[agentID], entry)
	inFlightTurnsMu.Unlock()
	return func() {
		cancel()
		inFlightTurnsMu.Lock()
		entries := inFlightTurns[agentID]
		for i, e := range entries {
			if e == entry {
				backing := entries
				entries = append(entries[:i], entries[i+1:]...)
				if i < len(backing)-1 {
					// The shift left a duplicate of the last entry at the
					// old last slot; clear it so the removed entry is not
					// retained in the backing array.
					backing[len(backing)-1] = nil
				}
				break
			}
		}
		if len(entries) == 0 {
			delete(inFlightTurns, agentID)
		} else {
			inFlightTurns[agentID] = entries
		}
		inFlightTurnsMu.Unlock()
	}
}

// describeInFlightTurn reports whether agentID has a registered in-flight turn and, when it
// does, how long the head (running) turn has been registered. The lock-hold alarm uses this
// to tell "a turn is legitimately holding the lock" (reported with the turn's age) from
// "the lock is held with no turn at all" (the incident signature, reported as an alarm).
func describeInFlightTurn(agentID string) (bool, time.Duration) {
	inFlightTurnsMu.Lock()
	defer inFlightTurnsMu.Unlock()
	entries := inFlightTurns[agentID]
	if len(entries) == 0 {
		return false, 0
	}
	return true, time.Since(entries[0].startedAt)
}

// CancelTurn implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) CancelTurn(ctx context.Context, req *agentv1.CancelTurnRequest) (*agentv1.CancelTurnResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	// Capture the head entry while holding the lock: the cleanup path
	// shrinks the queue in place, so reading entries[0] after unlocking
	// would race with a head entry exiting while another is queued.
	inFlightTurnsMu.Lock()
	var head *inFlightTurnEntry
	if entries := inFlightTurns[agentID]; len(entries) > 0 {
		head = entries[0]
	}
	inFlightTurnsMu.Unlock()

	if head == nil {
		return nil, fmt.Errorf("no in-flight turn for agent %q", agentID)
	}

	head.cancel()
	return &agentv1.CancelTurnResponse{}, nil
}

// backendIdentity returns the map key used for the failed-until-reset tracker. Endpoint and
// model together identify a backend: a fallback may differ from the primary in either, so
// both are part of the identity.
func backendIdentity(cfg *RuntimeConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.Endpoint + "/" + cfg.Model
}

// The failed-until window is process-wide (v1 scope per the original comment: nothing
// persisted, shared across the turn and compaction fallback paths). Compaction runs from
// FolderAgent methods with no SDK handle, so the state must be reachable from package
// functions, not only SDK methods.

var (
	backendFailedUntilMu sync.Mutex
	backendFailedUntil   map[string]time.Time
)

func markBackendFailedUntil(cfg *RuntimeConfig, resetAt time.Time) {
	if cfg == nil {
		return
	}
	backendFailedUntilMu.Lock()
	defer backendFailedUntilMu.Unlock()
	if backendFailedUntil == nil {
		backendFailedUntil = make(map[string]time.Time)
	}
	backendFailedUntil[backendIdentity(cfg)] = resetAt
}

// markBackendFailedUntilIfRateLimit seeds the failed-until window on a
// rate-limit failure. A provider-supplied reset hint is authoritative and
// always seeds. Without a hint, a plain rate-limit 429 seeds a short default
// window - but only when the chain has a fallback below this level
// (hasFallback): a single-backend agent must stay usable on the next turn (job
// wake, reply), not lock itself out for DefaultRetryAfterFailover over one 429.
func markBackendFailedUntilIfRateLimit(cfg *RuntimeConfig, err error, hasFallback bool) {
	if cfg == nil || err == nil {
		return
	}
	if resetAt, ok := ParseQuotaResetHint(err); ok {
		markBackendFailedUntil(cfg, resetAt)
		return
	}
	if hasFallback && isRateLimitError(err) {
		markBackendFailedUntil(cfg, time.Now().Add(DefaultRetryAfterFailover))
	}
}

func backendFailedUntilReset(cfg *RuntimeConfig) bool {
	if cfg == nil {
		return false
	}
	backendFailedUntilMu.Lock()
	defer backendFailedUntilMu.Unlock()
	resetAt, ok := backendFailedUntil[backendIdentity(cfg)]
	if !ok {
		return false
	}
	if time.Now().After(resetAt) {
		// Window closed; drop the stale entry so we don't leak map entries per outage.
		delete(backendFailedUntil, backendIdentity(cfg))
		return false
	}
	return true
}

// markFailedUntil records a backend as failed until the given reset time. In-memory per
// process (v1 scope - nothing persisted); a later turn in this process will start at the
// first fallback instead of retrying a backend that is provably down until reset.
func (s *AgentSDK) markFailedUntil(cfg *RuntimeConfig, resetAt time.Time) {
	markBackendFailedUntil(cfg, resetAt)
}

// markFailedUntilIfRateLimit seeds the failed-until window when a turn's failure
// is a rate-limit class (HTTP 429 / quota), even when the provider gave no
// explicit reset-at body: the reset hint wins when present, otherwise a short
// default window (DefaultRetryAfterFailover) is used so the NEXT turn skips the
// throttled backend rather than burning another 429 before falling back. Other
// failures (transport, 5xx) stay unseeded - they may be transient.
func (s *AgentSDK) markFailedUntilIfRateLimit(cfg *RuntimeConfig, err error, hasFallback bool) {
	markBackendFailedUntilIfRateLimit(cfg, err, hasFallback)
}

// backendFailedUntilReset reports whether cfg is currently inside its failed-until window.
func (s *AgentSDK) backendFailedUntilReset(cfg *RuntimeConfig) bool {
	return backendFailedUntilReset(cfg)
}

// runTurnWithRuntimeFallback walks the runtime fallback chain at turn setup: it attempts
// the primary backend first, and on a qualifying error (transport, 429-after-retries, 5xx)
// that arrives BEFORE any text was yielded for this turn, descends to the next fallback
// level by rebuilding the folder agent with that level's fully-specified config (possibly a
// different provider, so the model constructor re-runs per level). Once text has been
// yielded, failures are NOT masked - a mid-turn backend switch would produce frankenstein
// output - but the failure is surfaced with an annotated warning (including the backend's
// quota-reset hint when present). Backends marked failed-until-reset by a prior turn's 429
// are skipped at turn start so a provably-down quota doesn't burn a turn. Every turn starts
// primary-first again unless that primary is inside its failed-until window (fail-forward
// per turn, never sticky beyond the reset hint).
// A per-level turn watchdog (RuntimeConfig.TurnDeadline) bounds each backend attempt:
// the level's stream runs on its own goroutine and the walk selects on the deadline,
// so a stream that never terminates - which would otherwise hold the session lock for
// the whole turn - cannot wedge the walk. The named deadline error is qualifying, so a
// zero-text wedge descends to the fallback like any other zero-text failure.
func (s *AgentSDK) runTurnWithRuntimeFallback(
	ctx context.Context,
	agentID string,
	primary *FolderAgent,
	chain []*RuntimeConfig,
	load func(cfg *RuntimeConfig) (*FolderAgent, error),
	yieldStream func(fa *FolderAgent, level int, streamCtx context.Context) iter.Seq2[string, error],
	onWarnings []func(string),
	yield func(string, error) bool,
) {
	var lastErr error
	// Turn completion events fire exactly once, from this defer. This frame is the right
	// place for it: the function returns before either caller reaches its own deferred
	// session-lock release, so a consumer sees a session whose writes have all landed and
	// which is still held exclusively, and no continuation can follow because the
	// continuation loop lives inside the iterator consumed here. Firing from a generator
	// defer instead would run after the turn context is cancelled and hand the chain a
	// context that is already expired.
	//
	// attempted guards the pre-stream failures: a fallback backend that will not load, or a
	// chain in which every backend was skipped as failed-until-reset, never ran a turn, so
	// there is no terminal turn state to report. Aside turns are excluded by construction,
	// because asideInternal drives no fallback walk.
	turnStart := time.Now()
	var (
		attempted      bool
		terminalErr    error
		consumerStop   bool
		sawBudgetLimit bool
		servedLevel    *RuntimeConfig
	)
	defer func() {
		if !attempted {
			return
		}
		classify := terminalErr
		if consumerStop {
			classify = errTurnConsumerStopped
		}
		event, reason := turnCompletionReason(classify, ctx.Err(), sawBudgetLimit)
		payload := TurnCompletionPayload{
			AgentID:    agentID,
			AgentDir:   primary.AgentDir,
			Event:      event,
			Reason:     reason,
			DurationMs: time.Since(turnStart).Milliseconds(),
		}
		if servedLevel != nil {
			payload.Backend = servedLevel.Endpoint + "/" + servedLevel.Model
		}
		if classify != nil {
			payload.Error = classify.Error()
		}
		runTurnCompletionHook(ctx, primary.AgentDir, payload)
	}()
	for level, levelCfg := range chain {
		// Skip a backend that a previous turn's 429 marked failed-until-reset: retrying it
		// now would burn a whole turn on a quota that is provably still exhausted.
		if s.backendFailedUntilReset(levelCfg) {
			for _, fn := range onWarnings {
				if fn != nil {
					fn(fmt.Sprintf("skipping backend %s/%s: usage limit not yet reset", levelCfg.Endpoint, levelCfg.Model))
				}
			}
			continue
		}

		fa := primary
		if level > 0 {
			var err error
			fa, err = load(levelCfg)
			if err != nil {
				yield("", fmt.Errorf("failed to load fallback backend %q for agent %q: %w", levelCfg.Endpoint, agentID, err))
				return
			}
		}

		// Turn watchdog: an overall per-level deadline bounding this backend attempt.
		// The level's stream runs on its own goroutine and the walk selects on the
		// deadline, so a stream that never terminates cannot hold the turn (and the
		// session lock) hostage: the deadline wins and fails the level with a named
		// error naming the backend. If the stream respects its context the goroutine
		// exits with it; a truly context-deaf stream leaves its goroutine behind until
		// the stream dies on its own - the turn and the lock are already released, which
		// is the guarantee the watchdog exists to provide.
		deadline := levelCfg.TurnDeadline()
		levelCtx, levelCancel := context.WithTimeout(ctx, deadline)
		defer levelCancel()

		type levelItem struct {
			chunk string
			err   error
		}
		attempted = true
		servedLevel = levelCfg
		items := make(chan levelItem, 16)
		go func() {
			defer close(items)
			for chunk, err := range yieldStream(fa, level, levelCtx) {
				select {
				case items <- levelItem{chunk: chunk, err: err}:
				case <-levelCtx.Done():
					return
				}
			}
		}()

		var yieldedText bool
		descend := false
		levelDone := false
		for !levelDone {
			select {
			case <-levelCtx.Done():
				lastErr = turnWatchdogError(levelCtx, levelCfg)
				if !yieldedText && IsQualifyingFallbackError(lastErr) && level+1 < len(chain) {
					descend = true
				} else {
					terminalErr = lastErr
					yield("", lastErr)
					return
				}
				levelDone = true
			case it, ok := <-items:
				if !ok {
					// Iterator returned without an error: the turn completed on this level.
					levelDone = true
					break
				}
				if it.err != nil {
					if _, ok := detectContextOverflow(it.err); ok {
						terminalErr = it.err
						yield("", it.err)
						return
					}
					// A deadline that fired while the stream was winding down names the
					// watchdog, not the raw context error, so the terminal state stays loud
					// and backend-attributed.
					if errors.Is(levelCtx.Err(), context.DeadlineExceeded) {
						lastErr = turnWatchdogError(levelCtx, levelCfg)
					} else {
						lastErr = it.err
					}
					// Record the failed-until window on a rate-limit failure so the NEXT turn
					// skips this backend instead of waiting for another fresh 429 (semantics 3,
					// v1 in-memory). Reset metadata wins when the provider supplies it; a plain
					// rate-limit 429 without a reset body seeds a short default window.
					s.markFailedUntilIfRateLimit(levelCfg, lastErr, level+1 < len(chain))
					if !yieldedText && IsQualifyingFallbackError(lastErr) && level+1 < len(chain) {
						// Zero-text mid-turn failover (semantics 1): nothing was emitted, so re-running
						// the turn from scratch on the fallback is clean - no frankenstein risk.
						descend = true
					} else {
						// Text was already emitted: never swap backends mid-stream (frankenstein guard).
						// Surface the failure with an annotated warning naming the backend and, when known,
						// its quota reset time so the operator/agent knows the next turn will skip it.
						if IsQualifyingFallbackError(lastErr) {
							warn := fmt.Sprintf("backend %s/%s failed mid-turn: %v", levelCfg.Endpoint, levelCfg.Model, lastErr)
							if resetAt, ok := ParseQuotaResetHint(lastErr); ok {
								warn += fmt.Sprintf("; usage limit reached, resets %s", resetAt.Format("2006-01-02 15:04:05"))
							}
							for _, fn := range onWarnings {
								if fn != nil {
									fn(warn)
								}
							}
						}
						terminalErr = lastErr
						yield("", lastErr)
						return
					}
					levelDone = true
				} else {
					if it.chunk != "" {
						yieldedText = true
					}
					if strings.Contains(it.chunk, autoContinuationBudgetExhaustedNotice) {
						sawBudgetLimit = true
					}
					if !yield(it.chunk, nil) {
						consumerStop = true
						return
					}
				}
			}
		}
		if !descend {
			return
		}

		// Warn which backend failed and which fallback engaged, then retry next level.
		next := chain[level+1]
		warn := fmt.Sprintf("backend %s/%s failed: %v; falling back to %s/%s", levelCfg.Endpoint, levelCfg.Model, lastErr, next.Endpoint, next.Model)
		for _, fn := range onWarnings {
			if fn != nil {
				fn(warn)
			}
		}
	}
	// Chain exhausted: the last error was qualifying but every fallback failed (or all were
	// skipped as failed-until-reset).
	if ctx.Err() != nil {
		yield("", ctx.Err())
		return
	}
	if lastErr != nil {
		yield("", fmt.Errorf("all runtime fallback backends failed for agent %q; last error: %w", agentID, lastErr))
		return
	}
	yield("", fmt.Errorf("no runtime backend available for agent %q: all backends were skipped as failed-until-reset", agentID))
}

// turnWatchdogError names the terminal state for a level whose stream did not terminate
// within the turn deadline. It is deliberately qualifying (it carries "deadline
// exceeded"), so a zero-text wedge descends to the fallback like any other qualifying
// failure; a level cancelled for another reason (client cancel) surfaces the plain
// context error instead.
func turnWatchdogError(levelCtx context.Context, cfg *RuntimeConfig) error {
	if errors.Is(levelCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("turn watchdog: deadline exceeded on backend %s/%s (stream did not terminate within %v; named terminal state, session lock released)", cfg.Endpoint, cfg.Model, cfg.TurnDeadline())
	}
	return levelCtx.Err()
}

// generateTurnStreamImpl loads the folder agent and generates the assistant turn yielding text chunks as they arrive.
// Holds the session lock for the entire duration of the stream.
//
// workspaceDir, when non-empty, is the workspace root the turn runs against
// (per-request override for the stdio service mode); empty defaults to the
// SDK's configured workspace.
func (s *AgentSDK) generateTurnStreamImpl(ctx context.Context, agentID string, onWarning ...func(string)) iter.Seq2[string, error] {
	return s.generateTurnStreamImplWorkspace(ctx, "", agentID, onWarning...)
}

func (s *AgentSDK) generateTurnStreamImplWorkspace(ctx context.Context, workspaceDir, agentID string, onWarning ...func(string)) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if agentID == "" {
			yield("", errAgentIDRequired)
			return
		}

		a2aMeta, err := ValidateAgentTargetContext(ctx, agentID)
		if err != nil {
			yield("", err)
			return
		}

		agentDir := s.AgentDir(agentID)
		if workspaceDir != "" {
			agentDir = filepath.Join(workspaceDir, agentID)
		}
		lock, err := AcquireSessionLockContext(ctx, agentDir)
		if err != nil {
			yield("", fmt.Errorf("failed to acquire session lock: %w", err))
			return
		}
		defer lock.Release()

		turnCtx, cancel := context.WithCancel(ctx)
		defer registerInFlightTurn(agentID, cancel)()

		if testHookTurnPreGenerate != nil {
			testHookTurnPreGenerate(agentID, "")
		}

		wsDir := s.WorkspaceDir
		if workspaceDir != "" {
			wsDir = workspaceDir
		}
		hookEnv := s.popLastHookEnv(agentID)
		primary, err := LoadFolderAgentWithHookEnvWithSink(wsDir, agentID, a2aMeta, hookEnv, s.MaxToolTurns, toolEventsFromCtx(turnCtx), s.CommandTimeoutSeconds)
		if err != nil {
			yield("", fmt.Errorf("failed to load agent %q: %w", agentID, err))
			return
		}
		chain := primary.RuntimeConfig.FallbackChain()

		load := func(cfg *RuntimeConfig) (*FolderAgent, error) {
			return loadFolderAgentFromRuntime(primary.AgentDir, wsDir, agentID, a2aMeta, hookEnv, cfg, primary.DotEnv, s.MaxToolTurns, primary.ToolEvents, s.CommandTimeoutSeconds)
		}
		s.runTurnWithRuntimeFallback(turnCtx, agentID, primary, chain, load,
			func(fa *FolderAgent, level int, streamCtx context.Context) iter.Seq2[string, error] {
				if level > 0 {
					return fa.GenerateTurnStreamResumable(streamCtx)
				}
				return fa.GenerateTurnStream(streamCtx)
			},
			onWarning, yield)
	}
}

// GenerateTurnStream satisfies agentv1.AgentServiceServer (D112 Phase 2 canary). It runs
// the continue-only generation path and pushes each text chunk onto the in-process server
// stream. Turn-level warnings (runtime fallback engaged/skipped, turn watchdog) ride the
// stream as warning responses; no user-message hooks run on a continue-only turn.
// Cancellation flows through stream.Context().
func (s *AgentSDK) GenerateTurnStream(req *agentv1.GenerateTurnStreamRequest, stream grpc.ServerStreamingServer[agentv1.GenerateTurnStreamResponse]) error {
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	wsDir := ""
	if req != nil {
		wsDir = req.GetWorkspaceDir()
	}
	sink := NewToolEventSink()
	sink.SetSeqAlloc(func() int64 {
		seq, err := NextSeq(s.AgentDir(agentID))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to allocate sequence number for tool event (agent %s): %v\n", agentID, err)
		}
		return seq
	})
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	ctx = withToolEvents(ctx, sink)

	// Turn-level warnings (fallback engaged/skipped, turn watchdog) are surfaced on the
	// stream as warning responses, the same shape as the add-and-generate path.
	warnings := make(chan string, 16)
	onWarning := func(w string) {
		select {
		case warnings <- w:
		case <-ctx.Done():
		}
	}

	// M1 liveness: the impl iterator is pulled on its own goroutine so the handler can select
	// on sink.Notify() while a tool is still running. ADK yields nothing between the model
	// response carrying the functionCall and tool completion, so a between-chunks drain alone
	// would defer the announce until the tool finishes (announce ordering). The push signal wakes the
	// handler immediately; the handler is the ONLY goroutine that sends on the stream.
	type genItem struct {
		chunk string
		err   error
	}
	items := make(chan genItem, 8)
	go func() {
		defer close(items)
		defer func() {
			if r := recover(); r != nil {
				if IsUnrecoverable(r) {
					fmt.Fprintf(os.Stderr, "wackypub: fatal unrecoverable panic in GenerateTurnStream for agent %s: %v\n", agentID, r)
					panic(r)
				}
				stack := debug.Stack()
				fmt.Fprintf(os.Stderr, "wackypub: recovered panic in GenerateTurnStream for agent %s: %v\n%s\n", agentID, r, stack)
				select {
				case items <- genItem{err: status.Errorf(codes.Internal, "panic during turn generation: %v", r)}:
				case <-ctx.Done():
				}
			}
		}()
		for chunk, err := range s.generateTurnStreamImplWorkspace(ctx, wsDir, agentID, onWarning) {
			select {
			case items <- genItem{chunk: chunk, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sink.Notify():
			if err := sendGenToolEvents(stream, sink.Drain()); err != nil {
				return err
			}
		case w := <-warnings:
			if w == "" {
				continue
			}
			if err := stream.Send(&agentv1.GenerateTurnStreamResponse{Warning: w}); err != nil {
				return err
			}
		case it, ok := <-items:
			if !ok {
				// Generator finished: drain any remaining warnings (ok-form handles the closed
				// channel - a closed channel is always ready, so single-value receive would spin)
				// then flush pending tool events and return.
				for {
					select {
					case w, ok2 := <-warnings:
						if !ok2 {
							if events := sink.Drain(); len(events) > 0 {
								if err := sendGenToolEvents(stream, events); err != nil {
									return err
								}
							}
							return nil
						}
						if w != "" {
							if err := stream.Send(&agentv1.GenerateTurnStreamResponse{Warning: w}); err != nil {
								return err
							}
						}
					default:
						// No more warnings pending (not yet closed): flush events, return.
						if events := sink.Drain(); len(events) > 0 {
							if err := sendGenToolEvents(stream, events); err != nil {
								return err
							}
						}
						return nil
					}
				}
			}
			if it.err != nil {
				return it.err
			}
			// Drain before text send: tool events are flush boundaries (coalescing
			// invariant), so any events recorded before this chunk ship ahead of it.
			if events := sink.Drain(); len(events) > 0 {
				if err := sendGenToolEvents(stream, events); err != nil {
					return err
				}
			}
			if it.chunk == "" {
				continue
			}
			if err := stream.Send(&agentv1.GenerateTurnStreamResponse{Text: it.chunk}); err != nil {
				return err
			}
		}
	}
}

// toolEventIsAnnounce reports whether a ToolEvent is the announce (tool_call) half of the
// pair rather than the outcome (tool_call_update). Live announces have empty Status; denied
// announces carry Status=denied plus the Denied flag, so both are announce-shaped.
func toolEventIsAnnounce(ev ToolEvent) bool {
	return ev.Status == "" || ev.Denied
}

// sendGenToolEvents sends drained tool events as tool_call / tool_call_update responses.
func sendGenToolEvents(stream grpc.ServerStreamingServer[agentv1.GenerateTurnStreamResponse], events []ToolEvent) error {
	for _, ev := range events {
		resp := &agentv1.GenerateTurnStreamResponse{}
		if toolEventIsAnnounce(ev) {
			resp.ToolCall = &agentv1.ToolCall{CallId: ev.CallID, ToolName: ev.ToolName, ArgsSummary: ev.ArgsSummary, Denied: ev.Denied}
		} else {
			resp.ToolCallUpdate = &agentv1.ToolCallUpdate{CallId: ev.CallID, ToolName: ev.ToolName, Status: ev.Status, ResultBytes: ev.ResultBytes, ResultHead: ev.ResultHead, ResultRef: ev.ResultRef}
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
	return nil
}

// GenerateTurn satisfies agentv1.AgentServiceServer (D112 Phase 2). It is the non-streaming
// proto twin of GenerateTurnStream: same generation path, complete assistant text returned.
func (s *AgentSDK) GenerateTurn(ctx context.Context, req *agentv1.GenerateTurnRequest) (*agentv1.GenerateTurnResponse, error) {
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	wsDir := ""
	if req != nil {
		wsDir = req.GetWorkspaceDir()
	}
	text, err := s.generateTurnImplWorkspace(ctx, wsDir, agentID)
	if err != nil {
		return nil, err
	}
	return &agentv1.GenerateTurnResponse{Text: text}, nil
}

// generateTurnImpl loads the folder agent, checks for compaction, generates the next assistant turn,
// and returns the full assistant text joined across chunks with \n\n.
func (s *AgentSDK) generateTurnImpl(ctx context.Context, agentID string) (string, error) {
	return s.generateTurnImplWorkspace(ctx, "", agentID)
}

func (s *AgentSDK) generateTurnImplWorkspace(ctx context.Context, workspaceDir, agentID string) (string, error) {
	var chunks []string
	for chunk, err := range s.generateTurnStreamImplWorkspace(ctx, workspaceDir, agentID) {
		if err != nil {
			return "", err
		}
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
	}
	if len(chunks) == 0 {
		return "", fmt.Errorf("received empty response from agent")
	}
	return strings.Join(chunks, "\n\n"), nil
}

// addAndGenerateTurnStreamImpl atomically appends a user message and yields assistant
// response chunks as they arrive under a single lock. Hook warnings are surfaced via the
// optional onWarning callback(s) rather than emitted into the text stream.
func (s *AgentSDK) addAndGenerateTurnStreamImpl(ctx context.Context, agentID string, userMessage string, onWarning ...func(string)) iter.Seq2[string, error] {
	return s.addAndGenerateTurnStreamImplWorkspace(ctx, "", agentID, userMessage, false, nil, nil, onWarning...)
}

// addAndGenerateTurnStreamImplWorkspace is addAndGenerateTurnStreamImpl against an
// explicit workspace root; empty workspaceDir falls back to the SDK default.
// hasWarningSink reports whether the caller handed us somewhere to put hook warnings.
func hasWarningSink(fns []func(string)) bool {
	for _, fn := range fns {
		if fn != nil {
			return true
		}
	}
	return false
}

// logHookWarnings writes hook warnings to stderr, the only channel that survives when no
// caller asked for them and the only one the stdio transport will not read as protocol data.
func logHookWarnings(agentID string, warnings []string) {
	for _, w := range warnings {
		log.Printf("hook warning for agent %q: %s", agentID, w)
	}
}

func (s *AgentSDK) addAndGenerateTurnStreamImplWorkspace(ctx context.Context, workspaceDir, agentID, userMessage string, reportWaiting bool, onWaiting func(ahead int), onStarted func(), onWarning ...func(string)) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if agentID == "" {
			yield("", errAgentIDRequired)
			return
		}
		if userMessage == "" {
			yield("", fmt.Errorf("userMessage cannot be empty"))
			return
		}

		a2aMeta, err := ValidateAgentTargetContext(ctx, agentID)
		if err != nil {
			yield("", err)
			return
		}

		agentDir := s.AgentDir(agentID)
		if workspaceDir != "" {
			agentDir = filepath.Join(workspaceDir, agentID)
		}
		if err := os.MkdirAll(agentDir, 0755); err != nil {
			yield("", fmt.Errorf("failed to create agent directory %s: %w", agentDir, err))
			return
		}

		var waitFn []func(int)
		if reportWaiting && onWaiting != nil {
			waitFn = []func(int){onWaiting}
		}
		lock, err := AcquireSessionLockContext(ctx, agentDir, waitFn...)
		if err != nil {
			yield("", fmt.Errorf("failed to acquire session lock: %w", err))
			return
		}
		if reportWaiting && onStarted != nil {
			onStarted()
		}
		defer lock.Release()

		turnCtx, cancel := context.WithCancel(ctx)
		defer registerInFlightTurn(agentID, cancel)()

		if testHookTurnPreGenerate != nil {
			testHookTurnPreGenerate(agentID, userMessage)
		}
		if os.Getenv("WACKYPUB_FAULT_INJECT") != "" {
			switch os.Getenv("WACKYPUB_FAULT_INJECT") {
			case "turn_panic":
				if userMessage == "__FAULT_INJECT_PANIC__" {
					panic("fault injected: simulated turn panic")
				}
			case "turn_unrecoverable":
				if userMessage == "__FAULT_INJECT_UNRECOVERABLE__" {
					panic(MarkUnrecoverable("fault injected: unrecoverable state corruption"))
				}
			}
		}

		// Run hooks on userMessage
		// hook failures arrive as warnings; RunHookChain returns a nil error by
		// construction (every path funnels through emitWarning), so there is no error to check.
		finalMsg, hookEnv, warnings, _ := RunUserMessageHooksWithContext(turnCtx, agentDir, userMessage)

		if hasWarningSink(onWarning) {
			for _, w := range warnings {
				for _, fn := range onWarning {
					if fn != nil {
						fn(w)
					}
				}
			}
		} else {
			// Nobody to hand the warnings to, so returning them is losing them.
			// stderr is the channel the stdio transport cannot mistake for data.
			logHookWarnings(agentID, warnings)
		}

		if turnCtx.Err() != nil {
			yield("", turnCtx.Err())
			return
		}

		// 1. Append User Turn
		if err := AppendSessionTurn(agentDir, "user", finalMsg); err != nil {
			yield("", fmt.Errorf("failed to append user turn: %w", err))
			return
		}

		// 2. Load Folder Agent & Stream Assistant Turn, walking the runtime fallback chain.
		// The user turn is already appended above; fallback levels only re-run generation
		// against the same session, never re-append the user message.
		wsDir := s.WorkspaceDir
		if workspaceDir != "" {
			wsDir = workspaceDir
		}
		primary, err := LoadFolderAgentWithHookEnvWithSink(wsDir, agentID, a2aMeta, hookEnv, s.MaxToolTurns, toolEventsFromCtx(turnCtx), s.CommandTimeoutSeconds)
		if err != nil {
			yield("", fmt.Errorf("failed to load agent %q: %w", agentID, err))
			return
		}
		chain := primary.RuntimeConfig.FallbackChain()

		load := func(cfg *RuntimeConfig) (*FolderAgent, error) {
			return loadFolderAgentFromRuntime(primary.AgentDir, wsDir, agentID, a2aMeta, hookEnv, cfg, primary.DotEnv, s.MaxToolTurns, primary.ToolEvents, s.CommandTimeoutSeconds)
		}
		s.runTurnWithRuntimeFallback(turnCtx, agentID, primary, chain, load,
			func(fa *FolderAgent, level int, streamCtx context.Context) iter.Seq2[string, error] {
				if level > 0 {
					return fa.GenerateTurnStreamResumable(streamCtx)
				}
				return fa.GenerateTurnStream(streamCtx)
			},
			onWarning, yield)
	}
}

// AsideUsage carries the token counts billed to an aside turn. Returned as metadata only;
// aside never writes usage into session state (the caller may bill externally).
type asideUsage struct {
	PromptTokens     int32
	CandidatesTokens int32
	TotalTokens      int32
}

// AsideTurnResult is the completed aside: the streamed answer's full text, tool denials, and
// usage metadata. Nothing about the aside is persisted anywhere.
type asideTurnResult struct {
	Text        string
	Warnings    []string
	ToolDenials int64
	// ToolEvents carries the denied-only tool events emitted during the aside fork (stream
	// visibility; never persisted - the aside side-effect contract).
	ToolEvents []ToolEvent
	Usage      asideUsage
}

// AsideTurnStream answers a one-shot question against a FORKED in-memory copy of the agent's
// session (D45 disposable-session shape): system prompt + persistent-memory turn + session
// history + the question as the final user turn. The aside model sees the agent's tools
// (cache-prefix identity preserved) but tool INVOCATION is denied via the compaction deny
// machinery - a functionCall emits a completable denial, never an execution.
//
// Side-effect contract (side-effect contract): NOTHING persists. No session lock is taken (copy-on-read
// snapshot, never the exclusive turn lock, so a live turn is never blocked), no session.jsonl
// append, no MEMORY.md update, no scratchpad writes, no workspace git/trace events, no
// post-turn hooks, no compaction self-trigger. Usage is returned as metadata only.
//
// It is an iterator factory whose asideResult out-param lets callers iterating the stream
// inspect denials/usage after the loop without a second round trip. The workspace is
// explicit so the RPC surface can honor request workspace_dir overrides without copying
// the SDK struct, which carries a mutex.
func (s *AgentSDK) asideTurnStreamWithResultWorkspace(ctx context.Context, workspaceDir, agentID, question string, asideResult *asideTurnResult, onWarning ...func(string)) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		// asideInternal reports every failure through yield before returning it, so the
		// consumer has already seen it and the return value is a duplicate signal.
		_ = asideInternal(s, ctx, workspaceDir, agentID, question, asideResult, onWarning, yield)
	}
}

// asideInternal implements the aside fork-and-run. It is an iterator body factory shared by
// the streaming and non-streaming surfaces. asideResult (optional) is filled with tool
// denial count and usage metadata after the run - metadata only, never persisted.
//
// Order of operations (all read-only on the main agent):
//  1. Validate agent + A2A allowlist/cycle check (same gate as prompt). NO session lock.
//  2. Load the folder agent (system prompt, model, tools, runtime) - read-only.
//  3. Snapshot session.jsonl + MEMORY.md under copy-on-read.
//  4. Fork into session.InMemoryService using the D45 shape (memory turn + cleaned history).
//  5. Build an aside-scoped agent with tool invocation denied and its own usage tracker.
//  6. Run the runner over the in-memory fork (never FileSessionService), stream text.
//  7. Nothing written: no AppendSessionTurn, no ReadMemoryFile+write, no scratchpad, no git.
func asideInternal(s *AgentSDK, ctx context.Context, workspaceDir, agentID, question string, asideResult *asideTurnResult, onWarning []func(string), yield func(string, error) bool) error {
	if agentID == "" {
		yield("", errAgentIDRequired)
		return errAgentIDRequired
	}
	if question == "" {
		yield("", fmt.Errorf("question cannot be empty"))
		return fmt.Errorf("question cannot be empty")
	}

	a2aMeta, err := ValidateAgentTargetContext(ctx, agentID)
	if err != nil {
		yield("", err)
		return err
	}

	agentDir := filepath.Join(workspaceDir, agentID)
	if !pathExists(agentDir) {
		yield("", fmt.Errorf("agent directory %s does not exist", agentDir))
		return fmt.Errorf("agent directory %s does not exist", agentDir)
	}
	// NO AcquireSessionLock: aside must never block a live turn (lock discipline). The
	// snapshot below is a copy-on-read of whatever the file currently contains.

	fa, err := LoadFolderAgentWithHookEnv(workspaceDir, agentID, a2aMeta, nil, s.MaxToolTurns, s.CommandTimeoutSeconds)
	if err != nil {
		yield("", fmt.Errorf("failed to load agent %q: %w", agentID, err))
		return err
	}

	// Copy-on-read snapshot: session history + persistent memory.
	sessionTurns, err := ReadSessionTurns(agentDir)
	if err != nil {
		yield("", fmt.Errorf("failed to read session for aside: %w", err))
		return err
	}
	memContent, _ := ReadMemoryFile(agentDir)
	memTurnText := FormatPersistentMemoryTurn(memContent)
	memTurn := genai.NewContentFromText(memTurnText, "user")
	seedContents := CleanSessionTurns(append([]*genai.Content{memTurn}, sessionTurns...))
	// The aside question rides as the final user turn in the fork - the same shape a real
	// addAndGenerate would produce, minus any persistence.
	seedContents = append(seedContents, genai.NewContentFromText(question, "user"))

	asideSessionID := agentID + "-aside"
	sessionSvc := session.InMemoryService()
	createResp, err := sessionSvc.Create(ctx, &session.CreateRequest{
		AppName:   "wackypub",
		UserID:    "user",
		SessionID: asideSessionID,
	})
	if err != nil {
		yield("", fmt.Errorf("failed to create aside session: %w", err))
		return err
	}
	for i, c := range seedContents {
		evt := session.NewEvent(ctx, fmt.Sprintf("aside_seed_%d", i))
		evt.Content = c
		if c.Role == "model" {
			evt.Author = agentID
		} else {
			evt.Author = "user"
		}
		if err := sessionSvc.AppendEvent(ctx, createResp.Session, evt); err != nil {
			yield("", fmt.Errorf("failed to seed aside session: %w", err))
			return err
		}
	}

	// Aside-scoped agent: same prompt/model/tools (cache prefix identical), but tool
	// invocation denied via the #50 deny machinery; fresh tracker for usage metadata only.
	var denials int64
	tracker := &TurnUsageTracker{}
	// Aside is denied-only for tool visibility: the fork never executes tools, but it still
	// emits tool_call announce + denied update events so clients see the denials uniformly.
	// The sink is deliberately journal-free - asides never persist (side-effect
	// contract), so the events are stream-visible only.
	asideSink := NewToolEventSink()
	asideAgent, err := BuildADKAgentWithConfigAndTrackerForCompactionWithSink(fa.AgentID, fa.SystemPrompt, fa.MaxToolTurns, fa.RuntimeConfig, fa.Model, fa.AgentDir, tracker, &denials, asideSink, fa.Tools...)
	if err != nil {
		yield("", fmt.Errorf("failed to build aside agent for %q: %w", agentID, err))
		return err
	}

	// Runtime fallback chain walk, same semantics as turns and compaction: attempt the
	// primary level first (the asideAgent just built); descend on a qualifying error ONLY
	// before any text was yielded (frankenstein guard - an aside that already streamed a
	// partial answer must not swap providers mid-answer). Failed-until-reset backends are
	// skipped, quota-reset hints are recorded, and the level that served determines the
	// usage/tool-denial figures reported in asideResult.
	asideLoader := func(cfg *RuntimeConfig) (agent.Agent, *int64, error) {
		if cfg == nil || cfg == fa.RuntimeConfig {
			return asideAgent, &denials, nil
		}
		fallbackModel, err := newModelForRuntime(ctx, cfg, agentID, fa.DotEnv)
		if err != nil {
			return nil, nil, err
		}
		var fbDenials int64
		fb, err := BuildADKAgentWithConfigAndTrackerForCompactionWithSink(fa.AgentID, fa.SystemPrompt, fa.MaxToolTurns, cfg, fallbackModel, fa.AgentDir, tracker, &fbDenials, asideSink, fa.Tools...)
		if err != nil {
			return nil, nil, err
		}
		return fb, &fbDenials, nil
	}

	// asideSink is shared across levels: the drain below reflects the serving level's
	// events only (only that level's runner runs after a descend completes).
	var yieldedText bool
	var servedDenials *int64 = &denials
	asideChain := []*RuntimeConfig{fa.RuntimeConfig}
	if fa.RuntimeConfig != nil {
		asideChain = fa.RuntimeConfig.FallbackChain()
	}
	for level, levelCfg := range asideChain {
		if backendFailedUntilReset(levelCfg) {
			for _, fn := range onWarning {
				if fn != nil {
					fn(fmt.Sprintf("skipping backend %s for aside: usage limit not yet reset", backendName(levelCfg)))
				}
			}
			if level+1 == len(asideChain) {
				skipErr := fmt.Errorf("all aside backends were skipped as failed-until-reset")
				yield("", skipErr)
				return skipErr
			}
			continue
		}
		levelAgent, denialsPtr, err := asideLoader(levelCfg)
		if err != nil {
			yield("", fmt.Errorf("failed to build aside agent for level %s: %w", backendName(levelCfg), err))
			return err
		}
		servedDenials = denialsPtr
		descend := false
		r, err := runner.New(runner.Config{
			AppName:        "wackypub",
			Agent:          levelAgent,
			SessionService: sessionSvc,
		})
		if err != nil {
			yield("", fmt.Errorf("failed to create aside runner: %w", err))
			return err
		}

		for event, err := range r.Run(ctx, "user", asideSessionID, nil, agent.RunConfig{}) {
			if err != nil {
				s.markFailedUntilIfRateLimit(levelCfg, err, level+1 < len(asideChain))
				if !yieldedText && IsQualifyingFallbackError(err) && level+1 < len(asideChain) {
					for _, fn := range onWarning {
						if fn != nil {
							fn(fmt.Sprintf("aside backend %s failed: %v; falling back to %s", backendName(levelCfg), err, backendName(asideChain[level+1])))
						}
					}
					descend = true
					break
				}
				yield("", fmt.Errorf("aside generation failed on %s: %w", backendName(levelCfg), err))
				return err
			}
			if event == nil {
				continue
			}
			if text := ExtractTextFromEvent(event); text != "" {
				yieldedText = true
				if !yield(text, nil) {
					return nil
				}
			}
		}
		if ctx.Err() != nil {
			yield("", ctx.Err())
			return ctx.Err()
		}
		if !descend {
			// Success (or text was produced): the current level served the answer.
			break
		}
		// descend: a qualifying zero-text error sent us to the NEXT level - continue the
		// chain exactly like runTurnWithRuntimeFallback.
	}
	if asideResult != nil {
		asideResult.ToolEvents = asideSink.Drain()
		if servedDenials != nil {
			asideResult.ToolDenials = atomic.LoadInt64(servedDenials)
		}
		tracker.mu.Lock()
		asideResult.Usage.PromptTokens = tracker.LastPromptTokens
		asideResult.Usage.CandidatesTokens = tracker.LastCandidatesTokens
		asideResult.Usage.TotalTokens = tracker.LastTotalTokens
		tracker.mu.Unlock()
	}
	return nil
}

// GenerateTurnResult contains the assistant response text and any hook warnings (D87).
type GenerateTurnResult struct {
	Text     string   `json:"text"`
	Warnings []string `json:"warnings,omitempty"`
}

// addAndGenerateTurnImpl atomically appends a user message and generates the assistant
// response under a single lock. Hook warnings are collected and returned on GenerateTurnResult.
func (s *AgentSDK) addAndGenerateTurnImpl(ctx context.Context, agentID string, userMessage string) (*GenerateTurnResult, error) {
	return s.addAndGenerateTurnImplWorkspace(ctx, "", agentID, userMessage)
}

func (s *AgentSDK) addAndGenerateTurnImplWorkspace(ctx context.Context, workspaceDir, agentID, userMessage string) (*GenerateTurnResult, error) {
	var warnings []string
	var chunks []string
	for chunk, err := range s.addAndGenerateTurnStreamImplWorkspace(ctx, workspaceDir, agentID, userMessage, false, nil, nil, func(w string) {
		warnings = append(warnings, w)
	}) {
		if err != nil {
			return nil, err
		}
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("received empty response from agent")
	}
	return &GenerateTurnResult{
		Text:     strings.Join(chunks, "\n\n"),
		Warnings: warnings,
	}, nil
}

// AddAndGenerateTurnStream satisfies agentv1.AgentServiceServer (D112 Phase 2 canary). It
// atomically appends the user message, runs generation, and pushes streamed units - a text
// chunk or a hook warning carried on a response with warning set - onto the in-process
// server stream. The variadic Go-only onWarning callback is transcribed onto the stream as
// warning-bearing responses so consumers without callbacks can still see hook warnings.
func (s *AgentSDK) AddAndGenerateTurnStream(req *agentv1.AddAndGenerateTurnStreamRequest, stream grpc.ServerStreamingServer[agentv1.AddAndGenerateTurnStreamResponse]) error {
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	userMsg := ""
	if req != nil {
		userMsg = req.GetUserMessage()
	}
	wsDir := ""
	if req != nil {
		wsDir = req.GetWorkspaceDir()
	}
	sink := NewToolEventSink()
	sink.SetSeqAlloc(func() int64 {
		seq, err := NextSeq(s.AgentDir(agentID))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to allocate sequence number for tool event (agent %s): %v\n", agentID, err)
		}
		return seq
	})
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	ctx = withToolEvents(ctx, sink)
	if req != nil && req.GetA2AMetadata() != nil {
		ctx = WithA2AMetadata(ctx, ProtoToA2AMetadata(req.GetA2AMetadata()))
	}

	// M1 liveness: same push-path shape as GenerateTurnStream. Warnings flow on their own
	// channel (the generator goroutine must never send on the grpc stream - it is not safe
	// for concurrent Send; the handler is the single sender).
	type waitSignal struct {
		started bool
		ahead   int
	}
	type aagItem struct {
		chunk string
		err   error
		sig   *waitSignal
	}
	items := make(chan aagItem, 8)
	warnings := make(chan string, 8)
	// Signals travel on the same channel as chunks, in the order the
	// impl emits them, so started always precedes the first text.
	onWaiting := func(ahead int) {
		select {
		case items <- aagItem{sig: &waitSignal{ahead: ahead}}:
		case <-ctx.Done():
		}
	}
	onStarted := func() {
		select {
		case items <- aagItem{sig: &waitSignal{started: true}}:
		case <-ctx.Done():
		}
	}
	go func() {
		defer close(items)
		defer close(warnings)
		defer func() {
			if r := recover(); r != nil {
				if IsUnrecoverable(r) {
					fmt.Fprintf(os.Stderr, "wackypub: fatal unrecoverable panic in AddAndGenerateTurnStream for agent %s: %v\n", agentID, r)
					panic(r)
				}
				stack := debug.Stack()
				fmt.Fprintf(os.Stderr, "wackypub: recovered panic in AddAndGenerateTurnStream for agent %s: %v\n%s\n", agentID, r, stack)
				select {
				case items <- aagItem{err: status.Errorf(codes.Internal, "panic during turn generation: %v", r)}:
				case <-ctx.Done():
				}
			}
		}()
		onWarning := func(w string) {
			if w == "" {
				return
			}
			select {
			case warnings <- w:
			case <-ctx.Done():
			}
		}
		for chunk, err := range s.addAndGenerateTurnStreamImplWorkspace(ctx, wsDir, agentID, userMsg, req.GetReportWaiting(), onWaiting, onStarted, onWarning) {
			select {
			case items <- aagItem{chunk: chunk, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}()

	// When the client opted in, started must be the first frame of the
	// turn: warnings and tool events wait on nil channels until it is sent.
	reportWaiting := req != nil && req.GetReportWaiting()
	startedSent := !reportWaiting
	for {
		var warnCh chan string
		var notifyCh <-chan struct{}
		if startedSent {
			warnCh = warnings
			notifyCh = sink.Notify()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notifyCh:
			if err := sendAAGToolEvents(stream, sink.Drain()); err != nil {
				return err
			}
		case w := <-warnCh:
			if w == "" {
				continue
			}
			if err := stream.Send(&agentv1.AddAndGenerateTurnStreamResponse{Warning: w}); err != nil {
				return err
			}
		case it, ok := <-items:
			if it.sig != nil {
				if it.sig.started {
					if err := stream.Send(&agentv1.AddAndGenerateTurnStreamResponse{Started: true}); err != nil {
						return err
					}
					startedSent = true
				} else if err := stream.Send(&agentv1.AddAndGenerateTurnStreamResponse{Waiting: true, Position: int32(it.sig.ahead)}); err != nil {
					return err
				}
				continue
			}
			if !ok {
				// Generator finished: drain any remaining warnings (ok-form handles the closed
				// channel - a closed channel is always ready, so single-value receive would spin)
				// then flush pending tool events and return.
				for {
					select {
					case w, ok2 := <-warnings:
						if !ok2 {
							if events := sink.Drain(); len(events) > 0 {
								if err := sendAAGToolEvents(stream, events); err != nil {
									return err
								}
							}
							return nil
						}
						if w != "" {
							if err := stream.Send(&agentv1.AddAndGenerateTurnStreamResponse{Warning: w}); err != nil {
								return err
							}
						}
					default:
						// No more warnings pending (not yet closed): flush events, return.
						if events := sink.Drain(); len(events) > 0 {
							if err := sendAAGToolEvents(stream, events); err != nil {
								return err
							}
						}
						return nil
					}
				}
			}
			if it.err != nil {
				return it.err
			}
			// Drain before text send: tool events are flush boundaries (coalescing
			// invariant), so any events recorded before this chunk ship ahead of it.
			if events := sink.Drain(); len(events) > 0 {
				if err := sendAAGToolEvents(stream, events); err != nil {
					return err
				}
			}
			if it.chunk == "" {
				continue
			}
			if err := stream.Send(&agentv1.AddAndGenerateTurnStreamResponse{Text: it.chunk}); err != nil {
				return err
			}
		}
	}
}

// sendAAGToolEvents sends drained tool events as tool_call / tool_call_update responses on
// the add-and-generate stream.
func sendAAGToolEvents(stream grpc.ServerStreamingServer[agentv1.AddAndGenerateTurnStreamResponse], events []ToolEvent) error {
	for _, ev := range events {
		resp := &agentv1.AddAndGenerateTurnStreamResponse{}
		if toolEventIsAnnounce(ev) {
			resp.ToolCall = &agentv1.ToolCall{CallId: ev.CallID, ToolName: ev.ToolName, ArgsSummary: ev.ArgsSummary, Denied: ev.Denied}
		} else {
			resp.ToolCallUpdate = &agentv1.ToolCallUpdate{CallId: ev.CallID, ToolName: ev.ToolName, Status: ev.Status, ResultBytes: ev.ResultBytes, ResultHead: ev.ResultHead, ResultRef: ev.ResultRef}
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
	return nil
}

// AddAndGenerateTurn satisfies agentv1.AgentServiceServer (D112 Phase 2). It is the
// non-streaming proto twin of AddAndGenerateTurnStream: appends the user message, runs the
// full generation, and returns the complete text plus collected hook warnings.
func (s *AgentSDK) AddAndGenerateTurn(ctx context.Context, req *agentv1.AddAndGenerateTurnRequest) (*agentv1.AddAndGenerateTurnResponse, error) {
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	userMsg := ""
	if req != nil {
		userMsg = req.GetUserMessage()
	}
	wsDir := ""
	if req != nil {
		wsDir = req.GetWorkspaceDir()
	}
	if req != nil && req.GetA2AMetadata() != nil {
		ctx = WithA2AMetadata(ctx, ProtoToA2AMetadata(req.GetA2AMetadata()))
	}
	result, err := s.addAndGenerateTurnImplWorkspace(ctx, wsDir, agentID, userMsg)
	if err != nil {
		return nil, err
	}
	return &agentv1.AddAndGenerateTurnResponse{
		Text:     result.Text,
		Warnings: result.Warnings,
	}, nil
}

// ListAgents implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) ListAgents(ctx context.Context, req *agentv1.ListAgentsRequest) (*agentv1.ListAgentsResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	ids, err := ListAgentIDs(wsDir)
	if err != nil {
		return nil, err
	}
	return &agentv1.ListAgentsResponse{
		AgentIds: ids,
	}, nil
}

// InspectAgent implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) InspectAgent(ctx context.Context, req *agentv1.InspectAgentRequest) (*agentv1.InspectAgentResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	agentDir := filepath.Join(wsDir, agentID)
	if _, err := os.Stat(agentDir); os.IsNotExist(err) {
		return &agentv1.InspectAgentResponse{
			AgentId:        agentID,
			AgentDir:       agentDir,
			AgentDirExists: false,
		}, nil
	}

	insp, err := InspectAgentDir(wsDir, agentID)
	if err != nil {
		return nil, err
	}

	resp := &agentv1.InspectAgentResponse{
		AgentId:              insp.AgentID,
		AgentDir:             insp.AgentDir,
		AgentDirExists:       insp.AgentDirExists,
		AgentsMdExists:       insp.AgentsMDExists,
		MemoryMdExists:       insp.MemoryMDExists,
		DotEnvExists:         insp.DotEnvExists,
		RuntimeJsonExists:    insp.RuntimeJSONExists,
		RuntimeJsonIsSymlink: insp.RuntimeJSONIsSymlink,
		RuntimeJsonResolved:  insp.RuntimeJSONResolved,
		RuntimeJsonValid:     insp.RuntimeJSONValid,
		RuntimeJsonError:     insp.RuntimeJSONError,
		SessionJsonlExists:   insp.SessionJSONLExists,
		SessionTurnCount:     int32(insp.SessionTurnCount),
		SessionCorruptLines:  int32(insp.SessionCorruptLines),
		AllowedAgentsExists:  insp.AllowedAgentsExists,
		AllowedAgents:        insp.AllowedAgents,
		ToolsDirExists:       insp.ToolsDirExists,
		DiscoveredTools:      insp.DiscoveredTools,
		ShadowedTools:        insp.ShadowedTools,
		SkillsDirExists:      insp.SkillsDirExists,
		DiscoveredSkills:     insp.DiscoveredSkills,
		ShadowedSkills:       insp.ShadowedSkills,
	}

	return resp, nil
}

// ReadSession implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) ReadSession(ctx context.Context, req *agentv1.ReadSessionRequest) (*agentv1.ReadSessionResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	agentDir := filepath.Join(wsDir, agentID)
	// ReadPersistedTurns (not ReadSessionTurns): the persisted form carries the #65
	// monotonic sequence number added by the watch protocol, and the bot-side cursor
	// relies on it - a Seq that is always 0 would drop every turn from the client's
	// view and make the session look permanently empty.
	turns, err := ReadPersistedTurns(agentDir)
	if err != nil {
		return nil, err
	}
	// Incremental read: clients pass the seq of their newest synced turn and get
	// only what is newer, keeping sync traffic proportional to the delta instead
	// of the whole (often image-heavy) session.
	if after := req.GetAfterSeq(); after > 0 {
		kept := turns[:0]
		for _, t := range turns {
			if t.Seq > after {
				kept = append(kept, t)
			}
		}
		turns = kept
	}

	var protoTurns []*agentv1.SessionTurn
	for _, t := range turns {
		if t.Content.Role == "" && len(t.Parts) == 0 {
			continue
		}
		st := &agentv1.SessionTurn{
			Role: t.Content.Role,
			Seq:  t.Seq,
		}
		if contentJSON, err := json.Marshal(&t.Content); err == nil {
			st.ContentJson = string(contentJSON)
		}
		for _, p := range t.Parts {
			if p == nil {
				continue
			}
			sp := &agentv1.SessionPart{
				Text: p.Text,
			}
			if p.InlineData != nil {
				sp.InlineData = p.InlineData.Data
				sp.MimeType = p.InlineData.MIMEType
			}
			st.Parts = append(st.Parts, sp)
		}
		protoTurns = append(protoTurns, st)
	}

	return &agentv1.ReadSessionResponse{
		Turns: protoTurns,
	}, nil
}

// ReadMemory implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) ReadMemory(ctx context.Context, req *agentv1.ReadMemoryRequest) (*agentv1.ReadMemoryResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	agentDir := filepath.Join(wsDir, agentID)
	mem, err := ReadMemoryFile(agentDir)
	if err != nil {
		return nil, err
	}

	return &agentv1.ReadMemoryResponse{
		MemoryMd: mem,
	}, nil
}

// RenderSystemPrompt implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) RenderSystemPrompt(ctx context.Context, req *agentv1.RenderSystemPromptRequest) (*agentv1.RenderSystemPromptResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	prompt, err := RenderAgentSystemPrompt(wsDir, agentID)
	if err != nil {
		return nil, err
	}

	return &agentv1.RenderSystemPromptResponse{
		RenderedPrompt: prompt,
	}, nil
}

// StripSignatures implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) StripSignatures(ctx context.Context, req *agentv1.StripSignaturesRequest) (*agentv1.StripSignaturesResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	if _, err := ValidateAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	lock, err := AcquireSessionLockContext(ctx, agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire session lock: %w", err)
	}
	defer lock.Release()

	count, err := StripSessionSignatures(agentDir)
	if err != nil {
		return nil, err
	}
	return &agentv1.StripSignaturesResponse{
		ModifiedTurns: int32(count),
	}, nil
}

// StripThinking implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) StripThinking(ctx context.Context, req *agentv1.StripThinkingRequest) (*agentv1.StripThinkingResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	if _, err := ValidateAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	lock, err := AcquireSessionLockContext(ctx, agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire session lock: %w", err)
	}
	defer lock.Release()

	modified, backupPath, err := StripSessionThinking(agentDir)
	if err != nil {
		return nil, err
	}
	return &agentv1.StripThinkingResponse{
		ModifiedTurns: int32(modified),
		BackupPath:    backupPath,
	}, nil
}

// CompactSessionOptions specifies optional configuration and runtime overrides for compaction (D83, D84).
type CompactSessionOptions struct {
	ConfigOverride *CompactConfig
	RuntimePath    string
}

// CompactSession implements the behavior defined in proto/wackypub/v1/agent.proto.
// compactConfigFromWire translates a CompactConfigOverride (D83) into the engine's
// CompactConfig. The message carries five fields; the major-pass schedule
// (major-compact-every, major-compact-memory-pct, major-compact-overhead-pct) has no
// wire field at all, so it is taken from the agent's own COMPACT.md here rather than
// arriving as zero. Zeroing it would silently disable an agent's scheduled major passes
// for the duration of any one-off override, and every agent has a schedule because the
// embedded default sets major-compact-every. A stored document that cannot be read
// leaves the schedule off, matching what an agent with no COMPACT.md and no embedded
// default would get anyway.
func compactConfigFromWire(cov *agentv1.CompactConfigOverride, agentDir string) *CompactConfig {
	cfg := &CompactConfig{
		AppendOnly:         cov.GetAppendOnly(),
		CompactPct:         cov.GetCompactPct(),
		CompactOverheadPct: cov.GetCompactOverheadPct(),
		CompactionNotice:   cov.GetCompactionNotice(),
		Prompt:             cov.GetPrompt(),
	}
	stored, err := LoadCompactConfig(agentDir)
	if err != nil {
		return cfg
	}
	cfg.MajorCompactEvery = stored.MajorCompactEvery
	cfg.MajorCompactMemoryPct = stored.MajorCompactMemoryPct
	cfg.MajorCompactOverheadPct = stored.MajorCompactOverheadPct
	return cfg
}

func (s *AgentSDK) CompactSession(ctx context.Context, req *agentv1.CompactSessionRequest) (*agentv1.CompactSessionResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	a2aMeta, err := ValidateAgentTarget(agentID)
	if err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	lock, err := AcquireSessionLockContext(ctx, agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire session lock: %w", err)
	}
	defer lock.Release()

	var cfgOverride *CompactConfig
	if cov := req.GetConfigOverride(); cov != nil {
		cfgOverride = compactConfigFromWire(cov, agentDir)
	}

	force := req.GetForce()
	runtimePath := req.GetRuntimePath()
	var compacted bool
	if runtimePath == "" {
		fa, err := LoadFolderAgentWithA2A(wsDir, agentID, a2aMeta, s.MaxToolTurns, s.CommandTimeoutSeconds)
		if err != nil {
			return nil, err
		}
		compacted, err = CheckAndCompactSessionWithFallback(ctx, fa.AgentDir, fa.RuntimeConfig, fa.compactionAgentLoader(wsDir), force, req.GetForceMajor(), cfgOverride)
		if err != nil {
			return nil, err
		}
	} else {
		if !pathExists(agentDir) {
			return nil, fmt.Errorf("agent directory %s does not exist", agentDir)
		}

		dotEnv, err := LoadAgentDotEnv(agentDir)
		if err != nil {
			return nil, fmt.Errorf("failed to load agent .env: %w", err)
		}

		overrideRuntimeCfg, err := loadRuntimeConfigFileWithOverlays(runtimePath, dotEnv)
		if err != nil {
			return nil, err
		}

		expandedPrompt, err := RenderAgentSystemPrompt(wsDir, agentID)
		if err != nil {
			return nil, fmt.Errorf("failed to render system prompt for agent %s: %w", agentID, err)
		}

		overrideLLMModel, err := newModelForRuntime(ctx, overrideRuntimeCfg, agentID, dotEnv)
		if err != nil {
			return nil, err
		}

		maxToolTurns := s.MaxToolTurns
		if maxToolTurns <= 0 {
			maxToolTurns = DefaultMaxToolTurns
		}
		// Compaction agent, not an ordinary-turn agent: the mid-turn budget guard
		// must never answer for it (see buildADKAgentWithConfigAndTracker).
		var primaryDenials int64
		adkAgent, err := BuildADKAgentWithConfigAndTrackerForCompaction(agentID, expandedPrompt, maxToolTurns, overrideRuntimeCfg, overrideLLMModel, agentDir, nil, &primaryDenials)
		if err != nil {
			return nil, fmt.Errorf("failed to build disposable ADK agent for compaction of %s: %w", agentID, err)
		}

		loadCompactionAgent := func(cfg *RuntimeConfig) (agent.Agent, *int64, error) {
			if cfg == overrideRuntimeCfg {
				return adkAgent, &primaryDenials, nil
			}
			// Fallback levels of an explicit runtime_path: build the same no-tools disposable
			// compaction agent from that level's config so the chain walk works here too.
			fallbackModel, err := newModelForRuntime(ctx, cfg, agentID, dotEnv)
			if err != nil {
				return nil, nil, err
			}
			var fallbackDenials int64
			fallbackAgent, err := BuildADKAgentWithConfigAndTrackerForCompaction(agentID, expandedPrompt, maxToolTurns, cfg, fallbackModel, agentDir, nil, &fallbackDenials)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to build disposable ADK agent for compaction fallback of %s: %w", agentID, err)
			}
			return fallbackAgent, &fallbackDenials, nil
		}
		compacted, err = CheckAndCompactSessionWithFallback(ctx, agentDir, overrideRuntimeCfg, loadCompactionAgent, force, req.GetForceMajor(), cfgOverride)
		if err != nil {
			return nil, err
		}
	}

	return &agentv1.CompactSessionResponse{
		Compacted: compacted,
	}, nil
}

// AsideQuestion implements agentv1.AgentServiceServer: the D112 protocol surface for the
// aside-mode one-shot question (see AsideTurnStream for the side-effect contract). It reuses
// the exact same asideInternal machinery as the SDK method - no duplicated logic - so the
// no-persistence, no-exclusive-lock, tools-denied guarantees hold identically on this path.
func (s *AgentSDK) AsideQuestion(ctx context.Context, req *agentv1.AsideQuestionRequest) (*agentv1.AsideQuestionResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	if req.GetQuestion() == "" {
		return nil, fmt.Errorf("question cannot be empty")
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}

	var warnings []string
	var chunks []string
	result := &asideTurnResult{}
	for chunk, err := range s.asideTurnStreamWithResultWorkspace(ctx, wsDir, agentID, req.GetQuestion(), result, func(w string) { warnings = append(warnings, w) }) {
		if err != nil {
			return nil, err
		}
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
	}
	result.Text = strings.Join(chunks, "\n\n")
	result.Warnings = warnings
	return &agentv1.AsideQuestionResponse{
		Text:        result.Text,
		Warnings:    result.Warnings,
		ToolDenials: result.ToolDenials,
		Usage: &agentv1.TurnUsage{
			PromptTokens:     int64(result.Usage.PromptTokens),
			CompletionTokens: int64(result.Usage.CandidatesTokens),
			TotalTokens:      int64(result.Usage.TotalTokens),
		},
	}, nil
}

// CreateScratchpad implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) CreateScratchpad(ctx context.Context, req *agentv1.CreateScratchpadRequest) (*agentv1.CreateScratchpadResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	text := req.GetText()
	data := req.GetData()
	if text == "" && len(data) == 0 {
		return nil, fmt.Errorf("scratchpad content cannot be empty")
	}
	if text != "" && len(data) > 0 {
		return nil, fmt.Errorf("scratchpad text and data are mutually exclusive")
	}

	if _, err := ValidateAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	createdBy := req.GetCreatedBy()
	if createdBy == "" {
		createdBy = "cli"
	}
	var entry *ScratchpadEntry
	var err error
	if len(data) > 0 {
		entry, err = CreateBinaryScratchpad(agentDir, data, createdBy, req.GetMimeType())
	} else {
		// expand_macros is off unless the caller asks for it: text is stored byte for byte.
		entry, err = CreateScratchpad(agentDir, text, createdBy, req.GetExpandMacros())
	}
	if err != nil {
		return nil, err
	}

	warnings := entry.Warnings
	if len(warnings) == 0 && entry.Warning != "" {
		warnings = []string{entry.Warning}
	}
	pbEntry := &agentv1.ScratchpadEntry{
		EntryId:   entry.ID,
		Size:      int64(entry.Size),
		Lines:     int32(entry.Lines),
		CreatedBy: entry.CreatedBy,
		Text:      entry.Text,
		IsBinary:  entry.IsBinary,
		MimeType:  entry.MIMEType,
		Warnings:  warnings,
	}
	return &agentv1.CreateScratchpadResponse{
		Entry: pbEntry,
	}, nil
}

// GetScratchpad implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) GetScratchpad(ctx context.Context, req *agentv1.GetScratchpadRequest) (*agentv1.GetScratchpadResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	entryID := req.GetEntryId()
	if entryID == "" {
		return nil, fmt.Errorf("entryID cannot be empty")
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)

	var skipPtr, numPtr *int
	if req.SkipLines != nil {
		skip := int(*req.SkipLines)
		skipPtr = &skip
	}
	if req.NumLines != nil {
		num := int(*req.NumLines)
		numPtr = &num
	}

	text, err := GetScratchpad(agentDir, entryID, skipPtr, numPtr)
	if err != nil {
		return nil, err
	}
	return &agentv1.GetScratchpadResponse{
		Text: text,
	}, nil
}

// GetScratchpadData implements the behavior defined in proto/wackypub/v1/agent.proto
// and retires the write-only stance on binary scratchpad entries (D125).
func (s *AgentSDK) GetScratchpadData(ctx context.Context, req *agentv1.GetScratchpadDataRequest) (*agentv1.GetScratchpadDataResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	entryID := req.GetEntryId()
	if entryID == "" {
		return nil, fmt.Errorf("entryID cannot be empty")
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)

	data, mimeType, err := GetScratchpadData(agentDir, agentID, entryID)
	if err != nil {
		var notFound *ScratchpadEntryNotFoundError
		if errors.As(err, &notFound) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		var tooLarge *ScratchpadEntryTooLargeError
		if errors.As(err, &tooLarge) {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return nil, err
	}
	return &agentv1.GetScratchpadDataResponse{
		Data:     data,
		MimeType: mimeType,
		Size:     int64(len(data)),
	}, nil
}

// ListScratchpads implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) ListScratchpads(ctx context.Context, req *agentv1.ListScratchpadsRequest) (*agentv1.ListScratchpadsResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)

	items, count, capVal, err := ListScratchpads(agentDir)
	if err != nil {
		return nil, err
	}

	entries := make([]*agentv1.ScratchpadEntry, len(items))
	for i, item := range items {
		entries[i] = &agentv1.ScratchpadEntry{
			EntryId:   item.ID,
			Size:      int64(item.Size),
			Lines:     int32(item.Lines),
			CreatedBy: item.CreatedBy,
			IsBinary:  item.IsBinary,
			MimeType:  item.MIMEType,
		}
	}

	return &agentv1.ListScratchpadsResponse{
		Entries:      entries,
		TotalEntries: int32(count),
		MaxCapacity:  int32(capVal),
	}, nil
}

// SearchScratchpad implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) SearchScratchpad(ctx context.Context, req *agentv1.SearchScratchpadRequest) (*agentv1.SearchScratchpadResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	entryID := req.GetEntryId()
	if entryID == "" {
		return nil, fmt.Errorf("entryID cannot be empty")
	}
	query := req.GetQuery()
	if query == "" {
		return nil, fmt.Errorf("query cannot be empty")
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)

	var caseSensPtr *bool
	if req.CaseSensitive != nil {
		val := *req.CaseSensitive
		caseSensPtr = &val
	}

	res, err := SearchScratchpad(agentDir, entryID, query, caseSensPtr, req.GetUseRegex(), int(req.GetMaxResults()))
	if err != nil {
		return nil, err
	}

	matches := make([]*agentv1.ScratchpadMatch, len(res.Matches))
	for i, m := range res.Matches {
		matches[i] = &agentv1.ScratchpadMatch{
			Line:      int32(m.Line),
			SkipLines: int32(m.SkipLines),
			Text:      m.Text,
		}
	}

	return &agentv1.SearchScratchpadResponse{Note: res.Note,
		EntryId:      res.ID,
		Query:        res.Query,
		TotalMatches: int32(res.TotalMatches),
		MaxResults:   int32(res.MaxResults),
		Matches:      matches,
	}, nil
}

// DiffScratchpadEntries implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) DiffScratchpadEntries(ctx context.Context, req *agentv1.DiffScratchpadEntriesRequest) (*agentv1.DiffScratchpadEntriesResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	beforeID := req.GetBeforeEntryId()
	afterID := req.GetAfterEntryId()
	if beforeID == "" || afterID == "" {
		return nil, fmt.Errorf("beforeID and afterID cannot be empty")
	}

	if err := AuthorizeAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}

	diff, err := DiffScratchpadEntries(wsDir, agentID, beforeID, afterID)
	if err != nil {
		return nil, err
	}
	return &agentv1.DiffScratchpadEntriesResponse{
		Diff: diff,
	}, nil
}

// DeleteScratchpad implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) DeleteScratchpad(ctx context.Context, req *agentv1.DeleteScratchpadRequest) (*agentv1.DeleteScratchpadResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	agentID := req.GetAgentId()
	if agentID == "" {
		return nil, errAgentIDRequired
	}
	entryID := req.GetEntryId()
	if entryID == "" {
		return nil, fmt.Errorf("entryID cannot be empty")
	}

	if _, err := ValidateAgentTarget(agentID); err != nil {
		return nil, err
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentDir := filepath.Join(wsDir, agentID)
	if err := DeleteScratchpad(agentDir, entryID); err != nil {
		return nil, err
	}
	return &agentv1.DeleteScratchpadResponse{}, nil
}

// Trace implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) Trace(ctx context.Context, req *agentv1.TraceRequest) (*agentv1.TraceResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}

	wsDir := s.WorkspaceDir
	if req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}

	opts := DefaultTraceOptions()
	if req.GetMaxSteps() > 0 {
		opts.MaxSteps = int(req.GetMaxSteps())
	}
	if req.GetVerbosity() > 0 {
		opts.Verbosity = int(req.GetVerbosity())
	}

	var res *TraceResult
	var err error

	switch t := req.GetTarget().(type) {
	case *agentv1.TraceRequest_TraceId:
		if t.TraceId == "" {
			return nil, fmt.Errorf("trace_id cannot be empty")
		}
		res, err = TraceByTraceID(wsDir, t.TraceId, opts)
	case *agentv1.TraceRequest_CommitSpec:
		if t.CommitSpec == "" {
			return nil, fmt.Errorf("commit_spec cannot be empty")
		}
		agentID := req.GetAgentId()
		if agentID == "" {
			return nil, fmt.Errorf("agent_id is required when commit_spec is specified")
		}
		res, err = TraceAgentCommit(wsDir, agentID, t.CommitSpec, opts)
	default:
		if traceID := req.GetTraceId(); traceID != "" {
			res, err = TraceByTraceID(wsDir, traceID, opts)
		} else if commitSpec := req.GetCommitSpec(); commitSpec != "" {
			agentID := req.GetAgentId()
			if agentID == "" {
				return nil, fmt.Errorf("agent_id is required when commit_spec is specified")
			}
			res, err = TraceAgentCommit(wsDir, agentID, commitSpec, opts)
		} else {
			return nil, fmt.Errorf("must specify either commit_spec or trace_id")
		}
	}

	if err != nil {
		return nil, err
	}

	return TraceResultToProto(res), nil
}

// InspectSessionContext implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) InspectSessionContext(ctx context.Context, req *agentv1.InspectSessionContextRequest) (*agentv1.InspectSessionContextResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	agentID := ""
	if req != nil {
		agentID = req.GetAgentId()
	}
	if agentID == "" {
		return nil, errAgentIDRequired
	}

	agentDir := filepath.Join(wsDir, agentID)
	runtimeCfg, err := LoadRuntimeConfig(agentDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load runtime config for %s: %w", agentID, err)
	}

	compactCfg, err := LoadCompactConfig(agentDir)
	overheadPct := DefaultCompactionOverheadPct
	if err == nil && compactCfg != nil {
		if compactCfg.CompactOverheadPct >= 0 && compactCfg.CompactOverheadPct < 100 {
			overheadPct = compactCfg.CompactOverheadPct
		}
	}

	contextWindow := runtimeCfg.ContextWindow
	threshold := int(float64(contextWindow) * (1.0 - (overheadPct / 100.0)))

	turns, _ := ReadSessionTurns(agentDir)
	turnCount := len(turns)
	sessionTokens := 0
	if turnCount > 0 {
		sessionTokens = EstimateTokens(turns, runtimeCfg.PreserveThinking)
	}

	promptTokens := 0
	if prompt, err := RenderAgentSystemPrompt(wsDir, agentID); err == nil && prompt != "" {
		promptTokens = len(prompt) / 4
	}

	memTokens := 0
	if memPath := filepath.Join(agentDir, "MEMORY.md"); pathExists(memPath) {
		if data, err := os.ReadFile(memPath); err == nil {
			memTokens = len(data) / 4
		}
	}

	estimatedTotal := sessionTokens + promptTokens
	lastUsage, _ := ReadLastUsage(agentDir)
	ratio := 0.0
	if lastUsage != nil {
		ratio = measuredRatioForModel(lastUsage, runtimeCfg.Model)
	}
	if validMeasuredRatio(ratio) {
		fullEstimate := sessionTokens + fixedPromptTokensForAgent(agentDir)
		estimatedTotal = int(math.Round(float64(fullEstimate) * ratio))
	} else if lastUsage != nil && lastUsage.Estimated && len(turns) == 0 && lastUsage.TotalTokens > 0 {
		estimatedTotal = int(lastUsage.TotalTokens) + promptTokens
	}

	resp := &agentv1.InspectSessionContextResponse{
		AgentId:               agentID,
		Model:                 runtimeCfg.Model,
		ContextWindow:         int32(contextWindow),
		CompactionThreshold:   int32(threshold),
		CompactionOverheadPct: overheadPct,
		EstimatedTotalTokens:  int32(estimatedTotal),
		SessionTurnsTokens:    int32(sessionTokens),
		PromptTokensEstimate:  int32(promptTokens),
		MemoryTokensEstimate:  int32(memTokens),
		TurnCount:             int32(turnCount),
	}

	if threshold > 0 {
		resp.PercentToThreshold = (float64(estimatedTotal) / float64(threshold)) * 100.0
	}
	if contextWindow > 0 {
		resp.PercentToWindow = (float64(estimatedTotal) / float64(contextWindow)) * 100.0
	}

	if lastUsage != nil {
		resp.Compacted = lastUsage.Compacted
		if measurement := lastUsageMeasurement(lastUsage); measurement != nil {
			resp.LastPromptTokens = measurement.PromptTokens
			resp.LastCandidatesTokens = measurement.CandidatesTokens
			resp.LastTotalTokens = measurement.TotalTokens
		}
	}

	return resp, nil
}

// InspectAgentLocks implements the behavior defined in proto/wackypub/v1/agent.proto.
func (s *AgentSDK) InspectAgentLocks(ctx context.Context, req *agentv1.InspectAgentLocksRequest) (*agentv1.InspectAgentLocksResponse, error) {
	wsDir := s.WorkspaceDir
	if req != nil && req.GetWorkspaceDir() != "" {
		wsDir = req.GetWorkspaceDir()
	}
	obs, err := InspectAgentLocks(wsDir)
	if err != nil {
		return nil, err
	}
	var res []*agentv1.AgentLockObservation
	for _, o := range obs {
		item := &agentv1.AgentLockObservation{
			AgentId:        o.AgentID,
			AgentDir:       o.AgentDir,
			LockExists:     o.LockExists,
			HolderPid:      int32(o.HolderPID),
			HolderPidValid: o.HolderPIDValid,
			HolderAlive:    o.HolderAlive,
			HolderCommand:  o.HolderCommand,
			SessionExists:  o.SessionExists,
		}
		if !o.LockHeldSince.IsZero() {
			item.LockHeldSince = timestamppb.New(o.LockHeldSince)
		}
		if !o.LastWrite.IsZero() {
			item.LastWrite = timestamppb.New(o.LastWrite)
		}
		res = append(res, item)
	}
	return &agentv1.InspectAgentLocksResponse{
		Observations: res,
	}, nil
}
