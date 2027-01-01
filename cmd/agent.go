package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"google.golang.org/genai"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

var (
	messageFlag        string
	compactMDFile      string
	compactRuntimeFile string
	compactForceMajor  bool
	compactPct         float64
	asyncFlag          bool
)

// stdinIsPipe reports whether stdin is connected to a pipe (not a TTY). Callers use it to
// decide whether to read a message from stdin. On Stat (or TTY-detection) error we default to
// non-pipe: treating an unreadable stdin as a pipe would make the command hang waiting for
// input that will never arrive.
func stdinIsPipe() bool {
	stat, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (stat.Mode() & os.ModeCharDevice) == 0
}

func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func cmdCtx(cmd *cobra.Command) context.Context {
	if cmd != nil {
		if ctx := cmd.Context(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

func newSDK(wsDir string) *adkAgent.AgentSDK {
	sdk := adkAgent.NewSDK(wsDir)
	sdk.MaxToolTurns = GetMaxToolTurns()
	sdk.CommandTimeoutSeconds = GetCommandTimeoutSeconds()
	return sdk
}

// holdBridgedTurnLock takes the agent's session lock for the duration of a
// bridged turn when the agent is routed through REMOTE_MANIFEST. Callers
// must take it BEFORE ResolveAgentClient: resolving spawns the bridge,
// and the bridge takes its own lock at process start. If the bridge were
// spawned first, a CLI and a server caller could each hold one lock
// while waiting for the other - a deadlock. With session.lock first,
// only the holder ever spawns a bridge, so bridges never compete.
// The CLI holds
// it for the whole stream it owns - the process that runs the turn holds the
// agent's own session.lock with its PID, and cancel knows only that file
// (D121). A manifest route starts a fresh bridge process per dispatch, so the
// turn actually runs while THIS process holds its D112 stream open; the lock
// records this process's PID so the existing CancelAgentTurn SIGTERM path
// (sessionLockHolder -> SIGTERM) reaches exactly the dispatching process. The
// bridge observes the cancellation (stream context ends) and stops the harness
// turn.
func holdBridgedTurnLock(ctx context.Context, sdk *adkAgent.AgentSDK, agentID string) (*adkAgent.SessionLock, error) {
	manifest, err := adkAgent.LoadRemoteManifest(sdk.WorkspaceDir)
	if err != nil {
		return nil, fmt.Errorf("loading REMOTE_MANIFEST: %w", err)
	}
	if _, bridged := manifest.Lookup(agentID); !bridged {
		return nil, nil
	}
	lock, err := adkAgent.AcquireSessionLockContext(ctx, sdk.AgentDir(agentID), func(ahead int) {
		if ahead > 0 {
			fmt.Fprintf(os.Stderr, "Queued — %d ahead\n", ahead)
		} else {
			fmt.Fprintln(os.Stderr, "Queued — agent busy")
		}
	})
	if err != nil {
		return nil, err
	}
	return lock, nil
}

// generateTurnStreamProto drives the D112 Phase 2 streaming RPC for a continue-only turn
// (AgentClient.GenerateTurnStream) and returns an iterator of text chunks for the CLI loop.
func generateTurnStreamProto(sdk *adkAgent.AgentSDK, ctx context.Context, agentID string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		// session.lock first: a bridge is spawned only by the caller
		// holding it, so two bridges never compete for the bridge's
		// own lock (see holdBridgedTurnLock).
		lock, err := holdBridgedTurnLock(ctx, sdk, agentID)
		if err != nil {
			yield("", err)
			return
		}
		if lock != nil {
			defer lock.Release()
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			yield("", err)
			return
		}
		defer cleanup()

		stream, err := client.GenerateTurnStream(ctx, &agentv1.GenerateTurnStreamRequest{
			AgentId:      agentID,
			WorkspaceDir: sdk.WorkspaceDir,
		})
		if err != nil {
			yield("", err)
			return
		}
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				yield("", err)
				return
			}
			if !yield(chunk.GetText(), nil) {
				return
			}
		}
	}
}

func addAndGenerateTurnStreamProto(sdk *adkAgent.AgentSDK, ctx context.Context, agentID, userMsg string, onWarning func(string)) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		// session.lock first: a bridge is spawned only by the caller
		// holding it, so two bridges never compete for the bridge's
		// own lock (see holdBridgedTurnLock).
		lock, err := holdBridgedTurnLock(ctx, sdk, agentID)
		if err != nil {
			yield("", err)
			return
		}
		if lock != nil {
			defer lock.Release()
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			yield("", err)
			return
		}
		defer cleanup()

		req := &agentv1.AddAndGenerateTurnStreamRequest{
			AgentId:      agentID,
			UserMessage:  userMsg,
			WorkspaceDir: sdk.WorkspaceDir,
		}
		if meta := adkAgent.A2AMetadataFromContext(ctx); meta != nil {
			req.A2AMetadata = adkAgent.A2AMetadataToProto(meta)
		} else if envMeta, err := adkAgent.ParseA2AMetadata(); err == nil && envMeta != nil {
			req.A2AMetadata = adkAgent.A2AMetadataToProto(envMeta)
		}

		stream, err := client.AddAndGenerateTurnStream(ctx, req)
		if err != nil {
			yield("", err)
			return
		}
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				yield("", err)
				return
			}
			if w := chunk.GetWarning(); w != "" {
				if onWarning != nil {
					onWarning(w)
				}
				continue
			}
			if !yield(chunk.GetText(), nil) {
				return
			}
		}
	}
}

// asideQuestionProto drives the D112 protocol surface for a one-shot aside question through
// ResolveAgentClient - so it works for LOCAL folder agents and bridged/remote agents via the
// REMOTE_MANIFEST bridge dispatch, not just the SDK. Returns the complete answer text; the
// protocol path is unary (AsideQuestion), matching the other single-shot RPCs.
func asideQuestionProto(sdk *adkAgent.AgentSDK, ctx context.Context, agentID, question string, onWarning func(string)) (string, error) {
	client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
	if err != nil {
		return "", err
	}
	defer cleanup()

	resp, err := client.AsideQuestion(ctx, &agentv1.AsideQuestionRequest{
		AgentId:      agentID,
		Question:     question,
		WorkspaceDir: sdk.WorkspaceDir,
	})
	if err != nil {
		return "", err
	}
	for _, w := range resp.GetWarnings() {
		if onWarning != nil {
			onWarning(w)
		}
	}
	return resp.GetText(), nil
}

var agentCmd = &cobra.Command{
	Use:   "agent <agent_id>",
	Short: "Manage folder-based agent sessions (<ws_dir>/<agent_id>)",
	Long: `Manage agent sessions located in workspace folders (<ws_dir>/<agent_id>).
Supports adding user turns to session.jsonl and generating assistant responses powered by Google ADK.`,
}

// wackypub agent <agent_id> add [message] OR wackypub agent add <agent_id> [message]
var agentAddCmd = &cobra.Command{
	Use:   "add [agent_id] [message]",
	Short: "Add a user message turn to the agent session",
	Long: `Appends a single user-role turn to <ws_dir>/<agent_id>/session.jsonl. Does not generate a
response - use "generate" afterward, or use "prompt" to do both atomically.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  message    The text to append as a user turn. Can also be supplied via the --message flag,
             or piped in on stdin (e.g. "echo hello | wackypub agent <agent_id> add"). Exactly
             one of these three must be provided.

Acquires the session lock for the duration of the append. Creates the agent directory if it
does not already exist.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		var userMsg string

		if len(args) >= 2 {
			agentID = args[0]
			userMsg = args[1]
		} else if len(args) == 1 {
			agentID = args[0]
			userMsg = messageFlag
		} else {
			userMsg = messageFlag
		}

		// If userMsg is empty, check stdin (piped input)
		if userMsg == "" {
			if stdinIsPipe() {
				reader := bufio.NewReader(os.Stdin)
				bytesInput, err := io.ReadAll(reader)
				if err == nil {
					userMsg = string(bytesInput)
				}
			}
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> add [message]")
		}
		if userMsg == "" {
			return fmt.Errorf("user message is required. Provide via argument, --message flag, or stdin pipe")
		}

		ctx, stop := signalCtx()
		defer stop()
		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		turnRes, err := client.AddUserTurn(ctx, &agentv1.AddUserTurnRequest{
			AgentId:      agentID,
			Message:      userMsg,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}
		for _, w := range turnRes.GetWarnings() {
			cmd.PrintErrln(w)
		}

		fmt.Printf("Added user message to agent %q session (%s/session.jsonl).\n", agentID, sdk.AgentDir(agentID))
		return nil
	},
}

// wackypub agent <agent_id> add-media OR wackypub agent add-media <agent_id>
var agentAddMediaCmd = &cobra.Command{
	Use:   "add-media [agent_id]",
	Short: "Attach an image from standard input to the agent's session history",
	Long: `Reads image bytes from standard input (stdin), resizes/normalizes the image to JPEG format,
and appends it as a user-role image turn to <ws_dir>/<agent_id>/session.jsonl per D47.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Image bytes MUST be provided via stdin pipe (e.g. "wackypub agent <agent_id> add-media < photo.jpg").
No file-path flags or parameters are accepted, maintaining strict security isolation.

Gated by maxImageDimension in runtime.json - if maxImageDimension is absent or <= 0, image attachments
are rejected outright. Resizes downscale-only so the longer side does not exceed maxImageDimension.
Transparencies in PNG/GIF inputs are flattened onto a white background before JPEG encoding.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> add-media < image.jpg")
		}

		if !stdinIsPipe() {
			return fmt.Errorf("no image data provided on stdin. Pipe an image file, e.g.: wackypub agent %s add-media < image.jpg", agentID)
		}

		data, err := io.ReadAll(io.LimitReader(os.Stdin, adkAgent.MaxMediaPayloadBytes+1))
		if err != nil {
			return fmt.Errorf("failed to read media from stdin: %w", err)
		}
		if len(data) == 0 {
			return fmt.Errorf("no image data provided on stdin. Pipe an image file, e.g.: wackypub agent %s add-media < image.jpg", agentID)
		}
		if len(data) > adkAgent.MaxMediaPayloadBytes {
			return fmt.Errorf("media payload exceeds 10MB limit (%d bytes > %d bytes)", len(data), adkAgent.MaxMediaPayloadBytes)
		}

		ctx, stop := signalCtx()
		defer stop()
		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.AddMedia(ctx, &agentv1.AddMediaRequest{
			AgentId:      agentID,
			MediaData:    data,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}

		rawSize := resp.GetRawSize()

		fmt.Printf("Added image attachment (%d bytes JPEG) to agent %q session (%s/session.jsonl).\n", rawSize, agentID, sdk.AgentDir(agentID))
		return nil
	},
}

