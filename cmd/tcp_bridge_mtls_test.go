package cmd

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// genCA creates a self-signed CA and returns its parsed certificate, key and
// PEM bytes.
func genCA(t *testing.T, commonName string) (*x509.Certificate, *rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// genSignedCert signs a leaf certificate (client and/or server use) with the
// given CA and returns its PEM certificate and key.
func genSignedCert(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey, commonName string, ips []net.IP) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{commonName},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// startMTLSServer runs a gRPC TLS server on 127.0.0.1:0 that REQUIRES and
// verifies a client certificate against cAs, echoing "ok:"+payload. It stands
// in for a tcp-serve with --tls-client-ca, which is not merged yet, so the
// requirement can be configured in-test.
func startMTLSServer(t *testing.T, serverCert, serverKey []byte, cAs *x509.CertPool) (remote string, stop func()) {
	t.Helper()
	cert, err := tls.X509KeyPair(serverCert, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    cAs,
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.ForceServerCodec(bytesCodec{}),
		grpc.UnknownServiceHandler(func(srv any, ss grpc.ServerStream) error {
			in := &rawMsg{}
			if err := ss.RecvMsg(in); err != nil {
				return err
			}
			return ss.SendMsg(&rawMsg{b: append([]byte("ok:"), in.b...)})
		}),
	)
	go srv.Serve(lis)
	return lis.Addr().String(), func() { srv.Stop() }
}

// invokeEcho dials remote the way the bridge does and makes a real unary call.
func invokeEcho(t *testing.T, remote, caFile, certFile, keyFile string) error {
	t.Helper()
	conn, err := dialBridge(remote, "test-token", caFile, "", certFile, keyFile, true)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := &rawMsg{}
	if err := conn.Invoke(ctx, "/wackypub.v1.AgentService/InspectAgent", &rawMsg{b: []byte("ping")}, out); err != nil {
		return err
	}
	if string(out.b) != "ok:ping" {
		return fmt.Errorf("unexpected echo %q", out.b)
	}
	return nil
}

func TestTCPBridgeClientCertificate(t *testing.T) {
	caA, caAKey, caAPem := genCA(t, "test-ca-a")
	caB, caBKey, _ := genCA(t, "test-ca-b")

	dir := t.TempDir()
	write := func(name string, b []byte, perm os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, perm); err != nil {
			t.Fatal(err)
		}
		return p
	}

	serverCertPEM, serverKeyPEM := genSignedCert(t, caA, caAKey, "127.0.0.1", []net.IP{net.ParseIP("127.0.0.1")})
	clientOKCertPEM, clientOKKeyPEM := genSignedCert(t, caA, caAKey, "client-ok", nil)
	clientWrongCertPEM, clientWrongKeyPEM := genSignedCert(t, caB, caBKey, "client-wrong", nil)

	caAFile := write("ca-a.pem", caAPem, 0o600)
	write("server.pem", serverCertPEM, 0o644)
	write("server.key", serverKeyPEM, 0o600)
	clientOKCert := write("client-ok.pem", clientOKCertPEM, 0o644)
	clientOKKey := write("client-ok.key", clientOKKeyPEM, 0o600)
	clientWrongCert := write("client-wrong.pem", clientWrongCertPEM, 0o644)
	clientWrongKey := write("client-wrong.key", clientWrongKeyPEM, 0o600)

	poolA := x509.NewCertPool()
	if !poolA.AppendCertsFromPEM(caAPem) {
		t.Fatal("no CA certificate appended")
	}

	remote, stop := startMTLSServer(t, serverCertPEM, serverKeyPEM, poolA)
	defer stop()

	t.Run("right certificate works", func(t *testing.T) {
		if err := invokeEcho(t, remote, caAFile, clientOKCert, clientOKKey); err != nil {
			t.Fatalf("expected the call to succeed with the right client certificate: %v", err)
		}
	})
	t.Run("no certificate fails", func(t *testing.T) {
		if err := invokeEcho(t, remote, caAFile, "", ""); err == nil {
			t.Fatal("expected the call to fail without a client certificate")
		}
	})
	t.Run("wrong CA fails", func(t *testing.T) {
		if err := invokeEcho(t, remote, caAFile, clientWrongCert, clientWrongKey); err == nil {
			t.Fatal("expected the call to fail with a certificate signed by an untrusted CA")
		}
	})
}

func TestClientCertPair_RefusesWorldReadableKey(t *testing.T) {
	dir := t.TempDir()
	caReadonly, caReadonlyKey, _ := genCA(t, "test-ca-readonly")
	cert, key := genSignedCert(t, caReadonly, caReadonlyKey, "client-readonly", nil)
	certFile := filepath.Join(dir, "client.pem")
	keyFile := filepath.Join(dir, "client.key")
	if err := os.WriteFile(certFile, cert, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, key, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := clientCertPair(certFile, keyFile); err == nil {
		t.Fatal("expected a world-readable key to be refused")
	} else if !strings.Contains(err.Error(), "readable by other users") {
		t.Fatalf("expected a clear permission error, got: %v", err)
	}
	if _, err := clientCertPair(certFile, filepath.Join(dir, "missing.key")); err == nil {
		t.Fatal("expected a missing key to error")
	}
}

func TestValidateCertFlags(t *testing.T) {
	if err := validateCertFlags("c.pem", "k.pem", false); err != nil {
		t.Fatalf("both flags must be accepted: %v", err)
	}
	if err := validateCertFlags("", "", false); err != nil {
		t.Fatalf("neither flag must be accepted: %v", err)
	}
	if err := validateCertFlags("c.pem", "", false); err == nil {
		t.Fatal("cert without key must be refused")
	}
	if err := validateCertFlags("", "k.pem", false); err == nil {
		t.Fatal("key without cert must be refused")
	}
	if err := validateCertFlags("c.pem", "k.pem", true); err == nil {
		t.Fatal("client certificate with --allow-insecure-plaintext must be refused")
	}
}
