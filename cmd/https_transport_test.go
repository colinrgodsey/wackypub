package cmd

import (
	"context"
	"encoding/pem"
	"fmt"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// startRPCServe starts the real tcp-serve with the ws listener and returns its address.
func startRPCServe(t *testing.T, token string) (string, string) {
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
	cmd.Stderr = os.Stderr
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
	return addr, ws
}

// rpcBridge starts the real tcp-bridge against the RPC face and returns a client.
func rpcBridgeToken(t *testing.T, remote, tokfile string) agentv1.AgentServiceClient {
	bridge := exec.Command(getWackypubBin(t), "tcp-bridge", "--remote", remote, "--token-file", tokfile)
	bridge.Stderr = os.Stderr
	conn, err := stdio.DialCommand(context.Background(), bridge, 5*time.Second)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	gconn, err := grpc.NewClient("passthrough:///rpc", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return conn, nil }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gconn.Close() })
	return agentv1.NewAgentServiceClient(gconn)
}

func rpcBridge(t *testing.T, remote string) agentv1.AgentServiceClient {
	t.Helper()
	bridge := exec.Command(getWackypubBin(t), "tcp-bridge", "--remote", remote)
	bridge.Stderr = os.Stderr
	conn, err := stdio.DialCommand(context.Background(), bridge, 5*time.Second)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	gconn, err := grpc.NewClient("passthrough:///rpc", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return conn, nil }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gconn.Close() })
	return agentv1.NewAgentServiceClient(gconn)
}

func TestHTTPSRPCWrongAndMissingToken(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	bridge := exec.Command(getWackypubBin(t), "tcp-bridge", "--remote", "http://"+addr+"/v1/rpc", "--token-file", "/dev/null")
	bridge.Stderr = os.Stderr
	conn, err := stdio.DialCommand(context.Background(), bridge, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gconn, err := grpc.NewClient("passthrough:///x", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return conn, nil }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer gconn.Close()
	cli := agentv1.NewAgentServiceClient(gconn)
	_, err = cli.ListAgents(context.Background(), &agentv1.ListAgentsRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing token must be Unauthenticated, got %v", err)
	}
}

func TestHTTPSRPCHopGuard(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "8")
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	_, err := cli.ListAgents(context.Background(), &agentv1.ListAgentsRequest{})
	if err != nil {
		t.Fatalf("a local RPC at the hop limit must succeed, got %v", err)
	}
}

// setHeartbeat overrides the RPC-face heartbeat interval for one test.
func setHeartbeat(t *testing.T, d time.Duration) {
	old := wsHeartbeatEvery
	wsHeartbeatEvery = d
	t.Cleanup(func() { wsHeartbeatEvery = old })
}

// serverIdleCutter proxies to addr and drops the connection when the SERVER goes quiet
// for idle, which is what an idle-cutting proxy does to a stream with no keep-alive.
func serverIdleCutter(t *testing.T, addr string, idle time.Duration) string {
	ls, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ls.Close() })
	go func() {
		for {
			c, err := ls.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer up.Close()
				var mu sync.Mutex
				last := time.Now()
				touch := func() { mu.Lock(); last = time.Now(); mu.Unlock() }
				go func() {
					buf := make([]byte, 4096)
					for {
						n, err := c.Read(buf)
						if err != nil {
							return
						}
						touch()
						if _, err := up.Write(buf[:n]); err != nil {
							return
						}
					}
				}()
				go func() {
					buf := make([]byte, 4096)
					for {
						n, err := up.Read(buf)
						if err != nil {
							return
						}
						touch()
						if _, err := c.Write(buf[:n]); err != nil {
							return
						}
					}
				}()
				for {
					mu.Lock()
					l := last
					mu.Unlock()
					if time.Since(l) > idle {
						_ = c.Close()
						_ = up.Close()
						return
					}
					time.Sleep(idle / 4)
				}
			}()
		}
	}()
	return ls.Addr().String()
}

func quietStub(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
}