// wackypub agent <agent_id> generate OR wackypub agent generate <agent_id>
var agentGenerateCmd = &cobra.Command{
	Use:   "generate [agent_id]",
	Short: "Generate the agent's turn from current session using input previously queued with 'add'.",
	Long: `Loads the agent from <ws_dir>/<agent_id>, evaluates whether session compaction is needed
(based on runtime.json's contextWindow and COMPACT.md configuration - see docs/agents.md), then calls the
configured model with the system prompt, MEMORY.md, and current session.jsonl history, and
appends the resulting turn (including any reasoning/thinking part) to session.jsonl.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>). No message argument -
             this command takes no other input. Use "prompt" to send a message and generate in
             one call.

Prints the generated final-answer text to stdout (reasoning/thinking text is excluded from
what's printed, though it is still persisted to session.jsonl). Does not append a user turn
first - the session must already end on a user turn (errors otherwise, since generating
against anything else just hands the model no new input to react to). Use "prompt" to append
a user turn and generate in one call.

Acquires the session lock for the duration of the operation.`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 {
			return fmt.Errorf("generate takes only an agent_id, not a message (got %d extra argument(s)) - use \"wackypub agent prompt\" to send a message and generate in one call", len(args)-1)
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> generate")
		}

		ctx, stop := signalCtx()
		defer stop()
		return printChunkStream(cmd.OutOrStdout(), generateTurnStreamProto(sdk, ctx, agentID))
	},
}

// printChunkStream writes every non-empty chunk of the stream contiguously to w
// and ends with a single trailing newline. Streaming transports split text at
// arbitrary boundaries (often mid-word); printing one line per chunk would
// garble the emitted text, so chunks are concatenated until the stream ends.
func printChunkStream(w io.Writer, stream iter.Seq2[string, error]) error {
	for text, err := range stream {
		if err != nil {
			return err
		}
		if text == "" {
			continue
		}
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// printChunkStreamNoTrailing writes chunks contiguously without adding a
// trailing newline, for callers (the REPL) that manage their own line break
// after the turn.
func printChunkStreamNoTrailing(w io.Writer, stream iter.Seq2[string, error]) error {
	for text, err := range stream {
		if err != nil {
			return err
		}
		if text == "" {
			continue
		}
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
	}
	return nil
}

// wackypub agent <agent_id> strip-signatures OR wackypub agent strip-signatures <agent_id>
var agentStripSignaturesCmd = &cobra.Command{
	Use:   "strip-signatures [agent_id]",
	Short: "Permanently remove provider-specific opaque reasoning/thought signatures from an agent's session.jsonl",
	Long: `Permanently removes provider-specific opaque reasoning/thought signatures - OpenRouter's
structured reasoning_details block metadata (including encrypted/signed reasoning tied to a
specific backend endpoint) and Gemini's ThoughtSignature field - from every turn in
<ws_dir>/<agent_id>/session.jsonl, rewriting the file in place. Readable plain-text reasoning
is left untouched.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Useful when switching an agent from one model/provider to another - a signature issued by
the old provider means nothing to the new one and gets the request rejected outright if
replayed (e.g. Anthropic 400s with "Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block" when it receives
a Gemini ThoughtSignature carried over from an earlier session).

Prints the number of turns that were modified. Acquires the session lock for the duration of
the rewrite.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> strip-signatures")
		}

		ctx, stop := signalCtx()
		defer stop()
		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.StripSignatures(ctx, &agentv1.StripSignaturesRequest{
			AgentId:      agentID,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}

		fmt.Printf("Stripped provider signatures from %d turn(s) in agent %q session (%s/session.jsonl).\n", resp.GetModifiedTurns(), agentID, sdk.AgentDir(agentID))
		return nil
	},
}

// wackypub agent <agent_id> strip-thinking OR wackypub agent strip-thinking <agent_id>
var agentStripThinkingCmd = &cobra.Command{
	Use:   "strip-thinking [agent_id]",
	Short: "Permanently remove all thinking (Thought parts, signatures, reasoning_details) from an agent's session.jsonl",
	Long: `Permanently removes every Thought-marked part from every turn in
<ws_dir>/<agent_id>/session.jsonl, together with thought signatures (Gemini's
ThoughtSignature) and OpenRouter reasoning_details block metadata - a signature
without its thinking is useless or rejected on replay. Everything else is
preserved: user and assistant text, tool calls, tool results and media, and
every tool call keeps its result. A turn that held only thinking is kept as an
empty assistant turn.

Unlike strip-signatures - which removes only the opaque signatures and blobs
and leaves readable thinking text in place - this removes the readable
thinking itself. Use it when a session's thinking should stop being replayed,
for example when an agent has looped in its thinking and the saved session
keeps encouraging the loop. A full compaction does not necessarily clear a
loop: recent turns are kept verbatim, and the compaction summary can
re-describe looped thinking.

WARNING (D5): some providers require prior reasoning to be replayed. DeepSeek
V4 in thinking mode returns a 400 when earlier reasoning_content is missing,
and Kimi K2 Thinking expects it across tool calls. Later turns in this session
may be rejected by such providers. That tradeoff is the operator's to make;
this command exists to break thinking loops, not to prepare a provider switch.

The original file is backed up to
<ws_dir>/<agent_id>/session.jsonl.bak-<unix-timestamp> before the rewrite, and
the backup path is printed. The removal is otherwise irreversible.

Acquires the session lock for the duration of the rewrite and waits if a turn
is in flight.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> strip-thinking")
		}

		ctx, stop := signalCtx()
		defer stop()
		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.StripThinking(ctx, &agentv1.StripThinkingRequest{
			AgentId:      agentID,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}

		if resp.GetModifiedTurns() == 0 {
			fmt.Printf("No thinking to remove in agent %q session (%s/session.jsonl).\n", agentID, sdk.AgentDir(agentID))
			return nil
		}
		fmt.Printf("Removed thinking from %d turn(s) in agent %q session (%s/session.jsonl). Backup: %s\n",
			resp.GetModifiedTurns(), agentID, sdk.AgentDir(agentID), resp.GetBackupPath())
		return nil
	},
}

// wackypub agent <agent_id> read-session OR wackypub agent read-session <agent_id>
var agentReadSessionCmd = &cobra.Command{
	Use:   "read-session [agent_id]",
	Short: "Print the agent's session.jsonl turn history as JSON",
	Long: `Prints every turn currently stored in <ws_dir>/<agent_id>/session.jsonl to stdout, one
JSON-encoded agentv1.SessionTurn object per line ({"role": "user"|"model", "parts": [...]}).

Note: in v1, SessionTurn models text and inline data parts. Tool invocations
(FunctionCall/FunctionResponse) present in session.jsonl are omitted (accepted-lossy
conversion for v1).

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Read-only: does not modify session.jsonl. Lock-free - never acquires the session lock (D118
readers run concurrently with writers).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> read-session")
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.ReadSession(cmdCtx(cmd), &agentv1.ReadSessionRequest{
			AgentId: agentID,
		})
		if err != nil {
			return err
		}

		turns := resp.GetTurns()
		if readSessionLastFlag > 0 && len(turns) > readSessionLastFlag {
			turns = turns[len(turns)-readSessionLastFlag:]
		}
		enc := json.NewEncoder(os.Stdout)
		for _, t := range turns {
			if err := enc.Encode(t); err != nil {
				return fmt.Errorf("failed to encode turn: %w", err)
			}
		}
		return nil
	},
}

// wackypub agent <agent_id> read-memory OR wackypub agent read-memory <agent_id>
var agentReadMemoryCmd = &cobra.Command{
	Use:   "read-memory [agent_id]",
	Short: "Print the agent's MEMORY.md contents",
	Long: `Prints the current contents of <ws_dir>/<agent_id>/MEMORY.md to stdout.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Prints nothing (empty output, no error) if the agent has no MEMORY.md yet. Read-only: does not
modify anything. Lock-free - never acquires the session lock (D118 readers run
concurrently with writers).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> read-memory")
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.ReadMemory(cmdCtx(cmd), &agentv1.ReadMemoryRequest{
			AgentId: agentID,
		})
		if err != nil {
			return err
		}

		fmt.Println(resp.GetMemoryMd())
		return nil
	},
}

