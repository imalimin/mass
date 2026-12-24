package httptransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/notify"
)

const (
	defaultFunctionInvokeTimeout = 20 * time.Second
	maxFunctionInvokeBodyBytes   = 128 << 10
	maxIdempotencyKeyBytes       = 128
	defaultMaxEmailsPerRun       = 3
	defaultMaxEmailsPerUserHour  = 20
	defaultIdempotencyTTL        = 24 * time.Hour
	maxTrackedLimiterKeys        = 4096
)

type InvokeError struct {
	HTTPStatus int
	Code       string
	Message    string
	Effect     string // optional: "none" | "unknown"
}

type FunctionHandler func(
	ctx context.Context,
	principal identity.BearerPrincipal,
	idempotencyKey string,
	args json.RawMessage,
) (any, *InvokeError)

type FunctionRegistry struct {
	mu       sync.RWMutex
	handlers map[string]FunctionHandler
}

func NewFunctionRegistry() *FunctionRegistry {
	return &FunctionRegistry{handlers: map[string]FunctionHandler{}}
}

func (r *FunctionRegistry) Register(name string, handler FunctionHandler) {
	if r == nil || strings.TrimSpace(name) == "" || handler == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handlers == nil {
		r.handlers = map[string]FunctionHandler{}
	}
	r.handlers[name] = handler
}

func (r *FunctionRegistry) Lookup(name string) (FunctionHandler, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[name]
	return h, ok
}

type FunctionsOptions struct {
	Registry      *FunctionRegistry
	DiagnosticLog *diagnostic.Store
	Audit         func(ctx context.Context, actor, space, action, target string) error
	Timeout       time.Duration
}

type functionInvokeSuccessEnvelope struct {
	OK        bool   `json:"ok"`
	RequestID string `json:"request_id"`
	Result    any    `json:"result"`
}

type functionInvokeErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Effect  string `json:"effect,omitempty"`
}

type functionInvokeErrorEnvelope struct {
	OK        bool                      `json:"ok"`
	RequestID string                    `json:"request_id"`
	Error     functionInvokeErrorDetail `json:"error"`
}

type diagnosticDetailProvider interface {
	diagnosticDetail() string
}

func writeFunctionError(w http.ResponseWriter, status int, code, message, effect string) {
	writeJSON(w, status, functionInvokeErrorEnvelope{
		OK:        false,
		RequestID: w.Header().Get("X-Request-ID"),
		Error: functionInvokeErrorDetail{
			Code:    code,
			Message: message,
			Effect:  effect,
		},
	})
}