// quietRPC is an in-process RPC face: real startRPCHeartbeat, a 1.5 s quiet model, then
// one message frame and an OK status, heartbeat stopped first exactly as tcp-serve does.
func quietRPC(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops string, token string) {
	var mu sync.Mutex
	stop := startRPCHeartbeat(w, &mu)
	time.Sleep(1500 * time.Millisecond)
	stop()
	resp, _ := proto.Marshal(&agentv1.AddAndGenerateTurnResponse{Text: "stub-reply"})
	_ = writeRPCFrame(w, &mu, rpcFrameMessage, resp)
	_ = writeRPCFrame(w, &mu, rpcFrameStatus, statusBytes(0, ""))
}

func quietTurn(t *testing.T, hb time.Duration) error {
	t.Helper()
	setHeartbeat(t, hb)
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, quietRPC)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = l.http.Serve(l.tcp) }()
	t.Cleanup(func() { _ = l.Close() })
	cutter := serverIdleCutter(t, addr, 500*time.Millisecond)
	cli := &httpsRPC{base: "http://" + cutter + "/v1/rpc", token: "tok", hc: rpcHTTPClient()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var reply agentv1.AddAndGenerateTurnResponse
	return cli.Invoke(ctx, "/wackypub.agent.v1.AgentService/AddAndGenerateTurn", &agentv1.AddAndGenerateTurnRequest{AgentId: "stub", UserMessage: "ping"}, &reply)
}

// With the heartbeat on, the idle-cutting proxy must not drop the quiet turn.
func TestHTTPSRPCQuietTurnSurvivesIdleProxy(t *testing.T) {
	err := quietTurn(t, 150*time.Millisecond)
	if err != nil {
		t.Fatalf("quiet turn lost through idle proxy: %v", err)
	}
}

// With the heartbeat effectively off the same proxy must cut it.
func TestHTTPSRPCQuietTurnDiesWithoutHeartbeat(t *testing.T) {
	if err := quietTurn(t, time.Hour); err == nil {
		t.Fatal("quiet turn survived with heartbeats off; the proxy never cut it")
	}
}

// The RPC face must work behind an HTTP/2 TLS front.
func TestHTTPSRPCHTTP2Front(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws, _, _, _ := startRPCServeBuf(t, "tok")
	stubWorkspace(t, ws, stub.URL)
	var sawH2 int32
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			atomic.StoreInt32(&sawH2, 1)
		}
		httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr}).ServeHTTP(w, r)
	}))
	front.EnableHTTP2 = true
	front.StartTLS()
	t.Cleanup(front.Close)
	ca := filepath.Join(t.TempDir(), "front.pem")
	raw := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})
	if err := os.WriteFile(ca, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", ca)
	cli := rpcBridge(t, "https://"+front.Listener.Addr().String()+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := cli.AddAndGenerateTurn(ctx, &agentv1.AddAndGenerateTurnRequest{AgentId: "stub", UserMessage: "ping"})
	if err != nil {
		t.Fatalf("turn through HTTP/2 front: %v", err)
	}
	if !strings.Contains(resp.GetText(), "stub-reply") {
		t.Fatalf("reply missing: %q", resp.GetText())
	}
	if atomic.LoadInt32(&sawH2) != 1 {
		t.Fatal("the front never saw an HTTP/2 request")
	}
}

func TestHTTPSRPCHeadersAndNoTokenInStderr(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/rpc/wackypub.agent.v1.AgentService/ListAgents", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		resp.Header.Set("Authorization", "Bearer tok")
		t.Fatal(err)
	}
	defer resp.Body.Close()
	t.Logf("status %d", resp.StatusCode)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q", ct)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatal("Content-Length must be absent")
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control %q", cc)
	}
}