// wackypub agent <agent_id> render-prompt OR wackypub agent render-prompt <agent_id>
var agentRenderPromptCmd = &cobra.Command{
	Use:   "render-prompt [agent_id]",
	Short: "Print the agent's fully rendered system prompt (AGENTS.md after macro expansion)",
	Long: `Reads <ws_dir>/<agent_id>/AGENTS.md (falling back to a generic "You are agent <id>."
prompt if it doesn't exist) and expands @<FILE_PATH> macros, then prints the fully rendered
result to stdout - exactly the text that gets folded into the first turn of every generation
request (see docs/agents.md §3 MEMORY.md).

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Useful for validating AGENTS.md/macro output on its own: this command does not construct a
model and does not require runtime.json to exist or be valid, so it works even for an agent
whose backend isn't configured yet.

Read-only: does not modify anything.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> render-prompt")
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.RenderSystemPrompt(cmdCtx(cmd), &agentv1.RenderSystemPromptRequest{
			AgentId: agentID,
		})
		if err != nil {
			return err
		}

		fmt.Println(resp.GetRenderedPrompt())
		return nil
	},
}

// wackypub agent <agent_id> compact OR wackypub agent compact <agent_id>
var agentCancelCmd = &cobra.Command{
	Use:   "cancel [agent_id]",
	Short: "Request cancellation of an agent's in-flight turn",
	Long: `Sends a cancellation request to the turn currently running for an agent, whether that
turn runs in this process or in another one, and prints which one it reached.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Authorization is the same WACKYPUB_ALLOWED_AGENTS gate that prompt, add, and generate
enforce, evaluated from the current working directory: cancelling ends another agent's
work, so it is a mutating call, not a diagnostic.

A turn holds the agent's session lock for its whole duration, which is how an outside
process finds it. The lock is probed without ever queueing behind it, and only a holder
that is a wackypub process receives SIGTERM, which is the same stop request that an
operator gets from Ctrl-C in that terminal. The turn unwinds at its existing cancellation
checkpoints: partial assistant text is not committed, the user message that started the
turn stays in session.jsonl, and the session lock is released, so the agent is immediately
usable again rather than wedged.

A lock file naming a process that no longer exists is leftover metadata from a finished
turn, not an in-flight turn: nothing is signalled, and the command exits non-zero saying
no turn is running. Use "wackypub workspace locks" to see holders, PIDs, and how long
each session has been quiet.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}
		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> cancel")
		}

		// CancelAgentTurn reaches the turn by whichever process runs it: the
		// in-process registry, the lock holder's SIGTERM (a dispatching CLI
		// process), or the server's local control socket (a turn inside
		// tcp-serve/stdio-serve). A server process is never signalled for a
		// turn cancel.
		result, err := sdk.CancelAgentTurn(agentID)
		if err != nil {
			return err
		}
		if result.Scope == adkAgent.CancelScopeInProcess {
			fmt.Printf("Cancelled the in-flight turn for agent %q.\n", result.AgentID)
			return nil
		}
		if result.Scope == adkAgent.CancelScopeRemoteServer {
			fmt.Printf("Cancelled the in-flight turn for agent %q on the server (pid %d); the server keeps running.\n", result.AgentID, result.PID)
			return nil
		}
		fmt.Printf("Sent SIGTERM to pid %d (%s), which holds agent %q's session lock; its turn stops at the next cancellation checkpoint.\n",
			result.PID, result.Program, result.AgentID)
		return nil
	},
}

// buildCompactOverride assembles the per-invocation compaction config the CLI sends, or
// returns nil when the invocation overrides nothing. The two knobs differ deliberately:
// --md-file supplies a whole document and replaces the agent's COMPACT.md outright, while
// --compact-pct replaces one field, so it must resolve the agent's own configuration first.
// That ordering is required rather than tidy - the engine treats a config_override as a
// replacement, not a merge - so a sparse override would silently drop the append-only mode
// and the compaction prompt along with it.
func buildCompactOverride(wsDir, agentID, mdFile string, pct float64, pctSet bool) (*agentv1.CompactConfigOverride, error) {
	if pctSet && (pct <= 0 || pct > 100) {
		return nil, fmt.Errorf("--compact-pct is a percentage of the session to archive and must be greater than 0 and at most 100, got %v (use 100 to archive the whole session)", pct)
	}

	var cfg *adkAgent.CompactConfig
	if mdFile != "" {
		data, err := os.ReadFile(mdFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read compact md file: %w", err)
		}
		parsed, err := adkAgent.ParseCompactConfig(string(data))
		if err != nil {
			return nil, fmt.Errorf("failed to parse compact md file: %w", err)
		}
		cfg = parsed
	}

	if pctSet {
		if cfg == nil {
			resolved, err := adkAgent.LoadCompactConfig(filepath.Join(wsDir, agentID))
			if err != nil {
				return nil, fmt.Errorf("failed to load COMPACT.md for agent %q: %w", agentID, err)
			}
			cfg = resolved
		}
		cfg.CompactPct = pct
	}

	if cfg == nil {
		return nil, nil
	}
	return &agentv1.CompactConfigOverride{
		AppendOnly:         cfg.AppendOnly,
		CompactPct:         cfg.CompactPct,
		CompactOverheadPct: cfg.CompactOverheadPct,
		CompactionNotice:   cfg.CompactionNotice,
		Prompt:             cfg.Prompt,
	}, nil
}

