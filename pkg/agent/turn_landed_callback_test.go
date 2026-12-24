package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/genai"
)

func TestTurnLandedCallbackIgnoresOtherCallersTurns(t *testing.T) {
	sdk, agentDir := newPhase2Workspace(t, "callback")
	srv := streamingTurnServer(t)
	defer srv.Close()
	runtimeJSON := fmt.Sprintf(`{"model":"test-model","endpoint":%q}`, srv.URL)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(runtimeJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	lock, err := AcquireSessionLockContext(ctx, agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	streamCtx := WithTurnLandedCallback(ctx, func() { calls.Add(1) })
	stream := NewInProcessStream[agentv1.AddAndGenerateTurnStreamResponse](streamCtx, 8)
	errCh := make(chan error, 1)
	go func() {
		defer stream.Close()
		errCh <- sdk.AddAndGenerateTurnStream(
			&agentv1.AddAndGenerateTurnStreamRequest{AgentId: "callback", UserMessage: "hello"}, stream)
	}()

	// The RPC is blocked on the lock held by another caller. Turns landing from
	// that caller must not count as our message landing.
	time.Sleep(100 * time.Millisecond)
	for _, text := range []string{"other caller tool call", "other caller tool result", "other caller model turn"} {
		if _, err := AppendSessionContent(agentDir, genai.NewContentFromText(text, "model")); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("callback fired for another caller's turns: %d", got)
	}

	lock.Release()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected exactly one landing callback, got %d", got)
	}
	for range stream.Chunks() {
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback fired more than once: %d", got)
	}
}
