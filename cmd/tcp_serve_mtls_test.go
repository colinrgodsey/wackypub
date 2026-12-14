package cmd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// testCA bundles a freshly-generated CA plus its PEM file path on disk, suitable
// for handing to tcp-serve via --tls-client-ca.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	path string
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "wackypub-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key, path: path}
}

// issueClientCert signs a client certificate with the given CA. notAfter can be
// in the past for the expired-certificate refusal case.
func (ca testCA) issueClientCert(t *testing.T, cn string, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// spawnMTLSServe starts the real binary in tcp-serve mode with --tls-self-signed
// (server identity cert written to certOut for client pinning) and
// --tls-client-ca pointing at caPath. WACKYPUB_SERVE_TOKEN is set from token when
// non-empty (and is always unset from the ambient env first, so a leaked CI token
// cannot mask refusal cases). Returns the bound address and cleanup.
func spawnMTLSServe(t *testing.T, wsDir, caPath, certOut string, token string) net.Addr {
	t.Helper()
	bin := getWackypubBin(t)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	argv := []string{"tcp-serve", "--listen", addr, "--tls-self-signed", "--tls-cert-out", certOut, "--tls-client-ca", caPath}
	cmd := exec.Command(bin, argv...)
	cmd.Dir = wsDir
	var stderrBuf safeBuffer
	cmd.Stderr = &stderrBuf
	// Always strip any ambient WACKYPUB_SERVE_TOKEN so the server starts with the
	// exact token the test intends (empty = no token required).
	base := os.Environ()
	filtered := base[:0]
	for _, e := range base {
		if !strings.HasPrefix(e, serveTokenEnv+"=") {
			filtered = append(filtered, e)
		}
	}
	if token != "" {
		filtered = append(filtered, serveTokenEnv+"="+token)
	}
	cmd.Env = filtered
	if err := cmd.Start(); err != nil {
		t.Fatalf("start tcp-serve: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	// Readiness: wait for the generated cert file, then a successful TCP accept.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(certOut); err == nil {
			if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
				_ = conn.Close()
				return lis.Addr()
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("tcp-serve did not become ready (stderr: %s)", stderrBuf.String())
	return nil
}

// mtlsClient builds a grpc client with the given client certificate (may be the
// zero value for "no client cert") pinned to the generated server cert.
func mtlsClient(t *testing.T, addr string, serverCertPath string, clientCert tls.Certificate) (*grpc.ClientConn, agentv1.AgentServiceClient) {
	t.Helper()
	data, err := os.ReadFile(serverCertPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		t.Fatalf("server cert did not parse into a pool")
	}
	tlsConf := &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
	if len(clientCert.Certificate) > 0 {
		tlsConf.Certificates = []tls.Certificate{clientCert}
	}
	gc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsConf)))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = gc.Close() })
	return gc, agentv1.NewAgentServiceClient(gc)
}

// callListAgents performs one real ListAgents call (the "actual call" the card
// requires each refusal/acceptance be checked on).
func callListAgents(t *testing.T, client agentv1.AgentServiceClient, token string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	_, err := client.ListAgents(ctx, &agentv1.ListAgentsRequest{})
	return err
}

func TestTCPServe_MTLS_ValidClientCertAccepted(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "mtls-ok")
	ca := newTestCA(t)
	certOut := filepath.Join(t.TempDir(), "server.pem")
	const token = "mtls-token"
	addr := spawnMTLSServe(t, wsDir, ca.path, certOut, token)

	clientCert := ca.issueClientCert(t, "valid-client", time.Now().Add(time.Hour))
	_, client := mtlsClient(t, addr.String(), certOut, clientCert)
	if err := callListAgents(t, client, token); err != nil {
		t.Fatalf("valid client cert with correct token refused: %v", err)
	}
}

