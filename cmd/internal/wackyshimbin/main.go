package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type shimImpl struct {
	agentv1.UnimplementedAgentServiceServer
	behavior       string
	bridgeLockPath string
}

func (s *shimImpl) InspectAgent(ctx context.Context, req *agentv1.InspectAgentRequest) (*agentv1.InspectAgentResponse, error) {
	return &agentv1.InspectAgentResponse{
		AgentId:        req.GetAgentId(),
		AgentDir:       "/tmp/shim/" + req.GetAgentId(),
		AgentDirExists: true,
	}, nil
}

func (s *shimImpl) ReadSession(ctx context.Context, req *agentv1.ReadSessionRequest) (*agentv1.ReadSessionResponse, error) {
	return &agentv1.ReadSessionResponse{
		Turns: []*agentv1.SessionTurn{
			{
				Role: "assistant",
				Parts: []*agentv1.SessionPart{
					{
						Text: "echo from shim: " + req.GetAgentId(),
					},
				},
			},
		},
	}, nil
}

func (s *shimImpl) GetScratchpadData(ctx context.Context, req *agentv1.GetScratchpadDataRequest) (*agentv1.GetScratchpadDataResponse, error) {
	if s.behavior != "scratchdata" {
		return nil, status.Error(codes.Unimplemented, "GetScratchpadData is only served by the scratchdata behavior")
	}
	const size = 5 << 20 // over grpc-go's 4 MiB client receive default
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return &agentv1.GetScratchpadDataResponse{
		Data:     data,
		MimeType: "application/octet-stream",
		Size:     int64(size),
	}, nil
}

func (s *shimImpl) GenerateTurn(ctx context.Context, req *agentv1.GenerateTurnRequest) (*agentv1.GenerateTurnResponse, error) {
	return &agentv1.GenerateTurnResponse{
		Text: "canned generate turn for " + req.GetAgentId(),
		Usage: &agentv1.TurnUsage{
			PromptTokens:     10,
			CompletionTokens: 20,
			TotalTokens:      30,
			Backend:          "wackyshimbin",
		},
	}, nil
}

func (s *shimImpl) GenerateTurnStream(req *agentv1.GenerateTurnStreamRequest, stream agentv1.AgentService_GenerateTurnStreamServer) error {
	if s.behavior == "crash-mid-stream" {
		_ = stream.Send(&agentv1.GenerateTurnStreamResponse{Text: "chunk 1"})
		_ = stream.Send(&agentv1.GenerateTurnStreamResponse{Text: "chunk 2"})
		time.Sleep(30 * time.Millisecond)
		os.Exit(1)
	}

	if strings.HasPrefix(s.behavior, "stream-n=") {
		nStr := strings.TrimPrefix(s.behavior, "stream-n=")
		// a malformed knob falls back to the zero default, which is the shim's contract.
		n, _ := strconv.Atoi(nStr)
		for i := 1; i <= n; i++ {
			if err := stream.Send(&agentv1.GenerateTurnStreamResponse{
				Text: fmt.Sprintf("chunk %d", i),
			}); err != nil {
				return err
			}
		}
		return nil
	}

	return stream.Send(&agentv1.GenerateTurnStreamResponse{Text: "echo: " + req.GetAgentId()})
}

func (s *shimImpl) AddAndGenerateTurnStream(req *agentv1.AddAndGenerateTurnStreamRequest, stream agentv1.AgentService_AddAndGenerateTurnStreamServer) error {
	if s.behavior == "block-until-cancel" {
		// Turn is "running": hold the bridge lock (like wackyacp's
		// acp-session.lock) for the whole turn, then hold the stream open
		// until the client's context ends (a cancel SIGTERMs this process),
		// then return cleanly so the bridge process exits.
		release, err := holdBridgeLock(s.bridgeLockPath)
		if err != nil {
			return err
		}
		defer release()
		<-stream.Context().Done()
		return nil
	}
	return stream.Send(&agentv1.AddAndGenerateTurnStreamResponse{Text: "echo: " + req.GetUserMessage()})
}

func (s *shimImpl) AsideQuestion(ctx context.Context, req *agentv1.AsideQuestionRequest) (*agentv1.AsideQuestionResponse, error) {
	return &agentv1.AsideQuestionResponse{
		Text:        "aside from shim: " + req.GetQuestion(),
		ToolDenials: 3,
		Usage: &agentv1.TurnUsage{
			PromptTokens:     7,
			CompletionTokens: 8,
			TotalTokens:      15,
			Backend:          "wackyshimbin",
		},
	}, nil
}

func (s *shimImpl) Trace(ctx context.Context, req *agentv1.TraceRequest) (*agentv1.TraceResponse, error) {
	return &agentv1.TraceResponse{
		TargetAgentId: req.GetAgentId(),
	}, nil
}

// holdBridgeLock flocks the given path (when non-empty) and records this
// process's PID as an advisory hint, mirroring wackyacp's session.AcquireLock
// on acp-session.lock: the bridge holds it for the whole lifetime of a turn,
// so a cancel that finds session.lock empty can still reach this process
// through the bridge lock's kernel /proc/locks holder.
func holdBridgeLock(path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(fmt.Sprintf("%d\n", os.Getpid()))
	_ = f.Sync()
	return func() {
		_ = f.Truncate(0)
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func main() {
	behavior := flag.String("behavior", "echo", "Behavior configuration for test assertions")
	bridgeLockPath := flag.String("bridge-lock", "", "path to a lock file to hold (flock) for the duration of each turn, like wackyacp holds acp-session.lock")
	bridgeLockAtStart := flag.Bool("bridge-lock-at-start", false, "hold the bridge lock from process start until exit, like wackyacp")
	flag.Parse()

	if *behavior == "never-starts" {
		os.Exit(1)
	}

	if strings.HasPrefix(*behavior, "slow-exit=") {
		secStr := strings.TrimPrefix(*behavior, "slow-exit=")
		// a malformed knob falls back to the zero default, which is the shim's contract.
		sec, _ := strconv.Atoi(secStr)
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)
		go func() {
			<-sigCh
			time.Sleep(time.Duration(sec) * time.Second)
			os.Exit(0)
		}()
	}

	// --bridge-lock-at-start: hold the bridge lock from process start
	// until exit, like wackyacp holds acp-session.lock.
	if *bridgeLockAtStart && *bridgeLockPath != "" {
		release, err := holdBridgeLock(*bridgeLockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "shim: bridge lock at start: %v\n", err)
			os.Exit(1)
		}
		defer release()
	}
	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, &shimImpl{behavior: *behavior, bridgeLockPath: *bridgeLockPath})
	conn := stdio.NewConn(os.Stdin, os.Stdout)

	// ServeContext returns when the client closes stdin (EOF) or cancels; the
	// shim then exits like the product stdio service mode (per-call lifecycle).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := stdio.ServeContext(ctx, srv, conn); err != nil {
		fmt.Fprintf(os.Stderr, "shim serve error: %v\n", err)
		os.Exit(1)
	}
}
