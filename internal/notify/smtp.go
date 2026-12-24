package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const DefaultTimeout = 15 * time.Second

type SMTPConfig struct {
	Host        string
	Port        int
	Email       string
	Password    string
	Timeout     time.Duration
	TLSConfig   *tls.Config
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

type SMTPSender struct {
	cfg SMTPConfig
}

func NewSMTPSender(cfg SMTPConfig) *SMTPSender {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &SMTPSender{cfg: cfg}
}

func (s *SMTPSender) Send(ctx context.Context, msg EmailMessage) (EmailResult, error) {
	if err := validateEmailMessage(msg); err != nil {
		return EmailResult{}, err
	}
	if strings.ContainsAny(s.cfg.Email, "\r\n\x00") || strings.ContainsAny(s.cfg.Host, "\r\n\x00 ") || s.cfg.Port < 1 || s.cfg.Port > 65535 {
		return EmailResult{}, &DeliveryError{
			Stage:   "config",
			Code:    "notification_unavailable",
			Message: "Email notification service is misconfigured.",
			Effect:  EffectNone,
		}
	}

	timeout := s.cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	dialFn := s.cfg.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: timeout}
		dialFn = dialer.DialContext
	}
	rawConn, err := dialFn(sendCtx, "tcp", addr)
	if err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "dial",
			Code:    "notification_unavailable",
			Message: "Unable to connect to SMTP server.",
			Effect:  EffectNone,
			Err:     err,
		}
	}

	if deadline, ok := sendCtx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	}
	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-sendCtx.Done():
			_ = rawConn.SetDeadline(time.Now())
			_ = rawConn.Close()
		case <-doneWatch:
		}
	}()
	defer close(doneWatch)

	tlsCfg := s.tlsConfig()
	var client *smtp.Client
	if s.cfg.Port == 465 {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(sendCtx); err != nil {
			_ = tlsConn.Close()
			return EmailResult{}, &DeliveryError{
				Stage:   "tls",
				Code:    "notification_unavailable",
				Message: "SMTP TLS handshake failed.",
				Effect:  EffectNone,
				Err:     err,
			}
		}
		client, err = smtp.NewClient(tlsConn, s.cfg.Host)
		if err != nil {
			_ = tlsConn.Close()
			return EmailResult{}, &DeliveryError{
				Stage:   "hello",
				Code:    "notification_unavailable",
				Message: "SMTP session initialization failed.",
				Effect:  EffectNone,
				Err:     err,
			}
		}
	} else {
		client, err = smtp.NewClient(rawConn, s.cfg.Host)
		if err != nil {
			_ = rawConn.Close()
			return EmailResult{}, &DeliveryError{
				Stage:   "hello",
				Code:    "notification_unavailable",
				Message: "SMTP session initialization failed.",
				Effect:  EffectNone,
				Err:     err,
			}
		}
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			_ = client.Close()
			return EmailResult{}, &DeliveryError{
				Stage:   "starttls",
				Code:    "notification_unavailable",
				Message: "SMTP server does not support STARTTLS.",
				Effect:  EffectNone,
			}
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return EmailResult{}, &DeliveryError{
				Stage:   "starttls",
				Code:    "notification_unavailable",
				Message: "SMTP STARTTLS negotiation failed.",
				Effect:  EffectNone,
				Err:     err,
			}
		}
	}
	defer client.Close()

	if err := s.authenticate(client); err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "auth",
			Code:    "notification_unavailable",
			Message: "SMTP authentication failed.",
			Effect:  EffectNone,
			Err:     err,
		}
	}

	if err := client.Mail(s.cfg.Email); err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "mail_from",
			Code:    "notification_unavailable",
			Message: "SMTP rejected sender address.",
			Effect:  EffectNone,
			Err:     err,
		}
	}
	if err := client.Rcpt(msg.To); err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "rcpt_to",
			Code:    "delivery_failed",
			Message: "SMTP rejected recipient address.",
			Effect:  EffectNone,
			Err:     err,
		}
	}

	messageID, payload, err := BuildMIMEMessage(s.cfg.Email, msg, time.Now().UTC())
	if err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "build_mime",
			Code:    "invalid_request",
			Message: "Failed to build email payload.",
			Effect:  EffectNone,
			Err:     err,
		}
	}

	writer, err := client.Data()
	if err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "data_start",
			Code:    "notification_unavailable",
			Message: "SMTP server rejected DATA command.",
			Effect:  EffectNone,
			Err:     err,
		}
	}
	if _, err := writer.Write(payload); err != nil {
		_ = writer.Close()
		return EmailResult{}, &DeliveryError{
			Stage:   "data_write",
			Code:    "delivery_failed",
			Message: "SMTP delivery interrupted while sending message body.",
			Effect:  EffectUnknown,
			Err:     err,
		}
	}
	if err := writer.Close(); err != nil {
		return EmailResult{}, &DeliveryError{
			Stage:   "data_close",
			Code:    "delivery_failed",
			Message: "SMTP delivery failed during final confirmation.",
			Effect:  EffectUnknown,
			Err:     err,
		}
	}
	_ = client.Quit()
	return EmailResult{MessageID: messageID}, nil
}

func (s *SMTPSender) tlsConfig() *tls.Config {
	if s.cfg.TLSConfig != nil {
		cloned := s.cfg.TLSConfig.Clone()
		if cloned.ServerName == "" {
			cloned.ServerName = s.cfg.Host
		}
		if cloned.MinVersion == 0 {
			cloned.MinVersion = tls.VersionTLS12
		}
		return cloned
	}
	return &tls.Config{
		ServerName: s.cfg.Host,
		MinVersion: tls.VersionTLS12,
	}
}