var agentCompactCmd = &cobra.Command{
	Use:   "compact [agent_id]",
	Short: "Perform session compaction on an agent's history",
	Long: `Performs session compaction on <ws_dir>/<agent_id>/session.jsonl:
summarizes the oldest turns (default 50%, or compact-pct in COMPACT.md, or --compact-pct for
this one invocation) into MEMORY.md and removes them
from session.jsonl. Explicitly invoking this command always performs compaction regardless of current
token count against contextWindow. On a genuinely empty session, this is a clean no-op.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Flags:
  --force-major  Run a major (full-rewrite) pass regardless of where the cycle counter sits
                 in its major-compact-every schedule. Normally a pass is major only when the
                 next cycle lines up with major-compact-every, or MEMORY.md crosses
                 major-compact-memory-pct - hand-editing compact-cycle to try to line a major
                 up is how operators miss (a cycle like 38, with every: 5, never lands 39 on
                 0), so this flag is the explicit escape hatch for "I want a full pass now".
                 The cycle counter still increments as usual: the forced pass stamps
                 compact-cycle and last-major-cycle in MEMORY.md exactly like a scheduled
                 major, and the following pass obeys the normal rules. If MEMORY.md does not
                 exist yet, the forced pass creates it as a full consolidation.

  --compact-pct N  Archive N percent of the session on this one pass, overriding compact-pct
                   in COMPACT.md without editing it. The value is a percentage of estimated
                   session tokens, oldest turns first, so 100 archives the entire session into
                   MEMORY.md and 10 archives only the oldest slice. Use it for a one-off deep
                   archival - a milestone, a context reset you want fully booked, an agent whose
                   stored 50 percent leaves too much history in place - when editing COMPACT.md
                   to do the same thing would silently change every later automatic pass too.
                   The value must be greater than 0 and at most 100; the CLI rejects anything
                   else rather than falling back to the stored percentage. It applies to this
                   invocation only and is never written to disk.

                   With --force-major: the two knobs are orthogonal, and the pair reads as
                   "which pass" plus "how much history". --force-major decides the pass type
                   (a major full rewrite of MEMORY.md instead of an incremental minor pass);
                   --compact-pct decides how much of session.jsonl that pass archives either
                   way. --force-major --compact-pct 100 is therefore the full consolidation:
                   archive everything and rewrite MEMORY.md from it. Neither flag changes the
                   other, and the cycle counter books the pass exactly as it would any other.

Prints whether compaction actually ran. Acquires the session lock for the duration of the
operation.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if compactRuntimeFile != "" {
			if _, err := adkAgent.LoadRuntimeConfigFile(compactRuntimeFile); err != nil {
				return err
			}
		}

		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> compact")
		}

		ctx, stop := signalCtx()
		defer stop()

		cfgOverride, err := buildCompactOverride(wsDir, agentID, compactMDFile, compactPct,
			cmd.Flags().Changed("compact-pct"))
		if err != nil {
			return err
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.CompactSession(ctx, &agentv1.CompactSessionRequest{
			AgentId:        agentID,
			Force:          true,
			ForceMajor:     compactForceMajor,
			ConfigOverride: cfgOverride,
			RuntimePath:    compactRuntimeFile,
			WorkspaceDir:   wsDir,
		})
		if err != nil {
			return err
		}

		if resp.GetCompacted() {
			fmt.Printf("Compacted agent %q session (%s/session.jsonl); MEMORY.md updated.\n", agentID, sdk.AgentDir(agentID))
		} else {
			fmt.Printf("No compaction performed for agent %q (session is empty).\n", agentID)
		}
		return nil
	},
}

// wackypub agent <agent_id> prompt [message] OR wackypub agent prompt <agent_id> [message]
var agentPromptCmd = &cobra.Command{
	Use:     "prompt [agent_id] [message]",
	Aliases: []string{"turn"},
	Short:   "Atomically append user message and generate agent response under a single lock",
	Long: `Appends a user-role turn and generates the assistant response in one call, holding the
session lock for both steps - the recommended way to drive an agent turn, since it can't race
with another process appending a turn in between the two steps the way separate "add" +
"generate" calls could.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  message    The user turn's text. Can also be supplied via the --message flag, or piped in on
             stdin. Exactly one of these three must be provided.

Prints the generated final-answer text to stdout (reasoning/thinking text is excluded from
what's printed, though it is still persisted to session.jsonl).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		defer func() {
			asyncFlag = false
		}()

		if asyncFlag {
			if strings.TrimSpace(os.Getenv(adkAgent.WackyprocSupervisedEnvVar)) == "" {
				return fmt.Errorf("--async requires %s in environment: the dispatch must be wackyproc-supervised (dangerous flag; output must be captured)", adkAgent.WackyprocSupervisedEnvVar)
			}
		}

		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		var userMsg string

		if len(args) >= 2 {
			agentID = args[0]
			userMsg = args[1]
		} else if len(args) == 1 {
			agentID = args[0]
			userMsg = messageFlag
		} else {
			userMsg = messageFlag
		}

		if userMsg == "" {
			if stdinIsPipe() {
				reader := bufio.NewReader(os.Stdin)
				bytesInput, err := io.ReadAll(reader)
				if err == nil {
					userMsg = string(bytesInput)
				}
			}
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> prompt [message]")
		}
		if userMsg == "" {
			return fmt.Errorf("user message is required. Provide via argument, --message flag, or stdin pipe")
		}

		ctx, stop := signalCtx()
		defer stop()
		if asyncFlag {
			ctx = adkAgent.WithSkipCycleCheck(ctx, true)
		}
		return printChunkStream(cmd.OutOrStdout(), addAndGenerateTurnStreamProto(sdk, ctx, agentID, userMsg, func(w string) {
			cmd.PrintErrln(w)
		}))
	},
}

// wackypub agent aside [agent_id] [message] OR wackypub agent aside <agent_id> <question>
var agentAsideCmd = &cobra.Command{
	Use:   "aside [agent_id] [message]",
	Short: "One-shot question on a forked in-memory session (tools denied, nothing persisted)",
	Long: `Asks the agent a one-shot question using its accumulated session context WITHOUT any
side effects: the session is forked in memory (same disposable-session shape as compaction),
tool invocation is denied (the model sees its tools but cannot run them), and nothing is
persisted - session.jsonl, MEMORY.md, scratchpad/, workspace git/trace events, and usage all
stay untouched. The aside takes no exclusive session lock, so it never blocks a live turn.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  message    The aside question. Can also be supplied via the --message flag, or piped in on
             stdin. Exactly one of these three must be provided.

Prints the streamed aside answer to stdout like a normal prompt. The main session is
byte-identical afterward.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		var userMsg string

		if len(args) >= 2 {
			agentID = args[0]
			userMsg = args[1]
		} else if len(args) == 1 {
			agentID = args[0]
			userMsg = messageFlag
		} else {
			userMsg = messageFlag
		}

		if userMsg == "" {
			if stdinIsPipe() {
				reader := bufio.NewReader(os.Stdin)
				bytesInput, err := io.ReadAll(reader)
				if err == nil {
					userMsg = string(bytesInput)
				}
			}
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> aside [message]")
		}
		if userMsg == "" {
			return fmt.Errorf("message is required. Provide via argument, --message flag, or stdin pipe")
		}

		ctx, stop := signalCtx()
		defer stop()
		text, err := asideQuestionProto(sdk, ctx, agentID, userMsg, func(w string) {
			cmd.PrintErrln(w)
		})
		if err != nil {
			return err
		}
		if text != "" {
			fmt.Println(text)
		}
		return nil
	},
}

// wackypub agent <agent_id> repl OR wackypub agent repl <agent_id>
var agentReplCmd = &cobra.Command{
	Use:   "repl [agent_id]",
	Short: "Interactive read-eval-print loop for driving an agent by hand",
	Long: `Reads lines from stdin in a loop, appending each as a user turn and generating/printing
the agent's response - the interactive way to drive an agent without quoting every message
through a separate "wackypub agent prompt" call.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Type "exit" or "quit", or press Ctrl+D, to end the session. Blank lines are ignored. A failed
turn prints an error and continues the loop rather than exiting.

Refuses to run when the current directory is an agent's own directory (same detection D41
uses for trace/workspace snapshot/tag/push) - this is an interactive tool for a human at a
real terminal, not something an agent should invoke on itself via run_command.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := refuseIfAgentContext("wackypub agent repl"); err != nil {
			return err
		}

		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		if len(args) >= 1 {
			agentID = args[0]
		}
		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> repl")
		}

		fmt.Printf("wackypub REPL - agent %q. Type \"exit\"/\"quit\" or press Ctrl+D to end.\n", agentID)
		ctx, stop := signalCtx()
		defer stop()
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
		for {
			fmt.Printf("%s> ", agentID)
			if !scanner.Scan() {
				fmt.Println()
				break
			}
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			if line == "exit" || line == "quit" {
				break
			}

			if err := printChunkStreamNoTrailing(cmd.OutOrStdout(), addAndGenerateTurnStreamProto(sdk, ctx, agentID, line, func(w string) {
				cmd.PrintErrln(w)
			})); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			fmt.Println()
		}
		return nil
	},
}

// wackypub agent <id> scratchpad ... OR wackypub agent scratchpad ...
var scratchpadCmd = &cobra.Command{
	Use:   "scratchpad",
	Short: "Manage persistent scratchpad entries for an agent (<ws_dir>/<agent_id>/scratchpad/)",
	Long:  "Create, read, list, search, and delete persistent scratchpad entries stored in <ws_dir>/<agent_id>/scratchpad/.",
}