func registerFunctions(mux *http.ServeMux, options IdentityOptions, logger *slog.Logger) {
	fnOpts := options.Functions
	if fnOpts == nil || fnOpts.Registry == nil {
		return
	}
	svc := options.Service
	timeout := fnOpts.Timeout
	if timeout <= 0 {
		timeout = defaultFunctionInvokeTimeout
	}

	mux.HandleFunc("POST /api/v1/functions/invoke", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)

		// Reject cookie-only requests and persistent OpenAPI tokens; only ephemeral MASS_RUN_TOKEN is allowed.
		bearer, hasAuth, authErr := parseBearerHeader(r)
		if !hasAuth || authErr != nil {
			writeFunctionError(w, http.StatusUnauthorized, "unauthenticated", "Please sign in", notify.EffectNone)
			return
		}
		principal, err := svc.AuthenticateRunToken(ctx, bearer)
		if err != nil {
			writeFunctionError(w, http.StatusUnauthorized, "unauthenticated", "Please sign in", notify.EffectNone)
			return
		}

		if media := strings.TrimSpace(r.Header.Get("Content-Type")); media != "" {
			if idx := strings.IndexByte(media, ';'); idx >= 0 {
				media = strings.TrimSpace(media[:idx])
			}
			if !strings.EqualFold(media, "application/json") {
				writeFunctionError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "JSON content type is required", notify.EffectNone)
				return
			}
		} else {
			writeFunctionError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "JSON content type is required", notify.EffectNone)
			return
		}

		idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if len(idempotencyKey) > maxIdempotencyKeyBytes || strings.ContainsAny(idempotencyKey, "\r\n\x00") || !utf8.ValidString(idempotencyKey) {
			writeFunctionError(w, http.StatusBadRequest, "invalid_request", "Invalid Idempotency-Key header", notify.EffectNone)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxFunctionInvokeBodyBytes)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var req struct {
			Function  string          `json:"function"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := dec.Decode(&req); err != nil {
			writeFunctionError(w, http.StatusBadRequest, "invalid_request", "Invalid request body", notify.EffectNone)
			return
		}
		var extra any
		if dec.Decode(&extra) != io.EOF {
			writeFunctionError(w, http.StatusBadRequest, "invalid_request", "Invalid request body", notify.EffectNone)
			return
		}

		fnName := strings.TrimSpace(req.Function)
		handler, ok := fnOpts.Registry.Lookup(fnName)
		if !ok {
			writeFunctionError(w, http.StatusNotFound, "function_not_found", "Function not found", notify.EffectNone)
			return
		}

		requestID := w.Header().Get("X-Request-ID")
		started := time.Now()
		result, invErr := handler(ctx, principal, idempotencyKey, req.Arguments)
		durationMS := time.Since(started).Milliseconds()

		writeDiag := func(level, event, msg string) {
			if fnOpts.DiagnosticLog != nil && principal.SpaceID != "" && principal.SessionID != "" && principal.RunID != "" {
				fnOpts.DiagnosticLog.Write(principal.SpaceID, principal.SessionID, principal.RunID, level, event, msg)
			}
		}

		if invErr != nil {
			status := invErr.HTTPStatus
			if status == 0 {
				status = http.StatusInternalServerError
			}
			msg := fmt.Sprintf("function=%s run_id=%s user_id=%s duration_ms=%d error_code=%s",
				fnName, principal.RunID, principal.User.ID, durationMS, invErr.Code)
			if invErr.Effect != "" {
				msg += " effect=" + invErr.Effect
			}
			if requestID != "" {
				msg += " request_id=" + requestID
			}
			writeDiag("warn", "function.failed", msg)
			writeFunctionError(w, status, invErr.Code, invErr.Message, invErr.Effect)
			return
		}

		msg := fmt.Sprintf("function=%s run_id=%s user_id=%s duration_ms=%d",
			fnName, principal.RunID, principal.User.ID, durationMS)
		if provider, ok := result.(diagnosticDetailProvider); ok {
			if detail := strings.TrimSpace(provider.diagnosticDetail()); detail != "" {
				msg += " " + detail
			}
		}
		if requestID != "" {
			msg += " request_id=" + requestID
		}
		writeDiag("info", "function.invoked", msg)

		if principal.SpaceID != "" && fnOpts.Audit != nil {
			auditCtx, auditCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if auditErr := fnOpts.Audit(auditCtx, principal.User.ID, principal.SpaceID, "function."+fnName, principal.RunID); auditErr != nil && logger != nil {
				logger.Warn("function audit log failed",
					"function", fnName,
					"run_id", principal.RunID,
					"space_id", principal.SpaceID,
					"user_id", principal.User.ID,
					"request_id", requestID,
					"error", auditErr.Error(),
				)
			}
			auditCancel()
		}

		writeJSON(w, http.StatusOK, functionInvokeSuccessEnvelope{
			OK:        true,
			RequestID: requestID,
			Result:    result,
		})
	})
}

type EmailNotifyConfig struct {
	Enabled        bool
	Users          *identity.Service
	Sender         notify.EmailSender
	MaxPerRun      int
	MaxPerUserHour int
	IdempotencyTTL time.Duration
	Now            func() time.Time
}

type EmailNotifyResult struct {
	Channel   string `json:"channel"`
	ToMasked  string `json:"to_masked"`
	MessageID string `json:"message_id"`
}

func (r EmailNotifyResult) diagnosticDetail() string {
	return "to_masked=" + r.ToMasked
}

type idempotencyState int

const (
	idemInFlight idempotencyState = iota + 1
	idemSucceeded
	idemUnknown
)

type emailIdempotencyEntry struct {
	argsHash  [32]byte
	state     idempotencyState
	result    EmailNotifyResult
	updatedAt time.Time
}

type emailRunQuotaEntry struct {
	count     int
	updatedAt time.Time
}

func NewEmailNotifyHandler(cfg EmailNotifyConfig) FunctionHandler {
	maxPerRun := cfg.MaxPerRun
	if maxPerRun <= 0 {
		maxPerRun = defaultMaxEmailsPerRun
	}
	maxPerUserHour := cfg.MaxPerUserHour
	if maxPerUserHour <= 0 {
		maxPerUserHour = defaultMaxEmailsPerUserHour
	}
	idemTTL := cfg.IdempotencyTTL
	if idemTTL <= 0 {
		idemTTL = defaultIdempotencyTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var (
		mu          sync.Mutex
		idempotency = map[string]*emailIdempotencyEntry{}
		runQuotas   = map[string]*emailRunQuotaEntry{}
		userWindows = map[string][]time.Time{}
	)

	pruneLocked := func(now time.Time) {
		for k, entry := range idempotency {
			if entry.state != idemInFlight && now.Sub(entry.updatedAt) > idemTTL {
				delete(idempotency, k)
			}
		}
		for k, q := range runQuotas {
			if now.Sub(q.updatedAt) > idemTTL {
				delete(runQuotas, k)
			}
		}
		cutoff := now.Add(-time.Hour)
		for uid, times := range userWindows {
			kept := times[:0]
			for _, ts := range times {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(userWindows, uid)
			} else {
				userWindows[uid] = kept
			}
		}
	}

	return func(ctx context.Context, principal identity.BearerPrincipal, idempotencyKey string, rawArgs json.RawMessage) (any, *InvokeError) {
		if principal.Eval {
			return nil, &InvokeError{
				HTTPStatus: http.StatusForbidden,
				Code:       "notification_disabled_in_eval",
				Message:    "Email notifications are disabled during evaluation runs.",
				Effect:     notify.EffectNone,
			}
		}
		if !cfg.Enabled || cfg.Sender == nil {
			return nil, &InvokeError{
				HTTPStatus: http.StatusServiceUnavailable,
				Code:       "notification_unavailable",
				Message:    "Email notification service is not enabled.",
				Effect:     notify.EffectNone,
			}
		}

		if len(bytes.TrimSpace(rawArgs)) == 0 {
			return nil, &InvokeError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "Missing arguments for notify.email.",
				Effect:     notify.EffectNone,
			}
		}
		var args struct {
			Subject string `json:"subject"`
			Body    string `json:"body"`
			Format  string `json:"format"`
		}
		dec := json.NewDecoder(bytes.NewReader(rawArgs))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&args); err != nil {
			return nil, &InvokeError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "Invalid arguments for notify.email.",
				Effect:     notify.EffectNone,
			}
		}
		var extra any
		if dec.Decode(&extra) != io.EOF {
			return nil, &InvokeError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "Invalid arguments for notify.email.",
				Effect:     notify.EffectNone,
			}
		}

		args.Subject = strings.TrimSpace(args.Subject)
		if args.Format == "" {
			args.Format = notify.FormatText
		}
		if args.Subject == "" || len(args.Subject) > notify.MaxSubjectBytes || !utf8.ValidString(args.Subject) || strings.ContainsAny(args.Subject, "\r\n\x00") {
			return nil, &InvokeError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "Subject must be 1..200 UTF-8 bytes without CR/LF characters.",
				Effect:     notify.EffectNone,
			}
		}
		if strings.TrimSpace(args.Body) == "" || len(args.Body) > notify.MaxBodyBytes || !utf8.ValidString(args.Body) || strings.ContainsRune(args.Body, 0) {
			return nil, &InvokeError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "Body must be 1..65536 UTF-8 bytes.",
				Effect:     notify.EffectNone,
			}
		}
		if args.Format != notify.FormatText && args.Format != notify.FormatMarkdown {
			return nil, &InvokeError{
				HTTPStatus: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "Format must be 'text' or 'markdown'.",
				Effect:     notify.EffectNone,
			}
		}

		if cfg.Users == nil {
			return nil, &InvokeError{
				HTTPStatus: http.StatusServiceUnavailable,
				Code:       "notification_unavailable",
				Message:    "User profile service is unavailable.",
				Effect:     notify.EffectNone,
			}
		}
		user, err := cfg.Users.UserByID(ctx, principal.User.ID)
		if err != nil {
			if errors.Is(err, identity.ErrNotFound) {
				return nil, &InvokeError{
					HTTPStatus: http.StatusUnprocessableEntity,
					Code:       "user_email_not_configured",
					Message:    "No email address is configured in user profile settings.",
					Effect:     notify.EffectNone,
				}
			}
			return nil, &InvokeError{
				HTTPStatus: http.StatusServiceUnavailable,
				Code:       "notification_unavailable",
				Message:    "Unable to read user profile.",
				Effect:     notify.EffectNone,
			}
		}
		recipient := strings.TrimSpace(user.Email)
		if recipient == "" {
			return nil, &InvokeError{
				HTTPStatus: http.StatusUnprocessableEntity,
				Code:       "user_email_not_configured",
				Message:    "No email address is configured in user profile settings.",
				Effect:     notify.EffectNone,
			}
		}

		now := nowFn().UTC()
		argsDigest := sha256.Sum256([]byte(args.Subject + "\x00" + args.Format + "\x00" + args.Body))
		idemCacheKey := ""
		if idempotencyKey != "" {
			idemCacheKey = principal.RunID + "\x00" + idempotencyKey
		}

		mu.Lock()
		pruneLocked(now)
		if idemCacheKey != "" {
			if existing, ok := idempotency[idemCacheKey]; ok {
				switch existing.state {
				case idemInFlight:
					mu.Unlock()
					return nil, &InvokeError{
						HTTPStatus: http.StatusConflict,
						Code:       "idempotency_in_progress",
						Message:    "A notification request with the same Idempotency-Key is already in progress.",
						Effect:     notify.EffectUnknown,
					}
				case idemSucceeded:
					if existing.argsHash != argsDigest {
						mu.Unlock()
						return nil, &InvokeError{
							HTTPStatus: http.StatusConflict,
							Code:       "idempotency_conflict",
							Message:    "Idempotency-Key was already used with different arguments.",
							Effect:     notify.EffectNone,
						}
					}
					res := existing.result
					mu.Unlock()
					return res, nil
				case idemUnknown:
					mu.Unlock()
					return nil, &InvokeError{
						HTTPStatus: http.StatusBadGateway,
						Code:       "delivery_failed",
						Message:    "Previous delivery attempt for this Idempotency-Key had unknown outcome; do not retry with the same key.",
						Effect:     notify.EffectUnknown,
					}
				}
			}
		}

		runKey := principal.RunID
		if runKey == "" {
			runKey = principal.TokenID
		}
		if q := runQuotas[runKey]; q != nil && q.count >= maxPerRun {
			mu.Unlock()
			return nil, &InvokeError{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limited",
				Message:    fmt.Sprintf("Notification limit exceeded (max %d per run).", maxPerRun),
				Effect:     notify.EffectNone,
			}
		}
		if len(userWindows[principal.User.ID]) >= maxPerUserHour {
			mu.Unlock()
			return nil, &InvokeError{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limited",
				Message:    fmt.Sprintf("Notification limit exceeded (max %d per user per hour).", maxPerUserHour),
				Effect:     notify.EffectNone,
			}
		}

		// Reserve in-flight idempotency slot before network I/O so concurrent
		// duplicates cannot double-send.
		if idemCacheKey != "" {
			if len(idempotency) >= maxTrackedLimiterKeys {
				for k, v := range idempotency {
					if v.state != idemInFlight {
						delete(idempotency, k)
						break
					}
				}
			}
			idempotency[idemCacheKey] = &emailIdempotencyEntry{
				argsHash:  argsDigest,
				state:     idemInFlight,
				updatedAt: now,
			}
		}
		mu.Unlock()

		sent, sendErr := cfg.Sender.Send(ctx, notify.EmailMessage{
			To:      recipient,
			Subject: args.Subject,
			Body:    args.Body,
			Format:  args.Format,
		})

		finishTime := nowFn().UTC()
		if sendErr != nil {
			var dErr *notify.DeliveryError
			status := http.StatusBadGateway
			code := "delivery_failed"
			message := "Failed to deliver email notification."
			effect := notify.EffectUnknown
			if errors.As(sendErr, &dErr) {
				if dErr.Code != "" {
					code = dErr.Code
				}
				if dErr.Message != "" {
					message = dErr.Message
				}
				if dErr.Effect != "" {
					effect = dErr.Effect
				}
				switch code {
				case "notification_unavailable":
					status = http.StatusServiceUnavailable
				case "invalid_request":
					status = http.StatusBadRequest
				default:
					status = http.StatusBadGateway
				}
			}

			mu.Lock()
			if idemCacheKey != "" {
				if effect == notify.EffectNone {
					delete(idempotency, idemCacheKey)
				} else if entry := idempotency[idemCacheKey]; entry != nil {
					entry.state = idemUnknown
					entry.updatedAt = finishTime
				}
			}
			mu.Unlock()

			return nil, &InvokeError{
				HTTPStatus: status,
				Code:       code,
				Message:    message,
				Effect:     effect,
			}
		}

		result := EmailNotifyResult{
			Channel:   "email",
			ToMasked:  notify.MaskEmail(recipient),
			MessageID: sent.MessageID,
		}

		mu.Lock()
		pruneLocked(finishTime)
		if q := runQuotas[runKey]; q != nil {
			q.count++
			q.updatedAt = finishTime
		} else {
			if len(runQuotas) >= maxTrackedLimiterKeys {
				for k := range runQuotas {
					delete(runQuotas, k)
					break
				}
			}
			runQuotas[runKey] = &emailRunQuotaEntry{count: 1, updatedAt: finishTime}
		}
		if _, ok := userWindows[principal.User.ID]; !ok && len(userWindows) >= maxTrackedLimiterKeys {
			for k := range userWindows {
				delete(userWindows, k)
				break
			}
		}
		userWindows[principal.User.ID] = append(userWindows[principal.User.ID], finishTime)
		if idemCacheKey != "" {
			if entry := idempotency[idemCacheKey]; entry != nil {
				entry.state = idemSucceeded
				entry.result = result
				entry.updatedAt = finishTime
			}
		}
		mu.Unlock()

		return result, nil
	}
}
