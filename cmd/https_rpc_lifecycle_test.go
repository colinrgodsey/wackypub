package cmd

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// startRPCServeBuf is startRPCServe but keeps the process handle and a stderr buffer so
// a test can signal the server and inspect what it wrote on the way out.
func startRPCServeBuf(t *testing.T, token string) (string, string, *exec.Cmd, *syncBuf, string) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	ls := freeAddr(t)
	t.Setenv("WACKYPUB_SERVE_TOKEN", token)
	cmd := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", ls, "--ws-listen", addr)
	cmd.Dir = ws
	buf := &syncBuf{}
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	for i := 0; i < 100; i++ {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return addr, ws, cmd, buf, ls
}

func stubWorkspace(t *testing.T, ws, url string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ws, "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+url+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "stub", "AGENTS.md"), []byte("# stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "stub", "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+url+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// T1: a streaming RPC must end with io.EOF, not an error, and a missing agent must
// report the same code over the RPC face as over plain TCP.
func TestHTTPSRPCStreamEndsCleanly(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws, _, _, _ := startRPCServeBuf(t, "tok")
	stubWorkspace(t, ws, stub.URL)
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")

	stream, err := cli.AddAndGenerateTurnStream(context.Background(), &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "stub", UserMessage: "ping"})
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	var text string
	for {
		resp, err := stream.Recv()
		if err != nil {
			if err.Error() != "EOF" && !strings.Contains(err.Error(), "EOF") {
				t.Fatalf("stream did not end with io.EOF: %v", err)
			}
			break
		}
		text += resp.GetText()
	}
	if !strings.Contains(text, "stub-reply") {
		t.Fatalf("reply missing: %q", text)
	}

	// A missing agent must not come back as Internal on the RPC face.
	_, err = cli.AddAndGenerateTurnStream(context.Background(), &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "nobody", UserMessage: "x"})
	if err != nil {
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("nobody: not a status error: %v", err)
	}
	if st.Code() == codes.Internal {
		t.Fatalf("nobody came back as Internal, want the plain-TCP code: %v", err)
	}
}

// T2: a successful RPC must not leave "rpc panic" on the server's stderr.
func TestHTTPSRPCNoPanicOnSuccess(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws, _, buf, _ := startRPCServeBuf(t, "tok")
	stubWorkspace(t, ws, stub.URL)
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	resp, err := cli.AddAndGenerateTurn(context.Background(), &agentv1.AddAndGenerateTurnRequest{AgentId: "stub", UserMessage: "ping"})
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	if !strings.Contains(resp.GetText(), "stub-reply") {
		t.Fatalf("reply missing: %q", resp.GetText())
	}
	if s := buf.String(); strings.Contains(s, "rpc panic") {
		t.Fatalf("server stderr contains rpc panic: %s", s)
	}
}

// T3: SIGTERM mid-turn must let the in-flight prompt finish and the server exit 0.
func TestHTTPSRPCSigtermDrains(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws, cmd, buf, _ := startRPCServeBuf(t, "tok")
	stubWorkspace(t, ws, stub.URL)
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	done := make(chan string, 1)
	go func() {
		resp, err := cli.AddAndGenerateTurn(context.Background(), &agentv1.AddAndGenerateTurnRequest{AgentId: "stub", UserMessage: "ping"})
		if err != nil {
			done <- "err:" + err.Error()
			return
		}
		done <- resp.GetText()
	}()
	time.Sleep(300 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal: %v", err)
	}
	select {
	case got := <-done:
		if !strings.Contains(got, "stub-reply") {
			t.Fatalf("prompt did not complete with the stub reply: %q stderr=%s", got, buf.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("prompt never completed after SIGTERM")
	}
	wc := make(chan *os.ProcessState, 1)
	go func() { ps, _ := cmd.Process.Wait(); wc <- ps }()
	select {
	case ps := <-wc:
		if ps.ExitCode() != 0 {
			t.Fatalf("tcp-serve exit code %d, want 0", ps.ExitCode())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("tcp-serve did not exit after SIGTERM")
	}
}

var _ = codes.OK
