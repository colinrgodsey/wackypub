package cmd

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// The WebSocket transport carries the same gRPC byte stream as the TCP listener, for networks
// and reverse proxies that only pass HTTPS. TLS is the proxy's job on the server side and the
// system root store's job on the client side.
const (
	wsBridgePath = "/v1/bridge"

	// wsMaxFrame bounds a frame we write, wsReadLimit one we accept. gRPC does its own framing,
	// so these do not limit the size of an RPC message.
	wsMaxFrame  = 64 << 10
	wsReadLimit = 1 << 20

	// wsMaxConns bounds open WebSocket connections per server.
	wsMaxConns = 64

	wsHandshakeTimeout = 30 * time.Second
)

// wsPingInterval keeps quiet connections alive: reverse proxies commonly drop a connection that
// is idle for about 100 seconds. A peer that answers no ping for wsPongGrace intervals is gone.
var wsPingInterval = 30 * time.Second

const wsPongGrace = 3

// wsConn adapts a WebSocket to the net.Conn gRPC expects. Message boundaries carry no meaning.
type wsConn struct {
	ws      *websocket.Conn
	reader  io.Reader
	writeMu sync.Mutex

	writeDeadline atomic.Pointer[time.Time] // gorilla's own setter must not run beside a write

	opened    time.Time
	lastPong  atomic.Int64 // nanoseconds after opened
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
	onClose   func()
}

func newWSConn(ws *websocket.Conn, onClose func()) *wsConn {
	c := &wsConn{ws: ws, opened: time.Now(), done: make(chan struct{}), onClose: onClose}
	ws.SetReadLimit(wsReadLimit)
	ws.SetPongHandler(func(string) error {
		c.lastPong.Store(int64(time.Since(c.opened)))
		return nil
	})
	go c.keepAlive(wsPingInterval)
	return c
}

// keepAlive pings until the connection closes, and closes it when the peer stops answering.
// Pongs are seen by Read, which gRPC always has pending.
func (c *wsConn) keepAlive(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			if time.Since(c.opened)-time.Duration(c.lastPong.Load()) > wsPongGrace*every ||
				c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(every)) != nil {
				_ = c.Close()
				return
			}
		}
	}
}

func (c *wsConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if c.reader == nil {
			kind, r, err := c.ws.NextReader()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					return 0, io.EOF
				}
				return 0, err
			}
			if kind != websocket.BinaryMessage {
				_ = c.Close()
				return 0, errors.New("websocket: unexpected text message")
			}
			c.reader = r
		}
		n, err := c.reader.Read(p)
		if err == io.EOF {
			c.reader, err = nil, nil
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	sent := 0
	for sent < len(p) {
		end := min(sent+wsMaxFrame, len(p))
		if t := c.writeDeadline.Load(); t != nil {
			_ = c.ws.SetWriteDeadline(*t)
		}
		if err := c.ws.WriteMessage(websocket.BinaryMessage, p[sent:end]); err != nil {
			return sent, err
		}
		sent = end
	}
	return sent, nil
}

func (c *wsConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.ws.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		c.closeErr = c.ws.Close()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.closeErr
}

func (c *wsConn) LocalAddr() net.Addr               { return c.ws.LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr              { return c.ws.RemoteAddr() }
func (c *wsConn) SetReadDeadline(t time.Time) error { return c.ws.SetReadDeadline(t) }

// SetWriteDeadline may run beside a blocked Write: the stored value covers later frames, the
// network connection's own deadline ends the one in progress.
func (c *wsConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadline.Store(&t)
	return c.ws.NetConn().SetWriteDeadline(t)
}

func (c *wsConn) SetDeadline(t time.Time) error {
	return errors.Join(c.SetReadDeadline(t), c.SetWriteDeadline(t))
}

// wsListener is a net.Listener whose connections arrive as authenticated WebSocket upgrades.
type wsListener struct {
	// rpc serves one RPC per HTTPS request; set once the gRPC server exists.
	rpc   func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops string, token string)
	tcp   net.Listener
	http  *http.Server
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
	slots chan struct{}
}

// listenWS starts the HTTP side of the WebSocket listener. token must not be empty.
func listenWS(addr string, holder *tokensHolder, rpc func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops string, token string)) (*wsListener, error) {
	if len(holder.tokens()) == 0 {
		return nil, fmt.Errorf("--ws-listen requires a bearer token (--token-file or %s), even on loopback: it is meant to be published by a reverse proxy", serveTokenEnv)
	}
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ws-listen %s: %w", addr, err)
	}
	l := &wsListener{
		tcp:   tcp,
		conns: make(chan net.Conn),
		done:  make(chan struct{}),
		slots: make(chan struct{}, wsMaxConns),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(wsBridgePath, func(w http.ResponseWriter, r *http.Request) { l.upgrade(w, r, holder) })
	mux.HandleFunc(wsRPCPath, func(w http.ResponseWriter, r *http.Request) { l.rpcHandler(w, r, holder) })
	l.rpc = rpc
	l.http = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		if err := l.http.Serve(tcp); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "wackypub tcp-serve: ws-listen stopped: %v\n", err)
		}
		_ = l.Close()
	}()
	return l, nil
}

