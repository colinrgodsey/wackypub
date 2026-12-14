package cmd

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

// bridgeHopsMD carries the bridge hop count across the network so a remote loop is capped.
const bridgeHopsMD = "wackypub-bridge-hops"

// maxBridgeMsgBytes matches the server's raised limit (PR 153).
const maxBridgeMsgBytes = 50 << 20

var tcpBridgeCmd = &cobra.Command{
	Use:   "tcp-bridge --remote host:port|wss://host/v1/bridge|https://host/v1/rpc [--token-file F]",
	Short: "bridge the stdio agent protocol to a remote tcp-serve",
	Long: "Speaks the stdio agent protocol on stdin/stdout and forwards every RPC to a remote " +
		"tcp-serve over gRPC, clearing WorkspaceDir so the server uses its own workspace. " +
		"The token comes from --token-file or WACKYPUB_SERVE_TOKEN, never from an argument.\n\n" +
		"A wss:// remote reaches a tcp-serve --ws-listen behind an HTTPS reverse proxy. It honours " +
		"HTTPS_PROXY and verifies the certificate with the system root store; the --tls flags " +
		"apply to host:port remotes only.",
	RunE: runTcpBridge,
}

func init() {
	f := tcpBridgeCmd.Flags()
	f.String("remote", "", "host:port of the remote tcp-serve, or wss://host/v1/bridge for its WebSocket listener")
	f.String("token-file", "", "file holding the bearer token")
	f.Bool("tls", false, "use TLS with the system root store")
	f.String("tls-ca", "", "PEM CA file for server certificate verification")
	f.String("tls-fingerprint", "", "sha256 fingerprint the server certificate must match")
	f.String("tls-cert", "", "PEM client certificate to present to the server (with --tls-key; turns TLS on)")
	f.String("tls-key", "", "PEM private key for --tls-cert (must not be readable by other users)")
	f.Bool("allow-insecure-plaintext", false, "allow a token over plaintext to a non-loopback host")
	RootCmd.AddCommand(tcpBridgeCmd)
}

// tokenFor resolves the bearer token: --token-file wins over the environment.
func tokenFor(file string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("reading token file: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return os.Getenv("WACKYPUB_SERVE_TOKEN"), nil
}

// isLoopbackHost reports whether host is a loopback address or name.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateCertFlags reports flag-level misuse of the client certificate flags.
func validateCertFlags(certFile, keyFile string, insecureOK bool) error {
	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("--tls-cert and --tls-key must be used together")
	}
	if certFile != "" && insecureOK {
		return fmt.Errorf("--tls-cert/--tls-key cannot be combined with --allow-insecure-plaintext: a client certificate only matters on a verified TLS connection")
	}
	return nil
}

// refusePlaintext is the plaintext policy as a pure function so tests can call it.
func refusePlaintext(host string, useTLS, insecureOK bool) error {
	if useTLS || insecureOK || isLoopbackHost(host) {
		return nil
	}
	return fmt.Errorf("refusing a token over plaintext to %s: pass --tls, --tls-ca or --allow-insecure-plaintext", host)
}

func runTcpBridge(cmd *cobra.Command, args []string) error {
	remote, _ := cmd.Flags().GetString("remote")
	tokenFile, _ := cmd.Flags().GetString("token-file")
	useTLSFlag, _ := cmd.Flags().GetBool("tls")
	caFile, _ := cmd.Flags().GetString("tls-ca")
	pin, _ := cmd.Flags().GetString("tls-fingerprint")
	certFile, _ := cmd.Flags().GetString("tls-cert")
	keyFile, _ := cmd.Flags().GetString("tls-key")
	insecureOK, _ := cmd.Flags().GetBool("allow-insecure-plaintext")
	if remote == "" {
		return fmt.Errorf("--remote is required")
	}
	if err := validateCertFlags(certFile, keyFile, insecureOK); err != nil {
		return err
	}
	useTLS := useTLSFlag || caFile != "" || pin != "" || certFile != ""
	token, err := tokenFor(tokenFile)
	if err != nil {
		return err
	}
	if ru, isRPC, err := parseRPCRemote(remote); isRPC {
		if err != nil {
			return err
		}
		if useTLS {
			return fmt.Errorf("the --tls flags apply to host:port remotes only: https:// always verifies the certificate")
		}
		if ru.Scheme == "http" && !insecureOK && !isLoopbackHost(ru.Hostname()) {
			return fmt.Errorf("refusing http:// to %s: use https:// or --allow-insecure-plaintext", ru.Hostname())
		}
		return serveStdioBridge(&httpsRPC{base: ru.String(), token: token, hc: rpcHTTPClient()})
	}
	if u, isWS, err := parseWSRemote(remote); isWS {
		if err != nil {
			return err
		}
		if useTLS {
			return fmt.Errorf("the --tls flags apply to host:port remotes only: wss:// always verifies the server with the system root store")
		}
		if u.Scheme == "ws" && !insecureOK && !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("refusing a token over plaintext to %s: use wss:// or --allow-insecure-plaintext", u.Hostname())
		}
		conn, err := grpc.NewClient("passthrough:///"+u.Host, append(bridgeDialOptions(token),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dialWS(ctx, u, token) }),
		)...)
		if err != nil {
			return err
		}
		defer conn.Close()
		return serveStdioBridge(conn)
	}
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return fmt.Errorf("--remote must be host:port or a wss:// URL: %w", err)
	}
	if err := refusePlaintext(host, useTLS, insecureOK); err != nil {
		return err
	}
	conn, err := dialBridge(remote, token, caFile, pin, certFile, keyFile, useTLS)
	if err != nil {
		return err
	}
	defer conn.Close()
	return serveStdioBridge(conn)
}

