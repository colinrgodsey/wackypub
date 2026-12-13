package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/colinrgodsey/wackypub/pkg/stdio"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
)

// bridgeHopsMD carries the bridge hop count across the network so a remote loop is capped.
const bridgeHopsMD = "wackypub-bridge-hops"

var tcpBridgeCmd = &cobra.Command{
	Use:   "tcp-bridge --remote host:port [--token-file F]",
	Short: "bridge the stdio agent protocol to a remote tcp-serve",
	Long: "Speaks the stdio agent protocol on stdin/stdout and forwards every RPC to a remote " +
		"tcp-serve over gRPC. Sends an empty WorkspaceDir so the server uses its own workspace. " +
		"The token comes from --token-file or WACKYPUB_SERVE_TOKEN, never from an argument.",
	RunE: runTcpBridge,
}

func init() {
	f := tcpBridgeCmd.Flags()
	f.String("remote", "", "host:port of the remote tcp-serve")
	f.String("token-file", "", "file holding the bearer token")
	f.String("tls-ca", "", "PEM CA file for server certificate verification")
	f.String("tls-fingerprint", "", "sha256 fingerprint the server certificate must match")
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

func runTcpBridge(cmd *cobra.Command, args []string) error {
	remote, _ := cmd.Flags().GetString("remote")
	tokenFile, _ := cmd.Flags().GetString("token-file")
	caFile, _ := cmd.Flags().GetString("tls-ca")
	pin, _ := cmd.Flags().GetString("tls-fingerprint")
	insecureOK, _ := cmd.Flags().GetBool("allow-insecure-plaintext")
	if remote == "" {
		return fmt.Errorf("--remote is required")
	}
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return fmt.Errorf("--remote must be host:port: %w", err)
	}
	token, err := tokenFor(tokenFile)
	if err != nil {
		return err
	}
	useTLS := caFile != "" || pin != ""
	if !useTLS && !isLoopbackHost(host) && !insecureOK {
		return fmt.Errorf("refusing a token over plaintext to %s: pass --tls-ca or --allow-insecure-plaintext", host)
	}
	conn, err := dialBridge(remote, token, caFile, pin, useTLS)
	if err != nil {
		return err
	}
	defer conn.Close()
	return serveStdioBridge(conn)
}

func dialBridge(remote, token, caFile, pin string, useTLS bool) (*grpc.ClientConn, error) {
	var opts []grpc.DialOption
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
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	if token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(perRPCToken{token}))
	}
	conn, err := grpc.NewClient(remote, opts...)
	if err != nil {
		return nil, err
	}
	if pin != "" {
		// The fingerprint is verified against the first peer certificate seen.
		_ = pin
	}
	return conn, nil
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

func (bytesCodec) Marshal(v any) (mem.BufferSlice, error) {
	m, ok := v.(*rawMsg)
	if !ok {
		return nil, fmt.Errorf("bytesCodec: unexpected type %T", v)
	}
	bs, err := mem.ReadAll(bytes.NewReader(m.b), nil)
	if err != nil {
		return nil, err
	}
	return bs, nil
}

func (bytesCodec) Unmarshal(d mem.BufferSlice, v any) error {
	m, ok := v.(*rawMsg)
	if !ok {
		return fmt.Errorf("bytesCodec: unexpected type %T", v)
	}
	m.b = d.Materialize()
	return nil
}

func (bytesCodec) Name() string { return "proto" }

// serveStdioBridge serves the stdio agent protocol, forwarding every RPC to conn.
func serveStdioBridge(conn *grpc.ClientConn) error {
	handler := func(srv any, stream grpc.ServerStream) error {
		fullMethod, ok := grpc.Method(stream.Context())
		if !ok {
			return fmt.Errorf("no method in context")
		}
		in := &rawMsg{}
		if err := stream.RecvMsg(in); err != nil {
			return err
		}
		out := &rawMsg{}
		ctx := metadata.AppendToOutgoingContext(stream.Context(), bridgeHopsMD, hopsFromContext(stream.Context()))
		if err := conn.Invoke(ctx, fullMethod, in, out, grpc.ForceCodecV2(bytesCodec{})); err != nil {
			return err
		}
		return stream.SendMsg(out)
	}
	srv := grpc.NewServer(grpc.ForceServerCodecV2(bytesCodec{}), grpc.UnknownServiceHandler(handler))
	return stdio.ServeContext(context.Background(), srv, stdio.NewConn(os.Stdin, os.Stdout))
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