func (l *wsListener) upgrade(w http.ResponseWriter, r *http.Request, holder *tokensHolder) {
	switch {
	case func() bool { _, ok := bearerMatchesAny(r.Header.Get("Authorization"), holder.tokens()); return !ok }():
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	case r.Method != http.MethodGet:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	case len(r.Header.Values("Origin")) > 0:
		http.Error(w, "browsers are not supported", http.StatusForbidden)
		return
	}
	select {
	case l.slots <- struct{}{}:
	default:
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	release := func() { <-l.slots }
	up := websocket.Upgrader{
		HandshakeTimeout: wsHandshakeTimeout,
		CheckOrigin:      func(*http.Request) bool { return true }, // refused above
	}
	ws, err := up.Upgrade(w, r, nil) // answers the request itself on failure
	if err != nil {
		release()
		return
	}
	conn := newWSConn(ws, release)
	select {
	case l.conns <- conn:
	case <-l.done:
		_ = conn.Close()
	}
}

func (l *wsListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Shutdown stops accepting and lets in-flight HTTP handlers finish.
func (l *wsListener) Shutdown(ctx context.Context) error {
	l.once.Do(func() { close(l.done) })
	return l.http.Shutdown(ctx)
}

// Close stops accepting. Connections already handed to gRPC are gRPC's to finish.
// After Shutdown it leaves the HTTP server to Shutdown, which waits for running requests:
// grpc.Server.Serve closes this listener when Accept fails, mid-drain.
func (l *wsListener) Close() error {
	l.once.Do(func() {
		close(l.done)
		_ = l.http.Close()
	})
	return nil
}

func (l *wsListener) Addr() net.Addr { return l.tcp.Addr() }

// mount registers an additional route on the listener's HTTP mux. It is safe to
// call while the server is serving.
func (l *wsListener) mount(prefix string, h http.Handler) {
	l.http.Handler.(*http.ServeMux).Handle(prefix, h)
}

// bearerMatches compares an Authorization value with the expected token in constant time.
func bearerMatches(header, token string) bool {
	return subtle.ConstantTimeCompare([]byte(header), []byte("Bearer "+token)) == 1
}

// bearerMatchesAny reports whether the header matches any of the tokens, comparing each
// in constant time.
func bearerMatchesAny(header string, tokens []ServeToken) (ServeToken, bool) {
	for _, t := range tokens {
		if bearerMatches(header, t.Value) {
			return t, true
		}
	}
	return ServeToken{}, false
}

// parseWSRemote reports whether remote is a WebSocket URL, and validates it if so.
func parseWSRemote(remote string) (*url.URL, bool, error) {
	if !strings.HasPrefix(remote, "ws://") && !strings.HasPrefix(remote, "wss://") {
		return nil, false, nil // host:port, also for a host named ws
	}
	u, err := url.Parse(remote)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, true, errors.New("--remote must look like wss://host" + wsBridgePath + ", without credentials or a query")
	}
	return u, true, nil
}

// dialWS opens the WebSocket. It honours HTTPS_PROXY and always verifies a wss:// server
// against the system root store.
func dialWS(ctx context.Context, u *url.URL, token string) (net.Conn, error) {
	d := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: wsHandshakeTimeout}
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	ws, resp, err := d.DialContext(ctx, u.String(), h)
	if err != nil {
		if resp != nil {
			if resp.StatusCode == http.StatusUnauthorized {
				return nil, fmt.Errorf("%s refused the token (HTTP 401)", u.Host)
			}
			return nil, fmt.Errorf("%s did not accept the WebSocket (HTTP %d)", u.Host, resp.StatusCode)
		}
		return nil, fmt.Errorf("connecting to %s: %w", u.Host, err)
	}
	return newWSConn(ws, nil), nil
}

// wsRPCPath is the plain-HTTPS RPC face: one request per RPC, streamed reply.
const wsRPCPath = "/v1/rpc/"

// wsRPCService is the only service the RPC face exposes.
const wsRPCService = "wackypub.agent.v1.AgentService"

// maxRPCBody bounds a request message, matching the gRPC limit.
const maxRPCBody = 50 << 20

// rpcFrameType values on the wire: message, heartbeat, final status.
const (
	rpcFrameMessage   = 1
	rpcFrameHeartbeat = 2
	rpcFrameStatus    = 3
)

// rpcHandler serves POST /v1/rpc/<service>/<method> with the raw request body and
// a streamed reply. token is checked before anything else runs.
func (l *wsListener) rpcHandler(w http.ResponseWriter, r *http.Request, holder *tokensHolder) {
	if _, ok := bearerMatchesAny(r.Header.Get("Authorization"), holder.tokens()); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(r.Header.Values("Origin")) > 0 {
		http.Error(w, "browsers are not supported", http.StatusForbidden)
		return
	}
	select {
	case l.slots <- struct{}{}:
	default:
		http.Error(w, "too many requests", http.StatusServiceUnavailable)
		return
	}
	defer func() { <-l.slots }()
	rest := strings.TrimPrefix(r.URL.Path, wsRPCPath)
	svc, meth, ok := strings.Cut(rest, "/")
	if !ok || svc != wsRPCService || !wsRPCMethodKnown(meth) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRPCBody+1))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if len(body) > maxRPCBody {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	if l.rpc == nil {
		http.Error(w, "no rpc server", http.StatusServiceUnavailable)
		return
	}
	t, ok := bearerMatchesAny(r.Header.Get("Authorization"), holder.tokens())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	fmt.Fprintf(os.Stderr, "tcp-serve: bearer accepted name=%s\n", t.Name)
	l.rpc(w, r, meth, body, r.Header.Get("wackypub-bridge-hops"), t.Value)
}

// wsRPCMethodKnown reports whether meth is a method of the registered service.
func wsRPCMethodKnown(meth string) bool {
	var found bool
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for i := 0; i < fd.Services().Len(); i++ {
			sd := fd.Services().Get(i)
			if string(sd.FullName()) != wsRPCService {
				continue
			}
			for j := 0; j < sd.Methods().Len(); j++ {
				if string(sd.Methods().Get(j).Name()) == meth {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}
