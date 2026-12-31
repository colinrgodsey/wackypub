package cmd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	"github.com/spf13/cobra"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// serveTokenEnv is the shared bearer secret for TCP serving. The protocol is
// unauthenticated at the gRPC layer (stdio never needed auth - the pipe is the
// boundary), so a TCP listener that is reachable by anything other than
// loopback REQUIRES this token. Loopback bindings may leave it unset and stay
// open to local processes - state the policy, don't surprise.
const serveTokenEnv = "WACKYPUB_SERVE_TOKEN"

// ServeToken is one accepted bearer token with the name it is logged under.
type ServeToken struct {
	Name  string
	Value string
}

// resolveServeToken resolves the bearer token for tcp-serve and removes it
// from the process environment. --token-file wins over the environment,
// exactly like tcp-bridge's tokenFor; a token file that other users can read
// is refused outright (the secret outlives the process, 0600 is the only
// acceptable mode). Whichever source supplied the token, it is unset right
// after reading so agent tool children and bridge processes (built from
// os.Environ in childEnv/bridgeEnv) never inherit it.
// resolveServeTokens resolves the bearer tokens for tcp-serve. A token file or the
// environment may carry several tokens, one per line; each is authorised independently.
// A single token behaves exactly as before.
func resolveServeTokens(tokenFile string) ([]ServeToken, error) {
	tokens, err := resolveServeToken(tokenFile)
	if err != nil {
		return nil, err
	}
	var out []ServeToken
	for i, line := range strings.Split(tokens, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, value := fmt.Sprintf("t%d", i+1), line
		if j := strings.Index(line, ":"); j > 0 {
			name, value = line[:j], line[j+1:]
		}
		if value == "" {
			return nil, fmt.Errorf("token line %d has an empty value", i+1)
		}
		for _, e := range out {
			if e.Value == value || e.Name == name {
				return nil, fmt.Errorf("duplicate token name or value at line %d", i+1)
			}
		}
		out = append(out, ServeToken{Name: name, Value: value})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func resolveServeToken(tokenFile string) (string, error) {
	var token string
	if tokenFile != "" {
		info, err := os.Stat(tokenFile)
		if err != nil {
			return "", fmt.Errorf("token file: %w", err)
		}
		if m := info.Mode() & 0o077; m != 0 {
			return "", fmt.Errorf("token file %s is readable or writable by group/other users (mode 0%o); chmod it to 0600 before use", tokenFile, info.Mode())
		}
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("reading token file: %w", err)
		}
		token = strings.TrimSpace(string(b))
	} else {
		token = os.Getenv(serveTokenEnv)
	}
	_ = os.Unsetenv(serveTokenEnv)
	return token, nil
}

// isLoopback reports whether addr binds a loopback interface (127.0.0.0/8 or ::1).
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if ip != nil {
		return ip.IsLoopback()
	}
	// Empty host (":8423") binds all interfaces - not loopback.
	return false
}

// tokenInterceptor enforces the bearer token for every RPC when one is set.
// When no token is configured (loopback default), no check is applied.
func tokenInterceptor(h *tokensHolder) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := checkToken(ctx, h.tokens()); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// tokenStreamInterceptor enforces the bearer token for streaming RPCs.
func tokenStreamInterceptor(h *tokensHolder) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := checkToken(ss.Context(), h.tokens()); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

func checkToken(ctx context.Context, tokens []ServeToken) error {
	if len(tokens) == 0 {
		return nil
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing bearer token")
	}
	vals := md.Get("authorization")
	for _, v := range vals {
		if t, ok := bearerMatchesAny(v, tokens); ok {
			fmt.Fprintf(os.Stderr, "tcp-serve: bearer accepted name=%s\n", t.Name)
			return nil
		}
	}
	fmt.Fprintf(os.Stderr, "tcp-serve: bearer rejected\n")
	return status.Error(codes.Unauthenticated, "invalid bearer token")
}