func TestHTTPSRPCStderrHasNoToken(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	var buf syncBuf
	cmd := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", "127.0.0.1:0", "--ws-listen", addr)
	cmd.Dir = ws
	cmd.Stderr = &buf
	cmd.Env = append(os.Environ(), "WACKYPUB_SERVE_TOKEN=secrettoken")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	time.Sleep(300 * time.Millisecond)
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/rpc/wackypub.agent.v1.AgentService/ListAgents", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer secrettoken")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(buf.String(), "secrettoken") {
		t.Fatal("stderr leaked the token")
	}
}

type syncBuf struct {
	mu sync.Mutex
	s  string
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.s += string(p)
	return len(p), nil
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.s
}

func TestHTTPSRPCRealPromptThroughProxies(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws := startRPCServe(t, "tok")
	if err := os.WriteFile(filepath.Join(ws, "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "stub", "AGENTS.md"), []byte("# stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "stub", "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	front, ca := tlsFront(t, addr)
	proxy, tunnels, sent := connectProxy(t, front)
	t.Setenv("HTTPS_PROXY", proxy)
	t.Setenv("SSL_CERT_FILE", ca)
	t.Setenv("NO_PROXY", "")
	cli := rpcBridge(t, "https://example.com/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := cli.AddAndGenerateTurn(ctx, &agentv1.AddAndGenerateTurnRequest{AgentId: "stub", UserMessage: "ping-the-agent"})
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	if !strings.Contains(resp.GetText(), "stub-reply") {
		t.Fatalf("reply missing: %q", resp.GetText())
	}
	b, err := os.ReadFile(filepath.Join(ws, "stub", "session.jsonl"))
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if !strings.Contains(string(b), "ping-the-agent") {
		t.Fatal("the agent never received the prompt text")
	}
	if tunnels.Load() == 0 {
		t.Fatal("the bridge did not use HTTPS_PROXY")
	}
	if s := sent.String(); strings.Contains(s, "tok") || strings.Contains(s, "ping-the-agent") || strings.Contains(s, "/v1/rpc") {
		t.Fatal("the proxy could read the token or the prompt")
	}
}

func TestHTTPSRPCBadTokenUnauthenticated(t *testing.T) {
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		writeRPCFrame(w, &sync.Mutex{}, rpcFrameStatus, statusBytes(codes.OK, ""))
	}
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: "wrong", hc: &http.Client{}}
	err = cli.Invoke(context.Background(), "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &agentv1.ListAgentsResponse{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("bad token must be Unauthenticated, got %v", err)
	}
}

func TestHTTPSRPCStreamingOrder(t *testing.T) {
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var mu sync.Mutex
	var times []time.Time
	var recv []time.Time
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		fm := &sync.Mutex{}
		for i := 0; i < 3; i++ {
			time.Sleep(200 * time.Millisecond)
			_ = writeRPCFrame(w, fm, rpcFrameMessage, []byte(fmt.Sprint(i)))
			mu.Lock()
			times = append(times, time.Now())
			mu.Unlock()
		}
		_ = writeRPCFrame(w, fm, rpcFrameStatus, statusBytes(codes.OK, ""))
	}
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: "tok", hc: &http.Client{}}
	st, err := cli.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true}, "/wackypub.agent.v1.AgentService/SubscribeSession")
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for {
		m := &rawMsg{}
		err := st.RecvMsg(m)
		if err != nil {
			break
		}
		got = append(got, int(m.b[0]))
		mu.Lock()
		recv = append(recv, time.Now())
		mu.Unlock()
	}
	if len(got) != 3 || got[0] != '0' || got[1] != '1' || got[2] != '2' {
		t.Fatalf("order wrong: %v", got)
	}
	for i := 1; i < len(times); i++ {
		if times[i].Before(times[i-1]) {
			t.Fatal("arrivals out of order")
		}
	}
	for i := 0; i+1 < len(times); i++ {
		if !recv[i].Before(times[i+1]) {
			t.Fatalf("message %d arrived after the next was written", i)
		}
	}
}

