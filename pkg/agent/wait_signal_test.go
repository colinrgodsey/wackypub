package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

// waitSignalWorld builds an agent whose stub model blocks on its first
// request until release closes, then answers immediately.
func waitSignalWorld(t *testing.T) (*AgentSDK, string, string, *atomic.Int32, chan struct{}) {
	t.Helper()
	wsDir := t.TempDir()
	agentID := "wait-signal-bot"
	agentDir := filepath.Join(wsDir, agentID)
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("System prompt"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, RootMarkerFile), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, AllowedAgentsFile), []byte(agentID+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteSessionTurns(agentDir, []*genai.Content{genai.NewContentFromText("seed", "user")}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, string(body))
	}))
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(agentDir, "runtime.json"), []byte(`{"provider":"openai","model":"m","endpoint":"`+srv.URL+`","contextWindow":100000}`), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(wsDir)
	return NewSDK(wsDir), wsDir, agentID, &calls, release
}

// collectSignals runs one impl turn and records waiting/started signals
// in order, returning when the turn ends.
func collectSignals(sdk *AgentSDK, wsDir, agentID, msg string, reportWaiting bool) ([]string, error) {
	var signals []string
	var lastErr error
	for _, err := range sdk.addAndGenerateTurnStreamImplWorkspace(context.Background(), wsDir, agentID, msg, reportWaiting,
		func(int) { signals = append(signals, "waiting") },
		func() { signals = append(signals, "started") }, nil) {
		if err != nil {
			lastErr = err
			break
		}
	}
	return signals, lastErr
}

func TestWaitingSignal_IdleAgentSendsStartedOnly(t *testing.T) {
	sdk, wsDir, agentID, _, release := waitSignalWorld(t)
	close(release) // model answers immediately
	signals, err := collectSignals(sdk, wsDir, agentID, "hi", true)
	if err != nil {
		t.Fatalf("turn error: %v", err)
	}
	if len(signals) != 1 || signals[0] != "started" {
		t.Fatalf("idle agent: want [started], got %v", signals)
	}
}

func TestWaitingSignal_OptOutSendsNothing(t *testing.T) {
	sdk, wsDir, agentID, _, release := waitSignalWorld(t)
	close(release)
	signals, err := collectSignals(sdk, wsDir, agentID, "hi", false)
	if err != nil {
		t.Fatalf("turn error: %v", err)
	}
	if len(signals) != 0 {
		t.Fatalf("opted out: want no signals, got %v", signals)
	}
}

func TestWaitingSignal_BusyAgentWaitsThenStarts(t *testing.T) {
	sdk, wsDir, agentID, calls, release := waitSignalWorld(t)
	done1 := make(chan error, 1)
	go func() {
		_, err := collectSignals(sdk, wsDir, agentID, "first", false)
		done1 <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if calls.Load() < 1 {
		t.Fatal("first turn never reached the model")
	}
	signalsCh := make(chan []string, 1)
	go func() {
		s, _ := collectSignals(sdk, wsDir, agentID, "second", true)
		signalsCh <- s
	}()
	select {
	case s := <-signalsCh:
		t.Fatalf("second turn finished before release: %v", s)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	select {
	case s := <-signalsCh:
		if len(s) != 2 || s[0] != "waiting" || s[1] != "started" {
			t.Fatalf("busy agent: want [waiting started], got %v", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second turn did not finish")
	}
	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("first turn error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first turn did not finish")
	}
}