var scratchpadCreateCmd = &cobra.Command{
	Use:   "create [agent_id] [message]",
	Short: "Store a text payload into an agent's persistent scratchpad",
	Long: `Creates a new scratchpad entry in <ws_dir>/<agent_id>/scratchpad/ with a generated 8-character pronounceable slug ID (e.g. katoruvo).

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  message    The text to store. Can also be supplied via --message flag or piped in on stdin.

The text is stored exactly as given: a <SCRATCHPAD_DATA ... /> macro in it is kept as
written, not filled in. Pass --expand-macros to fill in macros from the agent's own
scratchpad before storing (the create_scratchpad tool always does).

Atomic and collision-safe across processes. Automatically evicts the entry with the oldest mtime if capacity (300) is exceeded.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		var agentID string
		var content string

		if len(args) >= 2 {
			agentID = args[0]
			content = args[1]
		} else if len(args) == 1 {
			agentID = args[0]
			content = messageFlag
		} else {
			content = messageFlag
		}

		var binData []byte
		var binMime string
		if content == "" {
			if stdinIsPipe() {
				reader := bufio.NewReader(os.Stdin)
				bytesInput, err := io.ReadAll(reader)
				if err == nil {
					// Detect binary input by its bytes so a piped JPEG is stored as a binary
					// entry with the right type instead of a .txt file of raw bytes.
					if isBinary, mimeType := adkAgent.DetectBinaryData(bytesInput); isBinary {
						binData, binMime = bytesInput, mimeType
					} else {
						content = string(bytesInput)
					}
				}
			}
		}
		// Arguments and flags arrive as strings too; a binary payload passed that way is
		// still binary and must travel in the data field, not the text field.
		if binData == nil && content != "" {
			if isBinary, mimeType := adkAgent.DetectBinaryData([]byte(content)); isBinary {
				binData, binMime = []byte(content), mimeType
				content = ""
			}
		}

		if agentID == "" {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> scratchpad create [message]")
		}
		if content == "" && len(binData) == 0 {
			return fmt.Errorf("scratchpad content is required. Provide via argument, --message flag, or stdin pipe")
		}

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		req := &agentv1.CreateScratchpadRequest{
			AgentId:      agentID,
			CreatedBy:    "cli",
			WorkspaceDir: wsDir,
			ExpandMacros: scratchpadExpandMacros,
		}
		if len(binData) > 0 {
			req.Data = binData
			req.MimeType = binMime
		} else {
			req.Text = content
		}
		resp, err := client.CreateScratchpad(cmdCtx(cmd), req)
		if err != nil {
			return err
		}

		entry := resp.GetEntry()
		if len(entry.GetWarnings()) > 0 {
			for _, w := range entry.GetWarnings() {
				cmd.PrintErrln(w)
			}
		}

		fmt.Printf("Created scratchpad entry %q (%d bytes) for agent %q.\n", entry.GetEntryId(), entry.GetSize(), agentID)
		return nil
	},
}

var (
	scratchpadSkipLines    int
	scratchpadNumLines     int
	scratchpadExpandMacros bool
)

var scratchpadReadCmd = &cobra.Command{
	Use:   "read [agent_id] <entry_id>",
	Short: "Read stored text from an agent's scratchpad entry",
	Long: `Retrieves stored text content from <ws_dir>/<agent_id>/scratchpad/ by entry ID.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  entry_id   Required. The scratchpad entry ID to read (legacy 4-char or 8-char slug).

Pass --skip-lines N and/or --num-lines M for line-based pagination. Rejects binary (.dat) entries outright per D48.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		if len(args) < 2 {
			return fmt.Errorf("agent_id and entry_id are required. Usage: wackypub agent <agent_id> scratchpad read <entry_id>")
		}
		agentID := args[0]
		entryID := args[1]

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		req := &agentv1.GetScratchpadRequest{
			AgentId:      agentID,
			EntryId:      entryID,
			WorkspaceDir: wsDir,
		}
		if cmd.Flags().Changed("skip-lines") {
			s := int32(scratchpadSkipLines)
			req.SkipLines = &s
		}
		if cmd.Flags().Changed("num-lines") {
			n := int32(scratchpadNumLines)
			req.NumLines = &n
		}

		resp, err := client.GetScratchpad(cmdCtx(cmd), req)
		if err != nil {
			return err
		}

		out := resp.GetText()
		fmt.Print(out)
		if !strings.HasSuffix(out, "\n") && out != "" {
			fmt.Println()
		}
		return nil
	},
}

var scratchpadReadDataCmd = &cobra.Command{
	Use:   "read-data [agent_id] <entry_id>",
	Short: "Read raw bytes (binary or text) from a scratchpad entry",
	Long: `Retrieves the full raw bytes of a scratchpad entry from <ws_dir>/<agent_id>/scratchpad/ and writes them to stdout, so the output redirects straight to a file:
  wackypub agent <agent_id> scratchpad read-data <entry_id> > file

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  entry_id   Required. The scratchpad entry ID to read (legacy 4-char or 8-char slug).

Works for both binary (.dat) and text entries (D125): stdout carries only the entry bytes; the detected mime type and byte size are reported on stderr. Entries above the server cap (default 25 MiB, agent.MaxScratchpadDataReadBytes) are refused with ResourceExhausted.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		if len(args) < 2 {
			return fmt.Errorf("agent_id and entry_id are required. Usage: wackypub agent <agent_id> scratchpad read-data <entry_id>")
		}
		agentID := args[0]
		entryID := args[1]

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.GetScratchpadData(cmdCtx(cmd), &agentv1.GetScratchpadDataRequest{
			AgentId:      agentID,
			EntryId:      entryID,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}

		fmt.Fprintf(cmd.ErrOrStderr(), "mime_type=%s size=%d\n", resp.GetMimeType(), resp.GetSize())
		_, err = cmd.OutOrStdout().Write(resp.GetData())
		return err
	},
}

var scratchpadDiffCmd = &cobra.Command{
	Use:   "diff [agent_id] <before_id> <after_id>",
	Short: "Unified diff between two scratchpad entries",
	Long: `Renders a unified diff between two text entries of one agent, so an edit can be verified
without re-reading either version into context. Both entries are read in full from
<ws_dir>/<agent_id>/scratchpad/ by ID, and nothing is written.

Arguments:
  agent_id    Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  before_id   Required. Entry ID holding the earlier state.
  after_id    Required. Entry ID holding the later state.

Identical entries print nothing and exit 0. An entry ID that does not exist, or that is not a
valid ID, exits 2 and writes nothing. Binary entries are rejected the way the read verb rejects
them. A diff too large to read in one turn stays ordinary output: pipe it into the create verb to
store it as its own entry, then search and paginate that entry.

Typical loop: snapshot the files a refactor will touch, run the refactor, snapshot them again,
diff the pairs, then search the resulting patch for a symbol that should be gone entirely.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		if len(args) < 3 {
			return fmt.Errorf("agent_id, before_id and after_id are required. Usage: wackypub agent <agent_id> scratchpad diff <before_id> <after_id>")
		}
		agentID := args[0]

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.DiffScratchpadEntries(cmdCtx(cmd), &agentv1.DiffScratchpadEntriesRequest{
			AgentId:       args[0],
			BeforeEntryId: args[1],
			AfterEntryId:  args[2],
			WorkspaceDir:  wsDir,
		})
		if err != nil {
			return err
		}
		fmt.Print(resp.GetDiff())
		return nil
	},
}

var scratchpadListCmd = &cobra.Command{
	Use:   "list [agent_id]",
	Short: "List all live scratchpad entries for an agent",
	Long: `Lists metadata (ID, size, lines, created_by, is_binary, mime_type), ordered oldest-first by mtime, and capacity usage for all live scratchpad entries in <ws_dir>/<agent_id>/scratchpad/.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).

Outputs JSON metadata. Does not acquire the session lock.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		if len(args) < 1 {
			return fmt.Errorf("agent_id is required. Usage: wackypub agent <agent_id> scratchpad list")
		}
		agentID := args[0]

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		resp, err := client.ListScratchpads(cmdCtx(cmd), &agentv1.ListScratchpadsRequest{
			AgentId:      agentID,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}

		items := make([]adkAgent.ScratchpadItem, len(resp.GetEntries()))
		for i, e := range resp.GetEntries() {
			items[i] = adkAgent.ScratchpadItem{
				ID:        e.GetEntryId(),
				Size:      int(e.GetSize()),
				Lines:     int(e.GetLines()),
				CreatedBy: e.GetCreatedBy(),
				IsBinary:  e.GetIsBinary(),
				MIMEType:  e.GetMimeType(),
			}
		}

		result := struct {
			Entries []adkAgent.ScratchpadItem `json:"entries"`
			Count   int                       `json:"count"`
			Cap     int                       `json:"cap"`
		}{
			Entries: items,
			Count:   int(resp.GetTotalEntries()),
			Cap:     int(resp.GetMaxCapacity()),
		}

		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	},
}

var (
	scratchpadRegex           bool
	scratchpadCaseInsensitive bool
	scratchpadMaxResults      int
)

var scratchpadSearchCmd = &cobra.Command{
	Use:   "search [agent_id] <entry_id> <query>",
	Short: "Search a text scratchpad entry for matching lines",
	Long: `Searches a specific text scratchpad entry in <ws_dir>/<agent_id>/scratchpad/ for matching lines.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  entry_id   Required. The scratchpad entry ID to search (legacy 4-char or 8-char slug).
  query      Required. The text substring or regex pattern to search for.

Returns 1-indexed line numbers, precomputed skip_lines for get_scratchpad pagination, and truncated line text.
Rejects binary (.dat) entries outright per D48.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		if len(args) < 3 {
			return fmt.Errorf("agent_id, entry_id, and query are required. Usage: wackypub agent <agent_id> scratchpad search <entry_id> <query>")
		}
		agentID := args[0]
		entryID := args[1]
		query := args[2]

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		req := &agentv1.SearchScratchpadRequest{
			AgentId:      agentID,
			EntryId:      entryID,
			Query:        query,
			UseRegex:     scratchpadRegex,
			MaxResults:   int32(scratchpadMaxResults),
			WorkspaceDir: wsDir,
		}
		if scratchpadCaseInsensitive {
			val := false
			req.CaseSensitive = &val
		}

		resp, err := client.SearchScratchpad(cmdCtx(cmd), req)
		if err != nil {
			return err
		}

		matches := make([]adkAgent.ScratchpadMatch, len(resp.GetMatches()))
		for i, m := range resp.GetMatches() {
			matches[i] = adkAgent.ScratchpadMatch{
				Line:      int(m.GetLine()),
				SkipLines: int(m.GetSkipLines()),
				Text:      m.GetText(),
			}
		}

		res := &adkAgent.SearchScratchpadResult{
			ID:           resp.GetEntryId(),
			Query:        resp.GetQuery(),
			TotalMatches: int(resp.GetTotalMatches()),
			MaxResults:   int(resp.GetMaxResults()),
			Matches:      matches,
			Note:         resp.GetNote(),
		}

		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	},
}

