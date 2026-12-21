package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/pem"
	"errors"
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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

const wsTestToken = "ws-test-token"

func freeAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	return lis.Addr().String()
}

// startWSServe runs tcp-serve with both listeners and returns the WebSocket address.
func startWSServe(t *testing.T, ws string, extra ...string) string {
	t.Helper()
	addr := freeAddr(t)
	t.Setenv(serveTokenEnv, wsTestToken)
	startTCPServe(t, ws, append([]string{"--ws-listen", addr}, extra...)...)
	t.Setenv(serveTokenEnv, "") // clients must bring their own
	return addr
}

func wsTokenFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// tlsFront is an HTTPS reverse proxy in front of addr. It returns its address and a PEM file
// with its certificate, which is valid for example.com.
func tlsFront(t *testing.T, addr string) (string, string) {
	t.Helper()
	front := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr}))
	t.Cleanup(front.Close)
	ca := filepath.Join(t.TempDir(), "front.pem")
	raw := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})
	if err := os.WriteFile(ca, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return front.Listener.Addr().String(), ca
}

// connectProxy is an HTTP CONNECT proxy that sends every tunnel to target and keeps a copy of
// what the client sent through it.
func connectProxy(t *testing.T, target string) (proxyURL string, tunnels *atomic.Int32, sent *safeBuffer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	tunnels, sent = new(atomic.Int32), &safeBuffer{}
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
					return
				}
				tunnels.Add(1)
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { _, _ = io.Copy(io.MultiWriter(up, sent), br); _ = up.Close() }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return "http://" + lis.Addr().String(), tunnels, sent
}

func streamReply(t *testing.T, cli agentv1.AgentServiceClient, agentID, msg string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := cli.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: agentID, UserMessage: msg, WorkspaceDir: "/client/path"})
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			return text.String(), nil
		}
		if err != nil {
			return text.String(), err
		}
		text.WriteString(ev.GetText())
	}
}

// The path a sandboxed client takes: CONNECT proxy, TLS reverse proxy, WebSocket listener.
func TestWSBridgeThroughProxies(t *testing.T) {
	served, agentID := stdioWorkspace(t, "ws-answer")
	front, ca := tlsFront(t, startWSServe(t, served))
	proxy, tunnels, sent := connectProxy(t, front)
	t.Setenv("HTTPS_PROXY", proxy)
	t.Setenv("SSL_CERT_FILE", ca)

	cli := bridgeClient(t, t.TempDir(), "--remote", "wss://example.com/v1/bridge", "--token-file", wsTokenFile(t, wsTestToken))
	got, err := streamReply(t, cli, agentID, "hi")
	if err != nil || !strings.Contains(got, "ws-answer") {
		t.Fatalf("reply %q, error %v", got, err)
	}

	// Larger than one WebSocket message may be, in both directions.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := cli.AddUserTurn(ctx, &agentv1.AddUserTurnRequest{AgentId: agentID, Message: strings.Repeat("x", wsReadLimit+1)})
	if err != nil {
		t.Fatalf("large message: %v", err)
	}
	if n := proto.Size(resp); n <= wsReadLimit {
		t.Fatalf("the reply has %d bytes, too small to test a large one", n)
	}

	if tunnels.Load() == 0 {
		t.Fatal("the bridge did not use HTTPS_PROXY")
	}
	if s := sent.String(); strings.Contains(s, wsTestToken) || strings.Contains(s, "/v1/bridge") {
		t.Fatal("the proxy could read the token or the request")
	}
}

func TestWSBridgeRefusals(t *testing.T) {
	served, agentID := stdioWorkspace(t, "unused")
	addr := startWSServe(t, served)
	front, ca := tlsFront(t, addr)
	proxy, _, sent := connectProxy(t, front)
	good, bad := wsTokenFile(t, wsTestToken), wsTokenFile(t, "wrong")
	for _, tc := range []struct {
		name, remote, token, ca, want string
	}{
		{"wrong token", "wss://example.com/v1/bridge", bad, ca, "HTTP 401"},
		{"no token", "wss://example.com/v1/bridge", "", ca, "HTTP 401"},
		{"untrusted certificate", "wss://example.com/v1/bridge", good, "", "certificate"},
		{"certificate for another name", "wss://other.invalid/v1/bridge", good, ca, "certificate"},
		{"wrong path", "wss://example.com/other", good, ca, "HTTP 404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTPS_PROXY", proxy)
			if tc.ca != "" {
				t.Setenv("SSL_CERT_FILE", tc.ca)
			}
			args := []string{"--remote", tc.remote}
			if tc.token != "" {
				args = append(args, "--token-file", tc.token)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := bridgeClient(t, t.TempDir(), args...).InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: agentID})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
			if strings.Contains(err.Error(), wsTestToken) {
				t.Fatal("the error shows the token")
			}
		})
	}
	if strings.Contains(sent.String(), wsTestToken) {
		t.Fatal("the proxy could read the token")
	}
}

func TestWSBridgeFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"plaintext to another host", []string{"--remote", "ws://example.com/v1/bridge"}, "plaintext"},
		{"TLS flags with wss", []string{"--remote", "wss://example.com/v1/bridge", "--tls-fingerprint", "00"}, "--tls flags"},
		{"credentials in the URL", []string{"--remote", "wss://user:hunter2@example.com/v1/bridge"}, "without credentials"},
		{"query in the URL", []string{"--remote", "wss://example.com/v1/bridge?token=hunter2"}, "without credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(getWackypubBin(t), append([]string{"tcp-bridge"}, tc.args...)...).CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte(tc.want)) {
				t.Fatalf("want failure with %q, got %v: %s", tc.want, err, out)
			}
			if bytes.Contains(out, []byte("hunter2")) {
				t.Fatalf("the error shows the secret: %s", out)
			}
		})
	}
}

func TestParseWSRemote(t *testing.T) {
	for remote, want := range map[string]bool{
		"ws:8423": false, "wss:8423": false, "host:8423": false, "[::1]:8423": false,
		"ws://host/v1/bridge": true, "wss://host:444/v1/bridge": true,
	} {
		if _, isWS, err := parseWSRemote(remote); isWS != want || err != nil {
			t.Errorf("%s: WebSocket=%v, error %v", remote, isWS, err)
		}
	}
	for _, remote := range []string{"wss://", "wss:///v1/bridge", "ws://host/%zz"} {
		if _, isWS, err := parseWSRemote(remote); !isWS || err == nil {
			t.Errorf("%s was accepted", remote)
		}
	}
}

// gRPC sets deadlines while another goroutine writes, and needs them to end a stuck write.
func TestWSWriteDeadlineDuringWrite(t *testing.T) {
	client, _ := wsPair(t, nil) // the server end never reads, so the write gets stuck
	done := make(chan error, 1)
	go func() {
		_, err := client.Write(make([]byte, 64<<20))
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	_ = client.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want a timeout")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the deadline did not end the write")
	}
}