func TestTCPServe_MTLS_NoClientCertRefused(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "mtls-none")
	ca := newTestCA(t)
	certOut := filepath.Join(t.TempDir(), "server.pem")
	const token = "mtls-token"
	addr := spawnMTLSServe(t, wsDir, ca.path, certOut, token)

	_, client := mtlsClient(t, addr.String(), certOut, tls.Certificate{})
	err := callListAgents(t, client, token)
	if err == nil {
		t.Fatalf("no client cert was accepted, want refusal")
	}
	t.Logf("no-cert refusal: %v", err)
}

func TestTCPServe_MTLS_WrongCACertRefused(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "mtls-wrong")
	ca := newTestCA(t)
	otherCA := newTestCA(t)
	certOut := filepath.Join(t.TempDir(), "server.pem")
	const token = "mtls-token"
	addr := spawnMTLSServe(t, wsDir, ca.path, certOut, token)

	// Signed by a different CA than the server trusts.
	clientCert := otherCA.issueClientCert(t, "wrong-ca-client", time.Now().Add(time.Hour))
	_, client := mtlsClient(t, addr.String(), certOut, clientCert)
	err := callListAgents(t, client, token)
	if err == nil {
		t.Fatalf("cert from another CA was accepted, want refusal")
	}
	t.Logf("wrong-CA refusal: %v", err)
}

func TestTCPServe_MTLS_ExpiredCertRefused(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "mtls-expired")
	ca := newTestCA(t)
	certOut := filepath.Join(t.TempDir(), "server.pem")
	const token = "mtls-token"
	addr := spawnMTLSServe(t, wsDir, ca.path, certOut, token)

	// Signed by the right CA but already expired.
	clientCert := ca.issueClientCert(t, "expired-client", time.Now().Add(-time.Hour))
	_, client := mtlsClient(t, addr.String(), certOut, clientCert)
	err := callListAgents(t, client, token)
	if err == nil {
		t.Fatalf("expired client cert was accepted, want refusal")
	}
	t.Logf("expired refusal: %v", err)
}

func TestTCPServe_MTLS_ValidCertWrongTokenRefused(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "mtls-tok")
	ca := newTestCA(t)
	certOut := filepath.Join(t.TempDir(), "server.pem")
	const token = "mtls-token"
	addr := spawnMTLSServe(t, wsDir, ca.path, certOut, token)

	clientCert := ca.issueClientCert(t, "valid-client-wrong-token", time.Now().Add(time.Hour))
	_, client := mtlsClient(t, addr.String(), certOut, clientCert)
	err := callListAgents(t, client, "wrong-token")
	if err == nil {
		t.Fatalf("valid cert with wrong bearer token accepted, want refusal")
	}
	st, ok := status.FromError(err)
	if !ok || st.Code().String() != "Unauthenticated" {
		t.Fatalf("wrong-token refusal should be Unauthenticated, got: %v", err)
	}
	t.Logf("wrong-token refusal: %v", err)
}

// TestTCPServe_MTLS_ClientCARequiresTLS pins the flag contract: --tls-client-ca
// without TLS must fail at startup, not silently ignore the client CA.
func TestTCPServe_MTLS_ClientCARequiresTLS(t *testing.T) {
	wsDir, _ := stdioWorkspace(t, "mtls-flag")
	ca := newTestCA(t)
	certOut := filepath.Join(t.TempDir(), "never.pem")

	bin := getWackypubBin(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	cmd := exec.Command(bin, "tcp-serve", "--listen", addr, "--tls-client-ca", ca.path)
	cmd.Dir = wsDir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("tcp-serve with --tls-client-ca and no TLS started successfully, want startup error")
	}
	if !strings.Contains(string(out), "--tls-client-ca requires TLS") {
		t.Fatalf("unexpected error: %s", out)
	}
	t.Logf("client-ca-without-TLS correctly refused: %s", strings.TrimSpace(string(out)))
	_ = certOut
	_ = fmt.Sprintf
}