func dialBridge(remote, token, caFile, pin, certFile, keyFile string, useTLS bool) (*grpc.ClientConn, error) {
	opts := bridgeDialOptions(token)
	if useTLS {
		cfg := &tls.Config{ServerName: remoteHost(remote)}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("reading CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("CA file %q holds no certificates", caFile)
			}
			cfg.RootCAs = pool
		}
		if pin != "" {
			want := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(pin)), "sha256:")
			// Without a CA the fingerprint is the trust check, so a self-signed server works.
			// VerifyConnection below still runs on every handshake.
			cfg.InsecureSkipVerify = caFile == ""
			cfg.VerifyConnection = func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return fmt.Errorf("server presented no certificate")
				}
				got := fingerprintOf(cs.PeerCertificates)
				if got != want {
					return fmt.Errorf("server certificate fingerprint %s does not match %s", got, want)
				}
				return nil
			}
		}
		if certFile != "" {
			certs, err := clientCertPair(certFile, keyFile)
			if err != nil {
				return nil, err
			}
			cfg.Certificates = certs
		}
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	return grpc.NewClient(remote, opts...)
}

// bridgeDialOptions are the options every bridge connection needs, whatever its transport.
func bridgeDialOptions(token string) []grpc.DialOption {
	opts := []grpc.DialOption{
		grpc.WithCodec(bytesCodec{}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxBridgeMsgBytes), grpc.MaxCallSendMsgSize(maxBridgeMsgBytes)),
	}
	if token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(perRPCToken{token}))
	}
	return opts
}

// clientCertPair loads the PEM client certificate/key pair presented to the
// server. A key file readable by other users is refused before it is read:
// the key outlives the connection and 0600 is the only acceptable mode.
func clientCertPair(certFile, keyFile string) ([]tls.Certificate, error) {
	info, err := os.Stat(keyFile)
	if err != nil {
		return nil, fmt.Errorf("tls key file: %w", err)
	}
	if m := info.Mode() & 0o044; m != 0 {
		return nil, fmt.Errorf("tls key file %s is readable by other users (mode 0%o); chmod it to 0600 before use", keyFile, info.Mode())
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("reading client certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading client key: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("client certificate/key pair: %w", err)
	}
	return []tls.Certificate{pair}, nil
}

func remoteHost(remote string) string {
	h, _, err := net.SplitHostPort(remote)
	if err != nil {
		return remote
	}
	return h
}

type perRPCToken struct{ token string }

func (p perRPCToken) GetRequestMetadata(ctx context.Context, uri ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + p.token}, nil
}
func (p perRPCToken) RequireTransportSecurity() bool { return false }

// fingerprintOf returns the sha256 hex of a peer certificate.
func fingerprintOf(certs []*x509.Certificate) string {
	if len(certs) == 0 {
		return ""
	}
	sum := sha256.Sum256(certs[0].Raw)
	return hex.EncodeToString(sum[:])
}

// rawMsg carries an opaque gRPC payload so the bridge never needs method descriptors.
type rawMsg struct{ b []byte }

type bytesCodec struct{}

func (bytesCodec) Marshal(v any) ([]byte, error) {
	m, ok := v.(*rawMsg)
	if !ok {
		return nil, fmt.Errorf("bytesCodec: unexpected type %T", v)
	}
	return m.b, nil
}

func (bytesCodec) Unmarshal(d []byte, v any) error {
	m, ok := v.(*rawMsg)
	if !ok {
		return fmt.Errorf("bytesCodec: unexpected type %T", v)
	}
	m.b = d
	return nil
}

func (bytesCodec) Name() string { return "proto" }

func (bytesCodec) String() string { return "proto" }

// methodDesc finds the descriptor for a full method name in the global registry.
func methodDesc(fullMethod string) (protoreflect.MethodDescriptor, bool) {
	name := strings.TrimPrefix(fullMethod, "/")
	svc, meth, ok := strings.Cut(name, "/")
	if !ok {
		return nil, false
	}
	var found protoreflect.MethodDescriptor
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for i := 0; i < fd.Services().Len(); i++ {
			sd := fd.Services().Get(i)
			if string(sd.FullName()) != svc {
				continue
			}
			for j := 0; j < sd.Methods().Len(); j++ {
				md := sd.Methods().Get(j)
				if string(md.Name()) == meth {
					found = md
					return false
				}
			}
		}
		return true
	})
	return found, found != nil
}