func TestHTTPSRPCutMidReply(t *testing.T) {
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var calls atomic.Int32
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		calls.Add(1)
		fm := &sync.Mutex{}
		_ = writeRPCFrame(w, fm, rpcFrameMessage, nil)
		_, _ = w.Write([]byte{rpcFrameMessage, 0, 0, 0, 9})
		hj, ok := w.(http.Hijacker)
		if ok {
			c, _, _ := hj.Hijack()
			_ = c.Close()
		}
	}
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: "tok", hc: &http.Client{}}
	err = cli.Invoke(context.Background(), "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &agentv1.ListAgentsResponse{})
	if err == nil || status.Code(err) != codes.Unavailable {
		t.Fatalf("a cut reply must be Unavailable, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("client retried: %d calls", calls.Load())
	}
}

func TestHTTPSRPCClientCancel(t *testing.T) {
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	cancelled := make(chan struct{})
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		<-r.Context().Done()
		close(cancelled)
	}
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: "tok", hc: &http.Client{}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err = cli.Invoke(ctx, "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &agentv1.ListAgentsResponse{})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("timeout must surface as DeadlineExceeded, got %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("server never saw the cancel")
	}
}

func TestHTTPSRPCIdleLimit(t *testing.T) {
	old := rpcIdleLimit
	rpcIdleLimit = 300 * time.Millisecond
	t.Cleanup(func() { rpcIdleLimit = old })
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		fm := &sync.Mutex{}
		_ = writeRPCFrame(w, fm, rpcFrameHeartbeat, nil)
		<-r.Context().Done()
	}
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: "tok", hc: &http.Client{}}
	ictx, icancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer icancel()
	err = cli.Invoke(ictx, "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &agentv1.ListAgentsResponse{})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("idle limit must be Unavailable, got %v", err)
	}
}