// tcpServeCmd serves the AgentService protocol over a TCP listener (the
// network face of stdio-serve). The same RoutingServer registration carries
// over unchanged: multi-agent resolution (native vs bridged per agent) is the
// serve-side shape, identical to stdio-serve.
//
// This is the daemon deployment shape: systemd user unit, scripts, or remote
// clients sharing one runtime process. Session/lock semantics carry over from
// the per-process model: each agent turn takes the cross-process session flock
// (D117) under the SDK, so concurrent clients serialize per agent exactly as
// concurrent local processes do. Multiple clients sharing one server get the
// same guarantees as multiple processes sharing one workspace - documented,
// not invented here.
var tcpServeCmd = &cobra.Command{
	Use:   "tcp-serve [--listen :8423]",
	Short: "Serve the AgentService protocol over TCP (daemon lifecycle, network clients)",
	Long: `Serves the AgentService protocol over a TCP listener with the daemon lifecycle.

Start -\u003e serve -\u003e SIGTERM drains in-flight turns -\u003e exit. The workspace is
resolved from the current directory the same way every other wackypub command
resolves it (walk up for WACKYPUB_ROOT), so run this from the workspace root.

Auth: bind loopback by default and remain open to local processes. Binding a
non-loopback address REQUIRES a bearer token; every RPC then carries it. The
token comes from --token-file (a 0600 file, the file wins) or
WACKYPUB_SERVE_TOKEN, never from an argument, and is removed from the
environment right after it is read so agent tool children and bridge
processes never inherit it. For remote access prefer an SSH tunnel (ssh -L)
so the bearer token stays a fallback, not the perimeter.

MCP: --mcp mounts an MCP streamable-HTTP endpoint at /mcp/<scope> on the
--ws-listen listener (requires --ws-listen; off by default). /mcp and /mcp/_all_
run the whole CLI. /mcp/<id> and /mcp/<a>,<b> limit the single wackypub tool to
everyday commands for the named agents. This is a mistake guard, not a security
boundary: the same token opens /mcp/_all_, and a scoped agent can still message
others. Auth uses only the 'mcp' line of the token file; without it every /mcp
request is refused while the other faces keep serving. No protocol methods are
added - MCP is another way to serve the same AgentService.\n
TLS: provide --tls-cert and --tls-key (a real cert pair) for an encrypted
listener, or --tls-self-signed to generate an ECDSA P-256 certificate at
startup (SANs bound to the listen address; the sha256 fingerprint is logged
for client pinning, and --tls-cert-out writes the PEM to a file). TLS and the
bearer token are ORTHOGONAL: TLS encrypts the transport, the token authorizes
the caller - a TLS listener still requires the token exactly like a plaintext
one. A gRPC client dialing a self-signed endpoint must present the generated
cert (or InsecureSkipVerify, not recommended); the ssh-tunnel pattern keeps
the transport local and can stay plaintext. Default is plaintext with no TLS
flags.

WebSocket: --ws-listen adds a second listener that carries the same protocol in
a WebSocket at /v1/bridge, and one RPC per HTTPS request at /v1/rpc/, for clients
and reverse proxies that only pass HTTPS. A proxy that decrypts TLS can read the token.
It does no TLS itself: put a reverse proxy with TLS in front, and keep the port
off the internet. It always requires WACKYPUB_SERVE_TOKEN, checked before the
upgrade and again on every RPC. The TLS flags, --tls-client-ca included,
apply to --listen only.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		wsDir, err := GetWorkspaceDir()
		if err != nil {
			return fmt.Errorf("resolve workspace: %w", err)
		}

		tokens, err := resolveServeTokens(serveTokenFile)
		holder := &tokensHolder{tk: tokens}
		if err != nil {
			return err
		}
		if !isLoopback(listenAddr) && len(tokens) == 0 {
			return fmt.Errorf("refusing to bind non-loopback %s without %s or --token-file: remote serving requires a bearer token", listenAddr, serveTokenEnv)
		}
		if mcpServe && wsListenAddr == "" {
			return fmt.Errorf("--mcp requires --ws-listen: the MCP mount lives on the web listener")
		}

		sdk := adkAgent.NewSDK(wsDir)
		sdk.MaxToolTurns = GetMaxToolTurns()
		sdk.CommandTimeoutSeconds = GetCommandTimeoutSeconds()

		// Local control socket for same-machine turn cancels. Best-effort:
		// without it, cancel refuses to signal the server instead of failing
		// the whole serve.
		if cleanupControl, err := adkAgent.ServeControlSocket(sdk); err != nil {
			fmt.Fprintf(os.Stderr, "wackypub tcp-serve: control socket unavailable (%v); local cancels will refuse rather than signal the server\n", err)
		} else {
			defer cleanupControl()
		}

		tlsConf, err := tlsConfigForFlags()
		if err != nil {
			return err
		}
		var serverOpts []grpc.ServerOption
		// Session turns can carry embedded image parts, so a single read can exceed the
		// 4MB gRPC default; raise both directions to the shared limit (D125).
		serverOpts = append(serverOpts,
			grpc.MaxRecvMsgSize(adkAgent.MaxGrpcMessageBytes),
			grpc.MaxSendMsgSize(adkAgent.MaxGrpcMessageBytes),
		)
		router := adkAgent.NewRoutingServer(sdk)
		router.Boundary = true
		serverOpts = append(serverOpts,
			router.UnknownServiceHandler(),
			grpc.ChainUnaryInterceptor(tokenInterceptor(holder)),
			grpc.ChainStreamInterceptor(tokenStreamInterceptor(holder)),
		)
		// Same service and checks on both listeners; only the TCP one does TLS itself.
		var wsServer *grpc.Server
		var wsLis *wsListener
		var mcpH *mcpMount
		if wsListenAddr != "" {
			rpcFn := func(w http.ResponseWriter, r *http.Request, meth string, body []byte, hops string, token string) {
				mu := &sync.Mutex{}
				defer func() {
					if rec := recover(); rec != nil {
						fmt.Fprintln(os.Stderr, "rpc panic: "+fmt.Sprint(rec))
						_ = writeRPCFrame(w, mu, rpcFrameStatus, statusBytes(codes.Internal, "internal error"))
					}
				}()
				if _, dok := wsRPCMethodDesc(meth); !dok {
					writeRPCFrame(w, mu, rpcFrameStatus, statusBytes(codes.NotFound, "no such method"))
					return
				}
				md := metadata.MD{}
				if hops != "" {
					md.Set("wackypub-bridge-hops", hops)
				}
				ctx := metadata.NewIncomingContext(r.Context(), md)
				st := &rpcStream{ctx: ctx, w: w, mu: mu, body: body}
				if _, ok := bearerMatchesAny(r.Header.Get("Authorization"), holder.tokens()); !ok {
					writeRPCFrame(w, st.mu, rpcFrameStatus, statusBytes(codes.Unauthenticated, "unauthorized"))
					return
				}
				stop := startRPCHeartbeat(w, mu)
				defer stop()
				err := router.Dispatch(ctx, "/"+wsRPCService+"/"+meth, st)
				stop()
				st.finish(err)
			}
			if wsLis, err = listenWS(wsListenAddr, holder, rpcFn); err != nil {
				return err
			}
			defer wsLis.Close()
			if mcpServe {
				mcpH = newMCPMount(holder, wsDir)
				wsLis.mount(mcpPathPrefix, mcpH)
				wsLis.mount(mcpExactPath, mcpH)
			}
			wsServer = grpc.NewServer(serverOpts...)
		}
		if tlsConf != nil {
			serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(tlsConf)))
		}
		grpcServer := grpc.NewServer(serverOpts...)

		lis, err := net.Listen("tcp", listenAddr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", listenAddr, err)
		}

		// SIGHUP re-reads the token source and swaps the set under every face; a reload error
		// is reported, not swallowed.
		sighup := make(chan os.Signal, 1)
		signal.Notify(sighup, syscall.SIGHUP)
		go func() {
			for range sighup {
				if err := reloadTokens(holder, serveTokenFile); err != nil {
					fmt.Fprintf(os.Stderr, "tcp-serve: token reload failed: %v\n", err)
				} else {
					fmt.Fprintf(os.Stderr, "tcp-serve: tokens reloaded\n")
				}
			}
		}()

		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		if tlsConf != nil {
			fmt.Fprintf(os.Stderr, "wackypub tcp-serve: listening on %s (workspace %s) with TLS (token auth still required for every RPC)\n", lis.Addr(), wsDir)
		} else {
			fmt.Fprintf(os.Stderr, "wackypub tcp-serve: listening on %s (workspace %s) plaintext\n", lis.Addr(), wsDir)
		}

		serveErr := make(chan error, 2)
		if wsServer != nil {
			fmt.Fprintf(os.Stderr, "wackypub tcp-serve: WebSocket on %s%s, no TLS of its own (expects a reverse proxy)\n", wsLis.Addr(), wsBridgePath)
			go func() { serveErr <- wsServer.Serve(wsLis) }()
		}
		go func() {
			serveErr <- grpcServer.Serve(lis)
		}()

		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "wackypub tcp-serve: SIGTERM received, draining in-flight turns")
			// Close the listener FIRST so Serve unblocks (GracefulStop alone does
			// not unblock Accept on a single-conn listener), then let in-flight
			// turns finish or cancel per the existing cancellation semantics.
			_ = lis.Close()
			// End watch streams now: they are not turns, and GracefulStop would
			// otherwise wait for them however long they run. Real turns are
			// still waited for below.
			sdk.CancelAllWatchStreams()
			// Both at once: a client that is slow to finish on one listener must not delay
			// the goodbye to the clients of the other.
			var drain sync.WaitGroup
			if mcpH != nil {
				drain.Add(1)
				go func() { defer drain.Done(); mcpH.Shutdown() }()
			}
			if wsServer != nil {
				// Shutdown first: GracefulStop closes wsLis, and Close would cut the HTTPS
				// requests that Shutdown is waiting for. Upgraded WebSockets are not HTTP
				// handlers any more, so Shutdown does not wait for them; GracefulStop does.
				// Like GracefulStop, Shutdown waits for running turns however long they take.
				drain.Add(1)
				go func() {
					defer drain.Done()
					_ = wsLis.Shutdown(context.Background())
					wsServer.GracefulStop()
				}()
			}
			grpcServer.GracefulStop()
			drain.Wait()
			fmt.Fprintln(os.Stderr, "wackypub tcp-serve: drained, exiting")
			return nil
		case err := <-serveErr:
			return err
		}
	},
}

var (
	listenAddr     string
	wsListenAddr   string
	mcpServe       bool
	serveTokenFile string
	tlsCertPath    string
	tlsKeyPath     string
	tlsSelfSigned  bool
	// tlsCertOut, when non-empty with tlsSelfSigned, writes the generated self-signed
	// certificate (PEM) to this path so a client can pin it. The fingerprint is always
	// logged at startup regardless.
	tlsCertOut string
	// tlsClientCA, when non-empty, requires clients to present a certificate
	// signed by this CA (PEM file). Certificate check is independent of the
	// bearer token: both are enforced when both are configured.
	tlsClientCA string
)

func init() {
	tcpServeCmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:8423", "TCP listen address (loopback by default; non-loopback requires "+serveTokenEnv+")")
	tcpServeCmd.Flags().StringVar(&wsListenAddr, "ws-listen", "", "also serve over WebSocket at "+wsBridgePath+" on this address, for a reverse proxy with TLS (always requires "+serveTokenEnv+")")
	tcpServeCmd.Flags().BoolVar(&mcpServe, "mcp", false, "enable the MCP streamable-HTTP mount "+mcpPathPrefix+"<scope> on the --ws-listen web listener; requires --ws-listen and an 'mcp' token line in the token file (off by default)")
	tcpServeCmd.Flags().StringVar(&serveTokenFile, "token-file", "", "file holding the bearer token; the file wins over "+serveTokenEnv+" and the variable is removed from the environment after reading. The file must not be readable by other users (mode 0600).")
	tcpServeCmd.Flags().StringVar(&tlsCertPath, "tls-cert", "", "path to the TLS certificate (PEM); requires --tls-key")
	tcpServeCmd.Flags().StringVar(&tlsKeyPath, "tls-key", "", "path to the TLS private key (PEM); requires --tls-cert")
	tcpServeCmd.Flags().BoolVar(&tlsSelfSigned, "tls-self-signed", false, "generate an ECDSA P-256 self-signed certificate at startup bound to the listen addresses")
	tcpServeCmd.Flags().StringVar(&tlsCertOut, "tls-cert-out", "", "with --tls-self-signed, write the generated certificate (PEM) here for client pinning")
	tcpServeCmd.Flags().StringVar(&tlsClientCA, "tls-client-ca", "", "require a client certificate signed by this CA (PEM); requires TLS (--tls-cert/--tls-key or --tls-self-signed)")
}

// tlsConfigForFlags builds the grpc TLS credentials for the server, or nil for
// plaintext. TLS and the bearer token are orthogonal layers: TLS encrypts the
// transport, the token authorizes the caller - a TLS listener STILL requires
// the token (same as plaintext). Providing kess than a full cert+key pair is a
// startup error, not a silent fallback to plaintext.
func tlsConfigForFlags() (*tls.Config, error) {
	provided := tlsCertPath != "" || tlsKeyPath != ""
	selfSigned := tlsSelfSigned
	if provided && selfSigned {
		return nil, fmt.Errorf("--tls-cert/--tls-key and --tls-self-signed are mutually exclusive: provide one or the other")
	}
	if (tlsCertPath == "") != (tlsKeyPath == "") {
		return nil, fmt.Errorf("--tls-cert and --tls-key must be provided together")
	}
	if !provided && !selfSigned {
		if tlsClientCA != "" {
			return nil, fmt.Errorf("--tls-client-ca requires TLS: provide --tls-cert/--tls-key or --tls-self-signed")
		}
		return nil, nil // plaintext default unchanged
	}

	var cert tls.Certificate
	if provided {
		var err error
		cert, err = tls.LoadX509KeyPair(tlsCertPath, tlsKeyPath)
		if err != nil {
			return nil, fmt.Errorf("load TLS cert/key: %w", err)
		}
	} else {
		var err error
		cert, err = generateSelfSignedCert(listenAddr, tlsCertOut)
		if err != nil {
			return nil, err
		}
	}

	conf := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}

	if tlsClientCA != "" {
		caPEM, err := os.ReadFile(tlsClientCA)
		if err != nil {
			return nil, fmt.Errorf("read client CA %s: %w", tlsClientCA, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no usable certificates in client CA file %s", tlsClientCA)
		}
		conf.ClientCAs = pool
		conf.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return conf, nil
}

// generateSelfSignedCert creates an ECDSA P-256 self-signed certificate valid for
// one year, with SANs bound to the listen address hostname + IP, writes the PEM to
// writePath when non-empty, and logs the SHA-256 fingerprint for client pinning.
func generateSelfSignedCert(listenAddr, writePath string) (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate ECDSA key: %w", err)
	}

	host := "127.0.0.1"
	if h, _, err := net.SplitHostPort(listenAddr); err == nil && h != "" {
		host = strings.Trim(h, "[]")
	}

	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = append(ips, ip)
	}
	if ip := net.ParseIP("127.0.0.1"); ip != nil {
		ips = append(ips, ip)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "wackypub tcp-serve self-signed"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           ips,
		DNSNames:              []string{"localhost", host},
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("create self-signed cert: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("marshal ECDSA key: %w", err)
	}

	if writePath != "" {
		var joined []byte
		joined = append(joined, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		if err := os.WriteFile(writePath, joined, 0644); err != nil {
			return tls.Certificate{}, fmt.Errorf("write self-signed cert to %s: %w", writePath, err)
		}
		fmt.Fprintf(os.Stderr, "wackypub tcp-serve: self-signed cert written to %s for client pinning\n", writePath)
	}

	cert, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("assemble tls.Certificate: %w", err)
	}

	if parsed, err := x509.ParseCertificate(der); err == nil {
		fingerprint := sha256Sum(parsed.Raw)
		fmt.Fprintf(os.Stderr, "wackypub tcp-serve: self-signed TLS fingerprint sha256:%s (pin this in the client)\n", fingerprint)
	}
	return cert, nil
}

func sha256Sum(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)
}

// rpcStream adapts one HTTPS request to the gRPC server stream contract.
type rpcStream struct {
	mu   *sync.Mutex
	ctx  context.Context
	w    http.ResponseWriter
	body []byte
	recv bool
}

func (s *rpcStream) Context() context.Context     { return s.ctx }
func (s *rpcStream) SetHeader(metadata.MD) error  { return nil }
func (s *rpcStream) SendHeader(metadata.MD) error { return nil }
func (s *rpcStream) SetTrailer(metadata.MD)       {}
func (s *rpcStream) SendMsg(m any) error {
	b, err := proto.Marshal(m.(proto.Message))
	if err != nil {
		return err
	}
	return writeRPCFrame(s.w, s.mu, rpcFrameMessage, b)
}
func (s *rpcStream) RecvMsg(m any) error {
	if s.recv {
		return io.EOF
	}
	s.recv = true
	return proto.Unmarshal(s.body, m.(proto.Message))
}

// finish writes the single final status frame.
func (s *rpcStream) finish(err error) {
	code := codes.OK
	msg := ""
	if err != nil {
		pb := status.Convert(err).Proto()
		code = codes.Code(pb.GetCode())
		msg = pb.GetMessage()
	}
	st := &rpcstatus.Status{Code: int32(code), Message: msg}
	b, _ := proto.Marshal(st)
	_ = writeRPCFrame(s.w, s.mu, rpcFrameStatus, b)
}

// writeRPCFrame writes one type+length+data frame and flushes.
func writeRPCFrame(w http.ResponseWriter, mu *sync.Mutex, typ byte, data []byte) error {
	mu.Lock()
	defer mu.Unlock()
	hdr := []byte{typ, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(data)))
	_, werr := w.Write(hdr)
	if werr == nil && len(data) > 0 {
		_, werr = w.Write(data)
	}
	if werr != nil {
		return werr
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// statusBytes serializes a google.rpc.Status.
func statusBytes(code codes.Code, msg string) []byte {
	b, _ := proto.Marshal(&rpcstatus.Status{Code: int32(code), Message: msg})
	return b
}

// wsRPCMethodDesc finds the method descriptor by name.
func wsRPCMethodDesc(meth string) (protoreflect.MethodDescriptor, bool) {
	var found protoreflect.MethodDescriptor
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for i := 0; i < fd.Services().Len(); i++ {
			sd := fd.Services().Get(i)
			if string(sd.FullName()) != wsRPCService {
				continue
			}
			for j := 0; j < sd.Methods().Len(); j++ {
				if string(sd.Methods().Get(j).Name()) == meth {
					found = sd.Methods().Get(j)
					return false
				}
			}
		}
		return true
	})
	return found, found != nil
}

// startRPCHeartbeat writes a heartbeat at once then every interval until stopped.
func startRPCHeartbeat(w http.ResponseWriter, mu *sync.Mutex) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	every := wsHeartbeatEvery
	go func() {
		defer close(stopped)
		writeRPCFrame(w, mu, rpcFrameHeartbeat, nil)
		tk := time.NewTicker(every)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case <-tk.C:
				writeRPCFrame(w, mu, rpcFrameHeartbeat, nil)
			}
		}
	}()
	var once sync.Once
	// Safe to call more than once: the handler stops it before the final status and again on the way out.
	return func() { once.Do(func() { close(done) }); <-stopped }
}

// wsHeartbeatEvery is the heartbeat interval on the RPC face.
var wsHeartbeatEvery = 15 * time.Second

func firstToken(tokens []ServeToken) string {
	if len(tokens) == 0 {
		return ""
	}
	return tokens[0].Value
}

// tokensHolder lets SIGHUP swap the accepted token set under the running interceptors.
type tokensHolder struct {
	mu sync.RWMutex
	tk []ServeToken
}

func (h *tokensHolder) tokens() []ServeToken {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.tk
}

func (h *tokensHolder) set(t []ServeToken) {
	h.mu.Lock()
	h.tk = t
	h.mu.Unlock()
}

// reloadTokens re-reads the token source and swaps the set under every face; it is the
// single place SIGHUP and any in-process reload go through.
func reloadTokens(holder *tokensHolder, path string) error {
	t, err := resolveServeTokens(path)
	if err != nil {
		return err
	}
	holder.set(t)
	return nil
}