func (s *SMTPSender) authenticate(client *smtp.Client) error {
	ok, mechs := client.Extension("AUTH")
	if !ok {
		return errors.New("smtp server does not advertise AUTH")
	}
	upper := " " + strings.ToUpper(mechs) + " "
	switch {
	case strings.Contains(upper, " PLAIN "):
		return client.Auth(smtp.PlainAuth("", s.cfg.Email, s.cfg.Password, s.cfg.Host))
	case strings.Contains(upper, " LOGIN "):
		return client.Auth(&loginAuth{username: s.cfg.Email, password: s.cfg.Password})
	default:
		return client.Auth(smtp.PlainAuth("", s.cfg.Email, s.cfg.Password, s.cfg.Host))
	}
}

type loginAuth struct {
	username string
	password string
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "username"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "password"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("unexpected LOGIN challenge: %q", prompt)
	}
}

func validateEmailMessage(msg EmailMessage) error {
	if strings.TrimSpace(msg.To) == "" || strings.ContainsAny(msg.To, "\r\n\x00") {
		return &DeliveryError{Stage: "validate", Code: "invalid_request", Message: "Invalid recipient address.", Effect: EffectNone}
	}
	if strings.TrimSpace(msg.Subject) == "" || len(msg.Subject) > MaxSubjectBytes || !utf8.ValidString(msg.Subject) || strings.ContainsAny(msg.Subject, "\r\n\x00") {
		return &DeliveryError{Stage: "validate", Code: "invalid_request", Message: "Invalid email subject.", Effect: EffectNone}
	}
	if strings.TrimSpace(msg.Body) == "" || len(msg.Body) > MaxBodyBytes || !utf8.ValidString(msg.Body) || strings.ContainsRune(msg.Body, 0) {
		return &DeliveryError{Stage: "validate", Code: "invalid_request", Message: "Invalid email body.", Effect: EffectNone}
	}
	format := msg.Format
	if format == "" {
		format = FormatText
	}
	if format != FormatText && format != FormatMarkdown {
		return &DeliveryError{Stage: "validate", Code: "invalid_request", Message: "Unsupported email format.", Effect: EffectNone}
	}
	return nil
}

// BuildMIMEMessage constructs an RFC 5322 / MIME UTF-8 email payload with fixed
// headers and RFC 2047 encoded Subject.
func BuildMIMEMessage(from string, msg EmailMessage, now time.Time) (string, []byte, error) {
	if strings.ContainsAny(from, "\r\n\x00") || strings.ContainsAny(msg.To, "\r\n\x00") || strings.ContainsAny(msg.Subject, "\r\n\x00") {
		return "", nil, errors.New("header injection rejected")
	}
	_, domain, ok := strings.Cut(from, "@")
	if !ok || domain == "" {
		domain = "mass.local"
	}
	messageID := fmt.Sprintf("<%s@%s>", uuid.NewString(), domain)
	encodedSubject := mime.QEncoding.Encode("utf-8", msg.Subject)
	if strings.ContainsAny(encodedSubject, "\r\n") {
		encodedSubject = strings.ReplaceAll(strings.ReplaceAll(encodedSubject, "\r", ""), "\n", "")
	}

	format := msg.Format
	if format == "" {
		format = FormatText
	}

	var buf bytes.Buffer
	writeHeader := func(k, v string) {
		buf.WriteString(k)
		buf.WriteString(": ")
		buf.WriteString(v)
		buf.WriteString("\r\n")
	}
	writeHeader("From", from)
	writeHeader("To", msg.To)
	writeHeader("Subject", encodedSubject)
	writeHeader("Date", now.UTC().Format(time.RFC1123Z))
	writeHeader("Message-ID", messageID)
	writeHeader("MIME-Version", "1.0")

	if format == FormatMarkdown {
		var rnd [12]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", nil, err
		}
		boundary := "mass-alt-" + hex.EncodeToString(rnd[:])
		writeHeader("Content-Type", fmt.Sprintf(`multipart/alternative; boundary="%s"`, boundary))
		buf.WriteString("\r\n")

		buf.WriteString("--" + boundary + "\r\n")
		writeHeader("Content-Type", "text/plain; charset=UTF-8")
		writeHeader("Content-Transfer-Encoding", "base64")
		buf.WriteString("\r\n")
		writeBase64Body(&buf, []byte(msg.Body))

		buf.WriteString("--" + boundary + "\r\n")
		writeHeader("Content-Type", "text/html; charset=UTF-8")
		writeHeader("Content-Transfer-Encoding", "base64")
		buf.WriteString("\r\n")
		writeBase64Body(&buf, []byte(RenderSafeMarkdownHTML(msg.Body)))

		buf.WriteString("--" + boundary + "--\r\n")
	} else {
		writeHeader("Content-Type", "text/plain; charset=UTF-8")
		writeHeader("Content-Transfer-Encoding", "base64")
		buf.WriteString("\r\n")
		writeBase64Body(&buf, []byte(msg.Body))
	}
	return messageID, buf.Bytes(), nil
}

func writeBase64Body(buf *bytes.Buffer, raw []byte) {
	encoded := base64.StdEncoding.EncodeToString(raw)
	for len(encoded) > 76 {
		buf.WriteString(encoded[:76])
		buf.WriteString("\r\n")
		encoded = encoded[76:]
	}
	if len(encoded) > 0 {
		buf.WriteString(encoded)
		buf.WriteString("\r\n")
	}
}