// clearWorkspaceDir blanks the WorkspaceDir field of a request so the server uses its own.
func clearWorkspaceDir(b []byte, fullMethod string) []byte {
	md, ok := methodDesc(fullMethod)
	if !ok {
		return b
	}
	msgType, err := protoregistry.GlobalTypes.FindMessageByName(md.Input().FullName())
	if err != nil {
		return b
	}
	dm := dynamicpb.NewMessage(msgType.Descriptor())
	if err := proto.Unmarshal(b, dm); err != nil {
		return b
	}
	if fd := dm.Descriptor().Fields().ByName("workspace_dir"); fd != nil {
		dm.Clear(fd)
	}
	out, err := proto.Marshal(dm)
	if err != nil {
		return b
	}
	return out
}

// serveStdioBridge serves the stdio agent protocol, forwarding every RPC to conn.
func serveStdioBridge(conn grpc.ClientConnInterface) error {
	handler := func(srv any, stream grpc.ServerStream) error {
		fullMethod, ok := grpc.Method(stream.Context())
		if !ok {
			return fmt.Errorf("no method in context")
		}
		in := &rawMsg{}
		if err := stream.RecvMsg(in); err != nil {
			return err
		}
		body := clearWorkspaceDir(in.b, fullMethod)
		ctx := metadata.AppendToOutgoingContext(stream.Context(), bridgeHopsMD, hopsFromContext(stream.Context()))
		md, streaming := methodDesc(fullMethod)
		if !streaming || !md.IsStreamingServer() {
			out := &rawMsg{}
			if err := conn.Invoke(ctx, fullMethod, &rawMsg{b: body}, out); err != nil {
				return err
			}
			return stream.SendMsg(out)
		}
		sd := descFor(fullMethod)
		st, err := conn.NewStream(ctx, &sd.Streams[0], fullMethod)
		if err != nil {
			return err
		}
		if err := st.SendMsg(&rawMsg{b: body}); err != nil {
			return err
		}
		for {
			out := &rawMsg{}
			if err := st.RecvMsg(out); err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
			if err := stream.SendMsg(out); err != nil {
				return err
			}
		}
	}
	srv := grpc.NewServer(
		grpc.ForceServerCodec(bytesCodec{}),
		grpc.UnknownServiceHandler(handler),
		grpc.MaxRecvMsgSize(maxBridgeMsgBytes),
		grpc.MaxSendMsgSize(maxBridgeMsgBytes),
	)
	return stdio.ServeContext(context.Background(), srv, stdio.NewConn(os.Stdin, os.Stdout))
}

// descFor builds a minimal ServiceDesc for conn.NewStream.
func descFor(fullMethod string) grpc.ServiceDesc {
	name := strings.TrimPrefix(fullMethod, "/")
	svc, meth, _ := strings.Cut(name, "/")
	return grpc.ServiceDesc{
		ServiceName: svc,
		Methods:     []grpc.MethodDesc{{MethodName: meth, Handler: nil}},
		Streams:     []grpc.StreamDesc{{StreamName: meth, ServerStreams: true, ClientStreams: false}},
	}
}

// hopsFromContext reads the inbound hop count so the bridge can forward it.
func hopsFromContext(ctx context.Context) string {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get(bridgeHopsMD); len(v) > 0 {
			return v[0]
		}
	}
	return os.Getenv("WACKYPUB_BRIDGE_HOPS")
}

// parseRPCRemote reports whether remote is the plain-HTTPS RPC face.
func parseRPCRemote(remote string) (*url.URL, bool, error) {
	if !strings.HasPrefix(remote, "https://") && !strings.HasPrefix(remote, "http://") {
		return nil, false, nil
	}
	u, err := url.Parse(remote)
	if err != nil {
		return nil, true, fmt.Errorf("malformed remote")
	}
	if u.User != nil || u.RawQuery != "" || u.Hostname() == "" || u.Fragment != "" {
		return nil, true, fmt.Errorf("credentials or a query in the remote URL are not allowed")
	}
	if u.Path == "" || u.Path == "/" {
		return nil, true, fmt.Errorf("an https:// remote must name the /v1/rpc path")
	}
	return u, true, nil
}

// rpcHTTPClient is the client for an https:// remote. It keeps the default transport's
// settings (HTTP/2, dial and TLS handshake timeouts, idle-connection limits), follows no
// redirect, and sends https:// requests through HTTPS_PROXY or https_proxy when one is set.
// Unlike http.ProxyFromEnvironment it also proxies loopback hosts, and it ignores NO_PROXY.
func rpcHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = rpcIdleLimit
	tr.Proxy = http.ProxyFromEnvironment
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// rpcProxy picks the proxy for one request of the https:// remote.
func rpcProxy(r *http.Request) (*url.URL, error) {
	if r.URL.Scheme != "https" {
		return nil, nil
	}
	for _, name := range []string{"HTTPS_PROXY", "https_proxy"} {
		if p := os.Getenv(name); p != "" {
			return url.Parse(p)
		}
	}
	return nil, nil
}