var scratchpadDeleteCmd = &cobra.Command{
	Use:   "delete [agent_id] <entry_id>",
	Short: "Delete a scratchpad entry by ID",
	Long: `Deletes a specific text (.txt) or binary (.dat) scratchpad entry from <ws_dir>/<agent_id>/scratchpad/ per D48.

Arguments:
  agent_id   Required. Identifies the agent directory (<ws_dir>/<agent_id>).
  entry_id   Required. The scratchpad entry ID to delete (legacy 4-char or 8-char slug).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		if len(args) < 2 {
			return fmt.Errorf("agent_id and entry_id are required. Usage: wackypub agent <agent_id> scratchpad delete <entry_id>")
		}
		agentID := args[0]
		entryID := args[1]

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		_, err = client.DeleteScratchpad(cmdCtx(cmd), &agentv1.DeleteScratchpadRequest{
			AgentId:      agentID,
			EntryId:      entryID,
			WorkspaceDir: wsDir,
		})
		if err != nil {
			return err
		}

		fmt.Printf("Deleted scratchpad entry %q for agent %q.\n", entryID, agentID)
		return nil
	},
}

// ExecuteAgentDispatcher handles positional "wackypub agent <agent_id> <add|add-media|generate|prompt|cancel|repl|...>" syntax.
func executeAgentDispatcher(cmd *cobra.Command, args []string) error {
	if len(args) >= 2 {
		agentID := args[0]
		subCmd := args[1]

		if subCmd == "add" {
			remainingArgs := []string{agentID}
			if len(args) > 2 {
				remainingArgs = append(remainingArgs, args[2:]...)
			}
			return agentAddCmd.RunE(cmd, remainingArgs)
		} else if subCmd == "add-media" {
			return agentAddMediaCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "generate" {
			return agentGenerateCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "prompt" || subCmd == "turn" {
			remainingArgs := []string{agentID}
			if len(args) > 2 {
				remainingArgs = append(remainingArgs, args[2:]...)
			}
			return agentPromptCmd.RunE(cmd, remainingArgs)
		} else if subCmd == "repl" {
			return agentReplCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "strip-signatures" {
			return agentStripSignaturesCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "strip-thinking" {
			return agentStripThinkingCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "read-session" {
			return agentReadSessionCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "read-memory" {
			return agentReadMemoryCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "render-prompt" {
			return agentRenderPromptCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "compact" {
			return agentCompactCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "cancel" {
			return agentCancelCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "context" {
			return agentContextCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "watch" {
			remainingArgs := []string{agentID}
			if len(args) > 2 {
				remainingArgs = append(remainingArgs, args[2:]...)
			}
			return agentWatchCmd.RunE(cmd, remainingArgs)
		} else if subCmd == "aside" {
			remainingArgs := []string{agentID}
			if len(args) > 2 {
				remainingArgs = append(remainingArgs, args[2:]...)
			}
			return agentAsideCmd.RunE(cmd, remainingArgs)
		} else if subCmd == "hooks" {
			return agentHooksCmd.RunE(cmd, []string{agentID})
		} else if subCmd == "scratchpad" {
			if len(args) < 3 {
				return scratchpadCmd.Help()
			}
			action := args[2]
			rem := []string{agentID}
			if len(args) > 3 {
				rem = append(rem, args[3:]...)
			}
			switch action {
			case "create":
				return scratchpadCreateCmd.RunE(cmd, rem)
			case "read":
				return scratchpadReadCmd.RunE(cmd, rem)
			case "read-data":
				return scratchpadReadDataCmd.RunE(cmd, rem)
			case "diff":
				return scratchpadDiffCmd.RunE(cmd, rem)
			case "list":
				return scratchpadListCmd.RunE(cmd, rem)
			case "search":
				return scratchpadSearchCmd.RunE(cmd, rem)
			case "delete":
				return scratchpadDeleteCmd.RunE(cmd, rem)
			default:
				if isRegisteredSubcommand(scratchpadCmd, action) {
					return fmt.Errorf("scratchpad subcommand %q is registered but not supported in agent-first syntax", action)
				}
				return scratchpadCmd.Help()
			}
		}

		if reason, excluded := isAgentFirstExcluded(subCmd); excluded {
			return fmt.Errorf("subcommand %q is not supported in agent-first syntax: %s", subCmd, reason)
		}
		if isRegisteredSubcommand(cmd, subCmd) {
			return fmt.Errorf("subcommand %q is registered on 'agent' but not handled by agent-first dispatch", subCmd)
		}
	}

	return cmd.Help()
}

// AgentFirstDispatchStatus describes how a registered cobra subcommand is classified
// for agent-first syntax ("wackypub agent <agent_id> <subcommand>").
type AgentFirstDispatchStatus string

const (
	AgentFirstHandled  AgentFirstDispatchStatus = "handled"
	AgentFirstExcluded AgentFirstDispatchStatus = "excluded"
)

// AgentFirstClassification documents how a subcommand is classified for agent-first dispatch.
type AgentFirstClassification struct {
	Status    AgentFirstDispatchStatus
	Rationale string // Explains how it is dispatched or why it is excluded
}

// agentFirstClassifications documents the handled / excluded classification
// for every subcommand registered on agentCmd.
//
// Acceptance requirement (tasks/wackypub/agent-first-dispatch-drift):
// Every cobra-registered subcommand on agentCmd must either be handled by
// executeAgentDispatcher or explicitly excluded with a documented rationale.
// TestAgentFirstDispatch_CoverageAgainstCobraTable enforces that this table
// stays in sync with agentCmd.Commands(), eliminating silent two-sources-of-truth drift.
var agentFirstClassifications = map[string]AgentFirstClassification{
	"pause": {
		Status:    AgentFirstExcluded,
		Rationale: "Coordinator-grade: it changes the lifetime of another identity, so the agent-first form must not reach it.",
	},
	"resume": {
		Status:    AgentFirstExcluded,
		Rationale: "Coordinator-grade: it rewrites a parent allowlist entry, which the agent-first form would aim at the wrong target.",
	},
	"retire": {
		Status:    AgentFirstExcluded,
		Rationale: "Coordinator-grade: it archives a whole agent directory rather than addressing one.",
	},
	"delete": {
		Status:    AgentFirstExcluded,
		Rationale: "Coordinator-grade and destructive: it removes an archived child subtree and must never be reachable by hoisting an id.",
	},
	"orphans": {
		Status:    AgentFirstExcluded,
		Rationale: "Takes no agent id: it scans the workspace for children whose parent is gone.",
	},
	"spawn": {
		Status:    AgentFirstExcluded,
		Rationale: "Coordinator-grade: it creates a new identity rather than addressing an existing one, so the agent-first form would misread the child id as a target agent.",
	},
	"runtimes": {
		Status:    AgentFirstExcluded,
		Rationale: "Lists workspace runtime presets and takes no agent id, so there is no target to hoist.",
	},
	"add": {
		Status:    AgentFirstHandled,
		Rationale: "Appends a user turn to <ws>/<agent_id>/session.jsonl via agentAddCmd.RunE",
	},
	"add-media": {
		Status:    AgentFirstHandled,
		Rationale: "Attaches media to the agent session via agentAddMediaCmd.RunE",
	},
	"generate": {
		Status:    AgentFirstHandled,
		Rationale: "Generates an assistant turn for <agent_id> via agentGenerateCmd.RunE",
	},
	"prompt": {
		Status:    AgentFirstHandled,
		Rationale: "Appends message and generates response for <agent_id> via agentPromptCmd.RunE (aliases: turn)",
	},
	"aside": {
		Status:    AgentFirstHandled,
		Rationale: "Asks a side question to <agent_id> without modifying session via agentAsideCmd.RunE",
	},
	"repl": {
		Status:    AgentFirstHandled,
		Rationale: "Starts an interactive REPL session with <agent_id> via agentReplCmd.RunE",
	},
	"cancel": {
		Status:    AgentFirstHandled,
		Rationale: "Cancels an in-flight turn for <agent_id> via agentCancelCmd.RunE",
	},
	"strip-signatures": {
		Status:    AgentFirstHandled,
		Rationale: "Strips thought signatures from <agent_id>'s session via agentStripSignaturesCmd.RunE",
	},
	"strip-thinking": {
		Status:    AgentFirstHandled,
		Rationale: "Removes all thinking from <agent_id>'s session via agentStripThinkingCmd.RunE",
	},
	"read-session": {
		Status:    AgentFirstHandled,
		Rationale: "Reads session history for <agent_id> via agentReadSessionCmd.RunE",
	},
	"read-memory": {
		Status:    AgentFirstHandled,
		Rationale: "Reads memory for <agent_id> via agentReadMemoryCmd.RunE",
	},
	"render-prompt": {
		Status:    AgentFirstHandled,
		Rationale: "Renders the next LLM prompt for <agent_id> via agentRenderPromptCmd.RunE",
	},
	"compact": {
		Status:    AgentFirstHandled,
		Rationale: "Compacts session history for <agent_id> via agentCompactCmd.RunE",
	},
	"context": {
		Status:    AgentFirstHandled,
		Rationale: "Inspects context usage and headroom for <agent_id> via agentContextCmd.RunE",
	},
	"watch": {
		Status:    AgentFirstHandled,
		Rationale: "Live-streams session events for <agent_id> via agentWatchCmd.RunE",
	},
	"scratchpad": {
		Status:    AgentFirstHandled,
		Rationale: "Dispatches scratchpad CRUD subcommands for <agent_id> (create/read/diff/list/search/delete)",
	},
	"hooks": {
		Status:    AgentFirstHandled,
		Rationale: "Inspects installed lifecycle hooks for <agent_id> via agentHooksCmd.RunE",
	},
}

func isAgentFirstExcluded(name string) (string, bool) {
	if classification, ok := agentFirstClassifications[name]; ok {
		if classification.Status == AgentFirstExcluded {
			return classification.Rationale, true
		}
	}
	return "", false
}

func isRegisteredSubcommand(parent *cobra.Command, name string) bool {
	if parent == nil {
		return false
	}
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return true
		}
		for _, alias := range c.Aliases {
			if alias == name {
				return true
			}
		}
	}
	return false
}

func init() {
	// --message stays long-only here, and check cmd/root.go before ever giving it -m: -m was the
	// persistent --model shorthand, and a local -m on this flagset made cobra panic as soon as
	// --help (or completion) merged the two flag sets. That persistent flag is now gone, but the
	// panic was real and the shorthand stays free for whoever needs it first.
	agentAddCmd.Flags().StringVar(&messageFlag, "message", "", "User message content")
	agentPromptCmd.Flags().StringVar(&messageFlag, "message", "", "User message content")
	agentAsideCmd.Flags().StringVar(&messageFlag, "message", "", "User message content")
	agentPromptCmd.Flags().BoolVar(&asyncFlag, "async", false, "Skip call-chain cycle detection for supervised async dispatch")
	agentCompactCmd.Flags().StringVar(&compactMDFile, "md-file", "", "Path to alternate COMPACT.md file to use for compaction recipe")
	agentCompactCmd.Flags().StringVar(&compactRuntimeFile, "runtime", "", "Path to alternate runtime.json file to use for compaction")
	agentCompactCmd.Flags().BoolVar(&compactForceMajor, "force-major", false, "Force a major (full-rewrite) pass regardless of the cycle counters major-compact-every schedule")
	agentCompactCmd.Flags().Float64Var(&compactPct, "compact-pct", 0, "Override compact-pct from COMPACT.md for this invocation only: percent of session tokens to archive, 1-100")
	scratchpadCreateCmd.Flags().StringVar(&messageFlag, "message", "", "Scratchpad text payload")
	scratchpadCreateCmd.Flags().BoolVar(&scratchpadExpandMacros, "expand-macros", false, "Fill in <SCRATCHPAD_DATA ... /> macros from this agent's scratchpad before storing (default: store the text exactly as given)")

	scratchpadReadCmd.Flags().IntVar(&scratchpadSkipLines, "skip-lines", 0, "Number of lines to skip from start of entry")
	scratchpadReadCmd.Flags().IntVar(&scratchpadNumLines, "num-lines", 0, "Maximum number of lines to return")

	scratchpadSearchCmd.Flags().BoolVar(&scratchpadRegex, "regex", false, "Treat query as a regular expression pattern")
	scratchpadSearchCmd.Flags().BoolVar(&scratchpadCaseInsensitive, "case-insensitive", false, "Perform case-insensitive search (default: false)")
	scratchpadSearchCmd.Flags().IntVar(&scratchpadMaxResults, "max-results", 50, "Maximum number of matching lines to return")

	scratchpadCmd.AddCommand(scratchpadCreateCmd)
	scratchpadCmd.AddCommand(scratchpadReadCmd)
	scratchpadCmd.AddCommand(scratchpadReadDataCmd)
	scratchpadCmd.AddCommand(scratchpadDiffCmd)
	scratchpadCmd.AddCommand(scratchpadListCmd)
	scratchpadCmd.AddCommand(scratchpadSearchCmd)
	scratchpadCmd.AddCommand(scratchpadDeleteCmd)

	agentCmd.RunE = executeAgentDispatcher

	agentCmd.AddCommand(agentAddCmd)
	agentCmd.AddCommand(agentAddMediaCmd)
	agentCmd.AddCommand(agentGenerateCmd)
	agentCmd.AddCommand(agentPromptCmd)
	agentCmd.AddCommand(agentAsideCmd)
	agentCmd.AddCommand(agentReplCmd)
	agentCmd.AddCommand(agentCancelCmd)
	agentCmd.AddCommand(agentStripSignaturesCmd)
	agentCmd.AddCommand(agentStripThinkingCmd)
	agentReadSessionCmd.Flags().IntVar(&readSessionLastFlag, "last", 0, "Print only the last N turns")
	agentCmd.AddCommand(agentReadSessionCmd)
	agentCmd.AddCommand(agentReadMemoryCmd)
	agentCmd.AddCommand(agentRenderPromptCmd)
	agentCmd.AddCommand(agentCompactCmd)
	agentCmd.AddCommand(scratchpadCmd)
	agentContextCmd.Flags().BoolVar(&agentContextJSONFlag, "json", false, "Output report as JSON")
	agentCmd.AddCommand(agentContextCmd)

	agentWatchCmd.Flags().BoolVar(&watchRawFlag, "raw", false, "Emit JSONL-identical lines byte-for-byte")
	agentWatchCmd.Flags().Int64Var(&watchSinceSeqFlag, "since-seq", 0, "Resume streaming strictly after sequence number N")
	agentWatchCmd.Flags().Int32Var(&watchLastFlag, "last", 0, "Replay the last N events before live streaming")
	agentWatchCmd.Flags().BoolVar(&watchThoughtsFlag, "thoughts", false, "Render thought parts wrapped as <thought>...</thought>")
	agentWatchCmd.Flags().BoolVar(&watchToolCallsFlag, "tool-calls", false, "Render tool calls as [tool: name(args)] inline in turns")

	agentCmd.Flags().BoolVar(&watchRawFlag, "raw", false, "Emit JSONL-identical lines byte-for-byte")
	agentCmd.Flags().Int64Var(&watchSinceSeqFlag, "since-seq", 0, "Resume streaming strictly after sequence number N")
	agentCmd.Flags().Int32Var(&watchLastFlag, "last", 0, "Replay the last N events before live streaming")
	agentCmd.Flags().BoolVar(&watchThoughtsFlag, "thoughts", false, "Render thought parts wrapped as <thought>...</thought>")
	agentCmd.Flags().BoolVar(&watchToolCallsFlag, "tool-calls", false, "Render tool calls as [tool: name(args)] inline in turns")
	agentCmd.Flags().BoolVar(&asyncFlag, "async", false, "Skip call-chain cycle detection for supervised async dispatch")
	agentCmd.Flags().StringVar(&messageFlag, "message", "", "User message content")
	agentCmd.AddCommand(agentWatchCmd)

	RootCmd.AddCommand(agentCmd)
}

var readSessionLastFlag int

var agentContextJSONFlag bool

var agentContextCmd = &cobra.Command{
	Use:   "context [agent_id]",
	Short: "Inspect session context usage, limits, and token headroom",
	RunE: func(cmd *cobra.Command, args []string) error {
		var agentID string
		if len(args) > 0 {
			agentID = args[0]
		}
		if agentID == "" {
			return fmt.Errorf("agent ID is required")
		}
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		client, cleanup, err := adkAgent.ResolveAgentClient(cmdCtx(cmd), sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		report, err := client.InspectSessionContext(cmdCtx(cmd), &agentv1.InspectSessionContextRequest{
			AgentId: agentID,
		})
		if err != nil {
			return err
		}
		if agentContextJSONFlag {
			data, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				return fmt.Errorf("serializing agent context report: %w", err)
			}
			fmt.Println(string(data))
			return nil
		}

		fmt.Printf("Agent:       %s\n", report.GetAgentId())
		fmt.Printf("Model:       %s\n", report.GetModel())
		fmt.Printf("Context:     %d tokens (Threshold: %d / %.0f%% overhead)\n",
			report.GetContextWindow(), report.GetCompactionThreshold(), report.GetCompactionOverheadPct())
		fmt.Printf("Estimated:   %d total tokens (%.1f%% of threshold, %.1f%% of window)\n",
			report.GetEstimatedTotalTokens(), report.GetPercentToThreshold(), report.GetPercentToWindow())
		fmt.Printf("Breakdown:   %d turns tokens + %d prompt tokens + %d memory tokens\n",
			report.GetSessionTurnsTokens(), report.GetPromptTokensEstimate(), report.GetMemoryTokensEstimate())
		fmt.Printf("Session:     %d turns\n", report.GetTurnCount())
		if report.GetLastTotalTokens() > 0 {
			// Compaction no longer zeroes the provider readings, so a compacted session
			// still shows the numbers that drove the decision, labelled by when they were
			// taken rather than reported as reset.
			label := "Last Call:   "
			if report.GetCompacted() {
				label = "Pre-compact: "
			}
			fmt.Printf("%s%d prompt + %d candidates = %d total tokens\n",
				label, report.GetLastPromptTokens(), report.GetLastCandidatesTokens(), report.GetLastTotalTokens())
		}
		if report.GetCompacted() {
			fmt.Printf("Compacted:   yes (provider readings above are pre-compaction)\n")
		}
		return nil
	},
}

var (
	watchRawFlag       bool
	watchSinceSeqFlag  int64
	watchLastFlag      int32
	watchThoughtsFlag  bool
	watchToolCallsFlag bool
)

var agentWatchCmd = &cobra.Command{
	Use:   "watch [agent_id]",
	Short: "Stream or poll session events for an agent (turns, tool calls, compaction)",
	Long: `Streams session events (turns, tool calls, tool results, and compaction notices) for an agent.

The durable source is session.jsonl alone, ordered by monotonic sequence number (seq).
Tool activity that never reached a persisted turn, including a denied attempt and work
in progress, is delivered live to connected consumers only: disconnect and reconnect and
you receive the events of the turns still in the session, and nothing more.

Caveats for consumers:
  1. Trailing newlines: In --raw mode, each emitted line is the exact byte-for-byte JSONL
     record as persisted on disk, with newline termination normalized per line.

Human-mode flags (signal density). Both read the turn's content_json - the D120-faithful
content - never the deprecated parts field, which dropped thought and tool-call parts:
  --thoughts     render thought parts wrapped as <thought>...</thought> (default: off)
  --tool-calls   render tool calls as [tool: name(args)] inline in the turn line (default: off)`,
	RunE: func(cmd *cobra.Command, args []string) error {
		defer func() {
			watchRawFlag = false
			watchSinceSeqFlag = 0
			watchLastFlag = 0
			watchThoughtsFlag = false
			watchToolCallsFlag = false
		}()

		var agentID string
		if len(args) > 0 {
			agentID = args[0]
		}
		if agentID == "" {
			return fmt.Errorf("agent_id required")
		}

		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return err
		}
		sdk := newSDK(wsDir)

		ctx, cancel := signal.NotifyContext(cmdCtx(cmd), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		client, cleanup, err := adkAgent.ResolveAgentClient(ctx, sdk, agentID)
		if err != nil {
			return err
		}
		defer cleanup()

		req := &agentv1.SubscribeSessionRequest{
			AgentId:      agentID,
			WorkspaceDir: wsDir,
		}
		if watchSinceSeqFlag > 0 {
			req.Cursor = &agentv1.SubscribeSessionRequest_SinceSeq{SinceSeq: watchSinceSeqFlag}
		} else if watchLastFlag > 0 {
			req.Cursor = &agentv1.SubscribeSessionRequest_LastN{LastN: watchLastFlag}
		}

		stream, err := client.SubscribeSession(ctx, req)
		if err != nil {
			return err
		}

		for {
			resp, err := stream.Recv()
			if err != nil {
				if err == io.EOF || ctx.Err() != nil {
					return nil
				}
				return err
			}

			if resp.GetDroppedEvents() > 0 {
				if !watchRawFlag {
					fmt.Fprintf(os.Stderr, "[Notice: %d events dropped due to slow consumer]\n", resp.GetDroppedEvents())
				}
			}

			ev := resp.GetEvent()
			if ev == nil {
				continue
			}

			if watchRawFlag {
				if ev.GetRaw() != "" {
					fmt.Println(ev.GetRaw())
				}
			} else {
				renderHumanEvent(ev, watchThoughtsFlag, watchToolCallsFlag)
			}
		}
	},
}

func renderHumanEvent(ev *agentv1.SessionEvent, showThoughts, showToolCalls bool) {
	if ev == nil {
		return
	}
	switch e := ev.GetEvent().(type) {
	case *agentv1.SessionEvent_Turn:
		turn := e.Turn
		text := strings.TrimSpace(renderTurnBody(turn, showThoughts, showToolCalls))
		fmt.Printf("[Turn #%d %s] %s\n", ev.GetSeq(), turn.GetRole(), text)

	case *agentv1.SessionEvent_ToolCall:
		tc := e.ToolCall
		if tc.GetDenied() {
			fmt.Printf("[Tool #%d DENIED] %s(%s)\n", ev.GetSeq(), tc.GetToolName(), tc.GetArgsSummary())
		} else {
			fmt.Printf("[Tool #%d] %s(%s) [call_id=%s]\n", ev.GetSeq(), tc.GetToolName(), tc.GetArgsSummary(), tc.GetCallId())
		}

	case *agentv1.SessionEvent_ToolCallUpdate:
		tcu := e.ToolCallUpdate
		head := tcu.GetResultHead()
		if len(head) > 80 {
			// Explicit, unambiguous clip marker (Harness2 ADOPT #3) rather than a bare
			// "...": a reader must never mistake display truncation for literal content
			// that happened to end in three dots. The count here is only the bytes this
			// one display clip cut off GetResultHead() itself - bytes= on the same line
			// is the separate, already-existing total for the full underlying result.
			clipped := len(head) - 77
			head = fmt.Sprintf("%s…(+%d bytes — render truncation)", head[:77], clipped)
		}
		fmt.Printf("[Tool #%d %s] %s (bytes=%d) [call_id=%s]\n", ev.GetSeq(), strings.ToUpper(tcu.GetStatus()), head, tcu.GetResultBytes(), tcu.GetCallId())

	case *agentv1.SessionEvent_Compaction:
		comp := e.Compaction
		fmt.Printf("[Compaction #%d] %s\n", ev.GetSeq(), strings.TrimSpace(comp.GetSummary()))

	case *agentv1.SessionEvent_TokenDelta:
		fmt.Print(e.TokenDelta)

	case *agentv1.SessionEvent_Progress:
		fmt.Printf("[Progress #%d] %s\n", ev.GetSeq(), e.Progress)

	case *agentv1.SessionEvent_Usage:
		fmt.Printf("[Usage #%d] prompt=%d completion=%d total=%d\n", ev.GetSeq(), e.Usage.GetPromptTokens(), e.Usage.GetCompletionTokens(), e.Usage.GetTotalTokens())
	}
}

// renderTurnBody renders a turn's content for human display. Parts are read from
// content_json - the D120-faithful payload: thought flags and function calls survive
// there, while the deprecated parts field dropped them (D112). Thought parts render
// wrapped as <thought>...</thought> only when showThoughts is set, with the part text
// bytes preserved exactly between the tags; function calls render as [tool: name(args)]
// only when showToolCalls is set. Events without content_json (or with unparseable
// content_json) fall back to the deprecated parts rendering.
func renderTurnBody(turn *agentv1.SessionTurn, showThoughts, showToolCalls bool) string {
	if cj := turn.GetContentJson(); cj != "" {
		var content genai.Content
		if err := json.Unmarshal([]byte(cj), &content); err == nil {
			var segments []string
			for _, p := range content.Parts {
				if p == nil {
					continue
				}
				switch {
				case p.FunctionCall != nil:
					if showToolCalls {
						segments = append(segments, renderFunctionCall(p.FunctionCall))
					}
				case p.Thought:
					if showThoughts {
						segments = append(segments, "<thought>"+p.Text+"</thought>")
					}
				case p.Text != "":
					segments = append(segments, p.Text)
				}
			}
			return strings.Join(segments, " ")
		}
	}
	var textParts []string
	for _, p := range turn.GetParts() {
		if p.GetText() != "" {
			textParts = append(textParts, p.GetText())
		}
	}
	return strings.Join(textParts, " ")
}

// renderFunctionCall renders a tool call as [tool: name(args)], with args as compact
// JSON. encoding/json sorts map keys, so the output is deterministic for a given call.
func renderFunctionCall(fc *genai.FunctionCall) string {
	if fc == nil {
		return ""
	}
	if fc.Args == nil {
		return "[tool: " + fc.Name + "()]"
	}
	b, err := json.Marshal(fc.Args)
	if err != nil {
		return "[tool: " + fc.Name + "(<unserializable args>)]"
	}
	return "[tool: " + fc.Name + "(" + string(b) + ")]"
}
