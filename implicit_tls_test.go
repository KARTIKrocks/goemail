package email

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTLSFakeSMTPServer is newFakeSMTPServer behind implicit TLS, with a
// self-signed certificate for loopback that the returned pool trusts.
func newTLSFakeSMTPServer(t *testing.T, listenAddr string) (*fakeSMTPServer, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake smtp"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	ln, err := tls.Listen("tcp", listenAddr, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTPServer{listener: ln, addr: ln.Addr().String()}
	go s.serve(t)
	t.Cleanup(s.close)
	return s, roots
}

func smtpConfigFor(t *testing.T, addr string) SMTPConfig {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return SMTPConfig{
		Host: host, Port: p, Username: "api_token", Password: "secret",
		From: "from@example.com", Timeout: 2 * time.Second, MaxRetries: -1,
	}
}

func testMessage() *Email {
	return NewEmail().AddTo("to@example.com").SetSubject("hi").SetBody("body")
}

func TestSMTPSender_ImplicitTLS(t *testing.T) {
	for name, poolSize := range map[string]int{"direct": 0, "pooled": 1} {
		t.Run(name, func(t *testing.T) {
			server, roots := newTLSFakeSMTPServer(t, "127.0.0.1:0")
			cfg := smtpConfigFor(t, server.addr)
			cfg.UseImplicitTLS, cfg.PoolSize, cfg.rootCAs = true, poolSize, roots

			sender, err := NewSMTPSender(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer sender.Close()

			for range 2 {
				if err := sender.Send(context.Background(), testMessage()); err != nil {
					t.Fatalf("Send: %v", err)
				}
			}
			if got := server.msgCount.Load(); got != 2 {
				t.Errorf("messages = %d, want 2", got)
			}
		})
	}
}

// An IPv6 Host works with and without brackets, including for certificate
// verification.
func TestSMTPSender_IPv6Host(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	ln.Close()

	for _, host := range []string{"::1", "[::1]"} {
		for name, poolSize := range map[string]int{"direct": 0, "pooled": 1} {
			t.Run(host+"/"+name, func(t *testing.T) {
				server, roots := newTLSFakeSMTPServer(t, "[::1]:0")
				cfg := smtpConfigFor(t, server.addr)
				cfg.Host = host
				cfg.UseImplicitTLS, cfg.PoolSize, cfg.rootCAs = true, poolSize, roots

				sender, err := NewSMTPSender(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer sender.Close()

				if err := sender.Send(context.Background(), testMessage()); err != nil {
					t.Fatalf("Send: %v", err)
				}
			})
		}
	}
}

func TestSMTPSender_ImplicitTLSVerifiesCertificate(t *testing.T) {
	server, _ := newTLSFakeSMTPServer(t, "127.0.0.1:0")
	cfg := smtpConfigFor(t, server.addr)
	cfg.UseImplicitTLS = true

	sender, err := NewSMTPSender(cfg)
	if err != nil {
		t.Fatal(err)
	}
	err = sender.Send(context.Background(), testMessage())
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("error = %v, want a certificate error", err)
	}
}

// A plaintext client on a TLS-only port waits for a greeting that never comes.
// Both paths must give up after Timeout instead of hanging.
func TestSMTPSender_SilentServerTimesOut(t *testing.T) {
	for name, poolSize := range map[string]int{"direct": 0, "pooled": 1} {
		t.Run(name, func(t *testing.T) {
			server, _ := newTLSFakeSMTPServer(t, "127.0.0.1:0")
			cfg := smtpConfigFor(t, server.addr)
			cfg.Timeout, cfg.PoolSize = 200*time.Millisecond, poolSize

			sender, err := NewSMTPSender(cfg)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- sender.Send(context.Background(), testMessage()) }()

			select {
			case err := <-done:
				if err == nil {
					t.Error("expected an error")
				}
				sender.Close()
			case <-time.After(3 * time.Second):
				t.Fatal("Send hung past the timeout")
			}
		})
	}
}

func TestSMTPConfig_BothTLSModes(t *testing.T) {
	cfg := SMTPConfig{Host: "h", Port: 465, UseTLS: true, UseImplicitTLS: true}
	if _, err := NewSMTPSender(cfg); !errors.Is(err, ErrTLSModeConflict) {
		t.Errorf("error = %v, want ErrTLSModeConflict", err)
	}
}