// SIGTERM lets a turn on the WebSocket finish, and says goodbye to TCP clients meanwhile.
func TestWSShutdownDrainsTurn(t *testing.T) {
	served, agentID := stdioWorkspaceSlow(t, "drained-answer", 3*time.Second)
	tcpAddr, wsAddr := freeAddr(t), freeAddr(t)
	srv := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", tcpAddr, "--ws-listen", wsAddr)
	srv.Dir = served
	srv.Env = append(os.Environ(), serveTokenEnv+"="+wsTestToken)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Process.Kill() })
	exited := make(chan error, 1)
	go func() { exited <- srv.Wait() }()

	t.Setenv(serveTokenEnv, "")
	token := wsTokenFile(t, wsTestToken)
	cli := bridgeClient(t, t.TempDir(), "--remote", "ws://"+wsAddr+"/v1/bridge", "--token-file", token)
	ready := false
	for i := 0; i < 100 && !ready; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := cli.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: agentID})
		cancel()
		if ready = err == nil; !ready {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !ready {
		t.Fatal("tcp-serve did not start")
	}
	// An idle HTTP/2 client on the TCP listener.
	idle, err := net.Dial("tcp", tcpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	_, _ = io.WriteString(idle, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00")
	goneAt := make(chan time.Time, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := idle.Read(buf)
			for b := buf[:n]; len(b) >= 9; { // frame header: length, type, flags, stream
				size := int(b[0])<<16 | int(b[1])<<8 | int(b[2])
				if b[3] == 7 { // GOAWAY
					goneAt <- time.Now()
					return
				}
				if len(b) < 9+size {
					break
				}
				b = b[9+size:]
			}
			if err != nil {
				goneAt <- time.Now()
				return
			}
		}
	}()

	type reply struct {
		text string
		err  error
		at   time.Time
	}
	got := make(chan reply, 1)
	go func() {
		text, err := streamReply(t, cli, agentID, "hi")
		got <- reply{text, err, time.Now()}
	}()
	time.Sleep(time.Second) // the model answers after three
	if err := srv.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.err != nil || !strings.Contains(r.text, "drained-answer") {
		t.Fatalf("the turn was cut off: %q, %v", r.text, r.err)
	}
	select {
	case at := <-goneAt:
		if r.at.Sub(at) < time.Second { // SIGTERM came two seconds before the answer
			t.Fatal("the TCP client had to wait for the WebSocket turn")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the TCP client was never told")
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("tcp-serve did not exit")
	}
}

func TestWSListenRequiresToken(t *testing.T) {
	served, _ := stdioWorkspace(t, "unused")
	t.Setenv(serveTokenEnv, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv := exec.CommandContext(ctx, getWackypubBin(t), "tcp-serve", "--listen", "127.0.0.1:0", "--ws-listen", "127.0.0.1:0")
	srv.Dir = served
	out, err := srv.CombinedOutput()
	if err == nil || ctx.Err() != nil || !bytes.Contains(out, []byte(serveTokenEnv)) {
		t.Fatalf("want a startup error naming %s, got %v: %s", serveTokenEnv, err, out)
	}
}

// With TLS on the TCP listener the WebSocket listener still works, and the TCP one stays TLS.
func TestWSListenNextToTLS(t *testing.T) {
	served, agentID := stdioWorkspace(t, "side-by-side")
	cert := filepath.Join(t.TempDir(), "cert.pem")
	t.Setenv(serveTokenEnv, wsTestToken)
	addr := freeAddr(t)
	tcpAddr := startTCPServe(t, served, "--ws-listen", addr, "--tls-self-signed", "--tls-cert-out", cert)
	t.Setenv(serveTokenEnv, "")
	token := wsTokenFile(t, wsTestToken)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name string
		args []string
		ok   bool
	}{
		{"TCP with TLS", []string{"--tls-ca", cert}, true},
		{"TCP without TLS", nil, false},
	} {
		c := bridgeClient(t, t.TempDir(), append([]string{"--remote", tcpAddr, "--token-file", token}, tc.args...)...)
		if _, err := c.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: agentID}); (err == nil) != tc.ok {
			t.Fatalf("%s: want success=%v, got %v", tc.name, tc.ok, err)
		}
	}
	cli := bridgeClient(t, t.TempDir(), "--remote", "ws://"+addr+"/v1/bridge", "--token-file", token)
	if got, err := streamReply(t, cli, agentID, "hi"); err != nil || !strings.Contains(got, "side-by-side") {
		t.Fatalf("reply %q, error %v", got, err)
	}
}

