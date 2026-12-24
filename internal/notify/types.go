package notify

import (
	"context"
	"strings"
)

const (
	EffectNone    = "none"
	EffectUnknown = "unknown"

	FormatText     = "text"
	FormatMarkdown = "markdown"

	MaxSubjectBytes = 200
	MaxBodyBytes    = 64 << 10
)

type EmailMessage struct {
	To      string
	Subject string
	Body    string
	Format  string
}

type EmailResult struct {
	MessageID string
}

type EmailSender interface {
	Send(ctx context.Context, msg EmailMessage) (EmailResult, error)
}

type DeliveryError struct {
	Stage   string
	Code    string
	Message string
	Effect  string
	Err     error
}

func (e *DeliveryError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *DeliveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// MaskEmail masks the local part of an email address for logs and API responses.
func MaskEmail(email string) string {
	local, domain, ok := strings.Cut(strings.TrimSpace(email), "@")
	if !ok || domain == "" {
		return "***"
	}
	runes := []rune(local)
	switch len(runes) {
	case 0:
		return "***@" + domain
	case 1:
		return string(runes[0]) + "***@" + domain
	default:
		return string(runes[0]) + "***@" + domain
	}
}