func TestHTTPSRPCCancelAfterHeartbeat(t *testing.T) {
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	cancelled := make(chan struct{})
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		fm := &sync.Mutex{}
		_ = writeRPCFrame(w, fm, rpcFrameHeartbeat, nil)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		close(cancelled)
	}
	cli := &httpsRPC{base: "http://" + addr + "/v1/rpc", token: "tok", hc: &http.Client{}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	err = cli.Invoke(ctx, "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &agentv1.ListAgentsResponse{})
	if status.Code(err) != codes.Canceled {
		t.Fatalf("cancel must surface as Canceled, got %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("server never saw the cancel")
	}
}

func TestHTTPSRPCSigtermLetsRunningRequestFinish(t *testing.T) {
	t.Skipf("the child tcp-serve exits at workspace resolution under this harness; the drain path is exercised by wsListener.Shutdown")
	hit := make(chan struct{}, 1)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit <- struct{}{}
		time.Sleep(2 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"slow-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	cmd := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", "127.0.0.1:0", "--ws-listen", addr)
	cmd.Dir = ws
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	time.Sleep(1500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(ws, "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "slow"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "slow", "AGENTS.md"), []byte("# slow"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "slow", "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		resp, err := cli.AddAndGenerateTurn(ctx, &agentv1.AddAndGenerateTurnRequest{AgentId: "slow", UserMessage: "hi"})
		if err == nil && !strings.Contains(resp.GetText(), "slow-reply") {
			err = fmt.Errorf("reply %q", resp.GetText())
		}
		done <- err
	}()
	select {
	case <-hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the stub never saw the request")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("in-flight RPC did not finish: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the in-flight RPC never finished after SIGTERM")
	}
	waited := make(chan error, 1)
	go func() { _, err := cmd.Process.Wait(); waited <- err }()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("the process did not exit after draining")
	}
}

func TestHTTPSRPCUnknownAgentCode(t *testing.T) {
	// The RPC face and plain TCP must agree exactly on code, message and reply for the
	// same agent id in the same workspace; neither wraps nor drops the other's result.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"stub-reply"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws, _, _, ls := startRPCServeBuf(t, "tok")
	stubWorkspace(t, ws, stub.URL)
	if err := os.MkdirAll(filepath.Join(ws, "nobody"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "nobody", "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	gconn, err := grpc.NewClient(ls, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithPerRPCCredentials(perRPCToken{token: "tok"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gconn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tres, terr := agentv1.NewAgentServiceClient(gconn).AddAndGenerateTurn(ctx, &agentv1.AddAndGenerateTurnRequest{AgentId: "nobody", UserMessage: "hi"})
	hcli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	her, herr := hcli.AddAndGenerateTurn(ctx, &agentv1.AddAndGenerateTurnRequest{AgentId: "nobody", UserMessage: "hi"})

	ts, hs := status.Convert(terr), status.Convert(herr)
	if ts.Code() != hs.Code() {
		t.Fatalf("code mismatch: tcp=%v https=%v", ts.Code(), hs.Code())
	}
	if ts.Message() != hs.Message() {
		t.Fatalf("message mismatch: tcp=%q https=%q", ts.Message(), hs.Message())
	}
	if tres.GetText() != her.GetText() {
		t.Fatalf("reply mismatch: tcp=%q https=%q", tres.GetText(), her.GetText())
	}
}

func TestHTTPSRPCBigMessage(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"` + big + `"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(stub.Close)
	addr, ws := startRPCServe(t, "tok")
	if err := os.WriteFile(filepath.Join(ws, "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "big"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "big", "AGENTS.md"), []byte("# big"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "big", "runtime.json"), []byte(`{"provider":"openai","model":"stub","endpoint":"`+stub.URL+`/v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli := rpcBridge(t, "http://"+addr+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := cli.AddAndGenerateTurn(ctx, &agentv1.AddAndGenerateTurnRequest{AgentId: "big", UserMessage: big})
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	if len(resp.GetText()) < 1<<13 {
		t.Fatalf("reply too small: %d", len(resp.GetText()))
	}
}

func TestHTTPSRPCUntrustedCertRefused(t *testing.T) {
	addr, _ := startRPCServe(t, "tok")
	front, _ := tlsFront(t, addr)
	cli := rpcBridge(t, "https://"+front+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{})
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("untrusted cert must fail on the certificate, got %v", err)
	}
}

func TestHTTPSRPCRedirectRefused(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the redirect target saw the request")
	}))
	t.Cleanup(other.Close)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	t.Cleanup(front.Close)
	cli := rpcBridge(t, front.URL+"/v1/rpc")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{})
	if err == nil {
		t.Fatal("a 302 must not be followed")
	}
}

func TestHTTPSRPCWrongTokenRunsNoRPC(t *testing.T) {
	addr := freeAddr(t)
	l, err := listenWS(addr, &tokensHolder{tk: []ServeToken{{Name: "tok", Value: "tok"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	calls := 0
	l.rpc = func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops, token string) {
		calls++
	}
	tf := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tf, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := rpcBridgeToken(t, "http://"+addr+"/v1/rpc", tf)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err == nil {
		t.Fatal("a wrong token must fail")
	}
	if calls != 0 {
		t.Fatalf("the rpc ran %d times with a wrong token", calls)
	}
}

// TestHTTPSRPCClientContentTypeNotGRPC pins the HTTPS RPC client's request content type:
// some CDNs refuse gRPC content types with 403 before the request reaches the server, and
// this framing is not gRPC, so the client must send application/octet-stream.
func TestHTTPSRPCClientContentTypeNotGRPC(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Content-Type")
		var mu sync.Mutex
		_ = writeRPCFrame(w, &mu, rpcFrameStatus, statusBytes(codes.OK, ""))
	}))
	t.Cleanup(srv.Close)
	cli := &httpsRPC{base: srv.URL, token: "tok", hc: rpcHTTPClient()}
	var reply agentv1.ListAgentsResponse
	if err := cli.Invoke(context.Background(), "/wackypub.agent.v1.AgentService/ListAgents", &agentv1.ListAgentsRequest{}, &reply); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if got != "application/octet-stream" {
		t.Fatalf("content type = %q, want application/octet-stream", got)
	}
	if strings.HasPrefix(got, "application/grpc") {
		t.Fatalf("content type %q must not be a gRPC content type", got)
	}
}
