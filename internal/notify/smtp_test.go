package notify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func TestMaskEmail(t *testing.T) {
	cases := map[string]string{
		"alice@example.com": "a***@example.com",
		"a@b.cn":            "a***@b.cn",
		"invalid":           "***",
	}
	for in, want := range cases {
		if got := MaskEmail(in); got != want {
			t.Fatalf("MaskEmail(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderSafeMarkdownHTML(t *testing.T) {
	md := "# 报告标题\n\n<script>alert(1)</script>\n\n- **通过**：[查看链接](https://example.com/a?x=1&y=2)\n- 危险链接：[点我](javascript:alert(2))\n\n```go\nfmt.Println(\"<tag>\")\n```\n"
	rendered := RenderSafeMarkdownHTML(md)
	if strings.Contains(rendered, "<script>") || strings.Contains(rendered, "javascript:") {
		t.Fatalf("unsafe HTML leaked: %s", rendered)
	}
	for _, want := range []string{
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"<strong>通过</strong>",
		`href="https://example.com/a?x=1&amp;y=2"`,
		"&lt;tag&gt;",
		"<h1 ",
		"<ul ",
		"<pre ",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected %q in rendered HTML: %s", want, rendered)
		}
	}
}

func TestBuildMIMEMessage(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	id, raw, err := BuildMIMEMessage("noreply@afinn.cn", EmailMessage{
		To:      "alice@example.com",
		Subject: "任务完成通知",
		Body:    "回归测试 **通过**",
		Format:  FormatMarkdown,
	}, now)
	if err != nil {
		t.Fatalf("BuildMIMEMessage: %v", err)
	}
	if !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@afinn.cn>") {
		t.Fatalf("unexpected message id: %q", id)
	}
	text := string(raw)
	for _, want := range []string{
		"From: noreply@afinn.cn\r\n",
		"To: alice@example.com\r\n",
		"Subject: =?utf-8?q?",
		"multipart/alternative",
		"text/plain; charset=UTF-8",
		"text/html; charset=UTF-8",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in MIME payload:\n%s", want, text)
		}
	}

	if _, _, err := BuildMIMEMessage("noreply@afinn.cn", EmailMessage{
		To:      "alice@example.com",
		Subject: "ok\r\nBcc: evil@attacker.com",
		Body:    "hi",
		Format:  FormatText,
	}, now); err == nil {
		t.Fatal("expected CRLF header injection to be rejected")
	}
}

func selfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}}, &tls.Config{RootCAs: pool, ServerName: "localhost"}
}

type fakeSMTPServer struct {
	authMech     string
	failData     bool
	blockData    bool
	receivedBody string
	receivedFrom string
	receivedTo   string
}

