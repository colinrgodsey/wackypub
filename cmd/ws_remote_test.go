package cmd

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackypub/pkg/wsconn"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func startWSServe(t *testing.T, token string) (addr string) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "WACKYPUB_ROOT"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr = lis.Addr().String()
	_ = lis.Close()
	t.Setenv("WACKYPUB_SERVE_TOKEN", token)
	cmd := exec.Command(getWackypubBin(t), "tcp-serve", "--listen", "127.0.0.1:0", "--ws-listen", addr)
	cmd.Dir = ws
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	time.Sleep(300 * time.Millisecond)
	return addr
}

func TestWSUnaryAndStreaming(t *testing.T) {
	addr := startWSServe(t, "tok")
	conn, err := wsconn.ClientDial("ws://"+addr+"/v1/bridge", "tok")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	gconn, err := grpc.NewClient("passthrough:///ws", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return conn, nil }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gconn.Close() })
	cli := agentv1.NewAgentServiceClient(gconn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := cli.ListAgents(ctx, &agentv1.ListAgentsRequest{}); err != nil {
		t.Fatalf("ListAgents over ws: %v", err)
	}
	stream, err := cli.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{AgentId: "nobody", UserMessage: "hi"})
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}
}

func TestWSTokenRefused(t *testing.T) {
	addr := startWSServe(t, "tok")
	for _, tc := range []struct{ name, auth string }{{"missing", ""}, {"wrong", "Bearer nope"}} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			req := "GET /v1/bridge HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: abc\r\nSec-WebSocket-Version: 13\r\n"
			if tc.auth != "" {
				req += "Authorization: " + tc.auth + "\r\n"
			}
			req += "\r\n"
			if _, err := c.Write([]byte(req)); err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(c)
			status, err := br.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(status, "401") {
				t.Fatalf("expected 401, got %q", status)
			}
		})
	}
}

func TestWSViaConnectProxy(t *testing.T) {
	addr := startWSServe(t, "tok")
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := pl.Accept()
			if err != nil {
				return
			}
			go func() {
				br := bufio.NewReader(c)
				line, _ := br.ReadString('\n')
				_, host, _ := strings.Cut(line, " ")
				for {
					l, err := br.ReadString('\n')
					if err != nil || l == "\r\n" {
						break
					}
				}
				up, err := net.Dial("tcp", host)
				if err != nil {
					_ = c.Close()
					return
				}
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
				go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
			}()
		}
	}()
	t.Cleanup(func() { _ = pl.Close() })
	t.Setenv("HTTPS_PROXY", pl.Addr().String())
	conn, err := wsconn.ClientDial("ws://"+addr+"/v1/bridge", "tok")
	if err != nil {
		t.Fatalf("dial through proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write through proxy: %v", err)
	}
}

func TestWSLargeMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsconn.ServerUpgrade(w, r, "")
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 3<<20)
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		_, _ = conn.Write(buf[:n])
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := wsconn.ClientDial("ws://"+addr+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = byte(i)
	}
	if _, err := conn.Write(big); err != nil {
		t.Fatalf("write 2MB: %v", err)
	}
	back := make([]byte, 2<<20)
	if _, err := readFull(conn, back); err != nil {
		t.Fatalf("read 2MB: %v", err)
	}
	for i := range back {
		if back[i] != big[i] {
			t.Fatalf("byte %d differs", i)
		}
	}
}

func readFull(c net.Conn, b []byte) (int, error) {
	got := 0
	for got < len(b) {
		n, err := c.Read(b[got:])
		got += n
		if err != nil {
			return got, err
		}
	}
	return got, nil
}

func TestWSQuietStreamWithinDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsconn.ServerUpgrade(w, r, "")
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(2 * time.Second)
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := wsconn.ClientDial("ws://"+addr+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("quiet stream must hit the read deadline")
	}
}