func TestWSUpgradeStatus(t *testing.T) {
	served, _ := stdioWorkspace(t, "unused")
	base := "http://" + startWSServe(t, served)
	for _, tc := range []struct {
		name, method, path, auth, origin string
		upgrade                          bool
		want                             int
	}{
		{"no token", "GET", "/v1/bridge", "", "", true, 401},
		{"wrong token", "GET", "/v1/bridge", "Bearer nope", "", true, 401},
		{"token without Bearer", "GET", "/v1/bridge", wsTestToken, "", true, 401},
		{"browser", "GET", "/v1/bridge", "Bearer " + wsTestToken, "https://example.com", true, 403},
		{"not an upgrade", "GET", "/v1/bridge", "Bearer " + wsTestToken, "", false, 400},
		{"POST", "POST", "/v1/bridge", "Bearer " + wsTestToken, "", true, 405},
		{"other path", "GET", "/", "Bearer " + wsTestToken, "", true, 404},
		{"below the path", "GET", "/v1/bridge/x", "Bearer " + wsTestToken, "", true, 404},
		{"good", "GET", "/v1/bridge", "Bearer " + wsTestToken, "", true, 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, base+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.upgrade {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				req.Header.Set("Sec-WebSocket-Key", "AAAAAAAAAAAAAAAAAAAAAA==")
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("got %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

// wsPair returns both ends of one WebSocket connection, reached through via if it is set.
func wsPair(t *testing.T, via func(addr string) string) (client, server net.Conn) {
	t.Helper()
	l, err := listenWS("127.0.0.1:0", &tokensHolder{tk: []ServeToken{{Name: "ws-test-token", Value: wsTestToken}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	addr := l.Addr().String()
	if via != nil {
		addr = via(addr)
	}
	client, err = dialWS(context.Background(), &url.URL{Scheme: "ws", Host: addr, Path: wsBridgePath}, wsTestToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server, err = l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return client, server
}

func TestWSConnSmallReadsAndLargeWrites(t *testing.T) {
	client, server := wsPair(t, nil)
	want := make([]byte, 5*wsMaxFrame+17)
	for i := range want {
		want[i] = byte(i * 7)
	}
	for _, dir := range []struct{ from, to net.Conn }{{client, server}, {server, client}} {
		go func() { _, _ = dir.from.Write(want) }()
		var got []byte
		buf := make([]byte, 1000) // never lines up with a frame
		for len(got) < len(want) {
			n, err := dir.to.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, buf[:n]...)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("bytes were lost or reordered")
		}
	}
	_ = client.Close()
	if _, err := server.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("want EOF after the peer closed, got %v", err)
	}
}

func setPingInterval(t *testing.T, d time.Duration) {
	t.Helper()
	old := wsPingInterval
	wsPingInterval = d
	t.Cleanup(func() { wsPingInterval = old })
}

// idleCutter relays to addr and drops a connection on which the client is silent for idle.
func idleCutter(t *testing.T, addr string, idle time.Duration) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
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
				go func() { _, _ = io.Copy(c, up) }()
				buf := make([]byte, 4096)
				for {
					_ = c.SetReadDeadline(time.Now().Add(idle))
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					if _, err := up.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return lis.Addr().String()
}

func TestWSKeepAliveSurvivesIdleProxy(t *testing.T) {
	setPingInterval(t, 100*time.Millisecond)
	client, server := wsPair(t, func(addr string) string { return idleCutter(t, addr, 500*time.Millisecond) })
	got := make(chan error, 1)
	go func() {
		_, err := client.Read(make([]byte, 1))
		got <- err
	}()
	go func() { _, _ = server.Read(make([]byte, 1)) }()
	time.Sleep(1500 * time.Millisecond) // three times the proxy's limit
	if _, err := server.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("the quiet connection was lost: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived")
	}
}

func TestWSDeadPeerIsDropped(t *testing.T) {
	setPingInterval(t, 50*time.Millisecond)
	client, _ := wsPair(t, nil) // the server end never reads, so it never answers a ping
	done := make(chan struct{})
	go func() { _, _ = client.Read(make([]byte, 1)); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a peer that answers no ping was kept")
	}
}

func TestWSConnectionLimit(t *testing.T) {
	l, err := listenWS("127.0.0.1:0", &tokensHolder{tk: []ServeToken{{Name: "ws-test-token", Value: wsTestToken}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, wsMaxConns+1)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	u := &url.URL{Scheme: "ws", Host: l.Addr().String(), Path: wsBridgePath}
	for range wsMaxConns {
		c, err := dialWS(context.Background(), u, wsTestToken)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	if _, err := dialWS(context.Background(), u, wsTestToken); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("want HTTP 503 above the limit, got %v", err)
	}
	_ = (<-accepted).Close() // frees one slot, once
	c, err := dialWS(context.Background(), u, wsTestToken)
	if err != nil {
		t.Fatalf("a closed connection did not free its slot: %v", err)
	}
	defer c.Close()
	if _, err := dialWS(context.Background(), u, wsTestToken); err == nil {
		t.Fatal("one closed connection freed more than one slot")
	}
	for range wsMaxConns {
		defer (<-accepted).Close()
	}
}

func TestWSOversizedAndTextMessagesEndTheConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind int
		size int
	}{{"too large", websocket.BinaryMessage, wsReadLimit + 1}, {"text", websocket.TextMessage, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := wsPair(t, nil)
			go func() { _ = client.(*wsConn).ws.WriteMessage(tc.kind, make([]byte, tc.size)) }()
			if _, err := io.Copy(io.Discard, server); err == nil {
				t.Fatal("want an error")
			}
			_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, err := client.Read(make([]byte, 1))
			var timeout net.Error
			if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
				t.Fatalf("the connection was left open: %v", err)
			}
		})
	}
}