func (f *fakeSMTPServer) serveConn(conn net.Conn, serverTLS *tls.Config, useSTARTTLS bool) {
	defer func() {
		_ = conn.SetDeadline(time.Now().Add(50 * time.Millisecond))
		_ = conn.Close()
	}()
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	writeLine := func(s string) {
		_, _ = rw.WriteString(s + "\r\n")
		_ = rw.Flush()
	}
	writeLine("220 localhost ESMTP ready")
	tlsActive := !useSTARTTLS
	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			writeLine("250-localhost")
			if !tlsActive {
				writeLine("250 STARTTLS")
			} else {
				writeLine("250 AUTH " + f.authMech)
			}
		case upper == "STARTTLS":
			writeLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			rw = bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
			tlsActive = true
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			writeLine("235 Authentication successful")
		case upper == "AUTH LOGIN":
			writeLine("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
			if _, err := rw.ReadString('\n'); err != nil {
				return
			}
			writeLine("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
			if _, err := rw.ReadString('\n'); err != nil {
				return
			}
			writeLine("235 Authentication successful")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			f.receivedFrom = cmd
			writeLine("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			f.receivedTo = cmd
			writeLine("250 OK")
		case upper == "DATA":
			writeLine("354 End data with <CR><LF>.<CR><LF>")
			if f.blockData {
				time.Sleep(5 * time.Second)
				return
			}
			var body strings.Builder
			for {
				dline, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				if dline == ".\r\n" {
					break
				}
				body.WriteString(dline)
			}
			f.receivedBody = body.String()
			if f.failData {
				writeLine("451 temporary local failure")
			} else {
				writeLine("250 Queued")
			}
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		default:
			writeLine("250 OK")
		}
	}
}

func TestSMTPSenderSTARTTLSLoginAndDataErrors(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)

	newPipeDialer := func(srv *fakeSMTPServer, useSTARTTLS bool) func(context.Context, string, string) (net.Conn, error) {
		return func(_ context.Context, _, _ string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				if useSTARTTLS {
					srv.serveConn(serverConn, serverTLS, true)
				} else {
					tlsServer := tls.Server(serverConn, serverTLS)
					if err := tlsServer.Handshake(); err != nil {
						_ = serverConn.Close()
						return
					}
					srv.serveConn(tlsServer, serverTLS, false)
				}
			}()
			return clientConn, nil
		}
	}

	t.Run("smtps_465_plain_success", func(t *testing.T) {
		srv := &fakeSMTPServer{authMech: "PLAIN"}
		sender := NewSMTPSender(SMTPConfig{
			Host:        "localhost",
			Port:        465,
			Email:       "noreply@afinn.cn",
			Password:    "secret-pass",
			Timeout:     5 * time.Second,
			TLSConfig:   clientTLS,
			DialContext: newPipeDialer(srv, false),
		})
		res, err := sender.Send(context.Background(), EmailMessage{
			To:      "alice@example.com",
			Subject: "SMTPS 通知",
			Body:    "**构建完成**",
			Format:  FormatMarkdown,
		})
		if err != nil {
			t.Fatalf("SMTPS Send failed: %v", err)
		}
		if res.MessageID == "" || !strings.Contains(srv.receivedTo, "alice@example.com") {
			t.Fatalf("unexpected result=%+v to=%q", res, srv.receivedTo)
		}
	})

	t.Run("starttls_login_success", func(t *testing.T) {
		srv := &fakeSMTPServer{authMech: "LOGIN"}
		sender := NewSMTPSender(SMTPConfig{
			Host:        "localhost",
			Port:        587,
			Email:       "noreply@afinn.cn",
			Password:    "secret-pass",
			Timeout:     5 * time.Second,
			TLSConfig:   clientTLS,
			DialContext: newPipeDialer(srv, true),
		})
		res, err := sender.Send(context.Background(), EmailMessage{
			To:      "alice@example.com",
			Subject: "完成通知",
			Body:    "一切正常",
			Format:  FormatText,
		})
		if err != nil {
			t.Fatalf("Send failed: %v", err)
		}
		if res.MessageID == "" || !strings.Contains(srv.receivedTo, "alice@example.com") {
			t.Fatalf("unexpected result=%+v to=%q", res, srv.receivedTo)
		}
	})

	t.Run("data_close_failure_marks_effect_unknown", func(t *testing.T) {
		srv := &fakeSMTPServer{authMech: "PLAIN", failData: true}
		sender := NewSMTPSender(SMTPConfig{
			Host:        "localhost",
			Port:        587,
			Email:       "noreply@afinn.cn",
			Password:    "secret-pass",
			Timeout:     5 * time.Second,
			TLSConfig:   clientTLS,
			DialContext: newPipeDialer(srv, true),
		})
		_, err := sender.Send(context.Background(), EmailMessage{
			To:      "alice@example.com",
			Subject: "测试失败",
			Body:    "hello",
		})
		var dErr *DeliveryError
		if !errors.As(err, &dErr) || dErr.Effect != EffectUnknown || dErr.Code != "delivery_failed" {
			t.Fatalf("expected DeliveryError with effect=unknown, got %v", err)
		}
	})

	t.Run("context_cancel_interrupts_data", func(t *testing.T) {
		srv := &fakeSMTPServer{authMech: "PLAIN", blockData: true}
		sender := NewSMTPSender(SMTPConfig{
			Host:        "localhost",
			Port:        587,
			Email:       "noreply@afinn.cn",
			Password:    "secret-pass",
			Timeout:     5 * time.Second,
			TLSConfig:   clientTLS,
			DialContext: newPipeDialer(srv, true),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := sender.Send(ctx, EmailMessage{
			To:      "alice@example.com",
			Subject: "超时中断",
			Body:    "hello",
		})
		if err == nil || time.Since(started) > 2*time.Second {
			t.Fatalf("expected prompt cancellation error, got err=%v elapsed=%s", err, time.Since(started))
		}
	})
}
