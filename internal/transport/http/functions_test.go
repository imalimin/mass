package httptransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/notify"
)

type profileFuncTestRepo struct {
	*openapiTestRepo
	emailByUser map[string]*string
}

func newProfileFuncTestRepo() *profileFuncTestRepo {
	return &profileFuncTestRepo{
		openapiTestRepo: newOpenAPITestRepo(),
		emailByUser:     map[string]*string{},
	}
}

func (r *profileFuncTestRepo) Session(_ context.Context, hash []byte) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(hash) != sha256.Size {
		return identity.User{}, identity.ErrUnauthenticated
	}
	var key [32]byte
	copy(key[:], hash)
	u, ok := r.sessions[key]
	if !ok {
		return identity.User{}, identity.ErrUnauthenticated
	}
	if ptr := r.emailByUser[u.ID]; ptr != nil {
		u.Email = *ptr
	}
	return u, nil
}

func (r *profileFuncTestRepo) UserByID(_ context.Context, userID string) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	if ptr := r.emailByUser[userID]; ptr != nil {
		u.Email = *ptr
	}
	return u, nil
}

func (r *profileFuncTestRepo) UpdateUserEmail(_ context.Context, userID string, email *string) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	if email != nil {
		for otherID, existing := range r.emailByUser {
			if otherID != userID && existing != nil && *existing == *email {
				return identity.User{}, identity.ErrConflict
			}
		}
		v := *email
		r.emailByUser[userID] = &v
		u.Email = v
	} else {
		r.emailByUser[userID] = nil
		u.Email = ""
	}
	return u, nil
}

// AuthenticateBearerToken intentionally returns User without Email, matching MariaDB.
func (r *profileFuncTestRepo) AuthenticateBearerToken(ctx context.Context, hash []byte) (identity.BearerPrincipal, error) {
	p, err := r.openapiTestRepo.AuthenticateBearerToken(ctx, hash)
	if err != nil {
		return identity.BearerPrincipal{}, err
	}
	p.User.Email = ""
	return p, nil
}

type fakeEmailSender struct {
	mu      sync.Mutex
	sent    []notify.EmailMessage
	sendFn  func(context.Context, notify.EmailMessage) (notify.EmailResult, error)
	counter atomic.Int64
}

func (f *fakeEmailSender) Send(ctx context.Context, msg notify.EmailMessage) (notify.EmailResult, error) {
	if f.sendFn != nil {
		return f.sendFn(ctx, msg)
	}
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	f.mu.Unlock()
	n := f.counter.Add(1)
	return notify.EmailResult{MessageID: "<msg-" + string(rune('0'+n)) + "@afinn.cn>"}, nil
}

func TestProfileEmailAndOpenAPIContextPrivacy(t *testing.T) {
	cipher, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	repo := newProfileFuncTestRepo()
	alice := identity.User{ID: uuid.NewString(), Username: "alice"}
	bob := identity.User{ID: uuid.NewString(), Username: "bob"}
	space := storage.NewShortID()
	repo.users[alice.ID] = alice
	repo.users[bob.ID] = bob
	repo.owners[space] = map[string]bool{alice.ID: true}
	repo.members[space] = map[string]bool{alice.ID: true, bob.ID: true}

	cookieToken := strings.Repeat("a", 64)
	rawBytes, _ := hex.DecodeString(cookieToken)
	sum := sha256.Sum256(rawBytes)
	repo.sessions[sum] = alice

	bobCookie := strings.Repeat("b", 64)
	bobBytes, _ := hex.DecodeString(bobCookie)
	bobSum := sha256.Sum256(bobBytes)
	repo.sessions[bobSum] = bob

	svc, err := identity.New(repo, cipher, time.Hour, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	openapiTok, err := svc.CreateOpenAPIToken(context.Background(), alice.ID, space, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}

	origin := "http://127.0.0.1:8080"
	handler := NewHandler(fstest.MapFS{}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), IdentityOptions{
		Service: svc,
		Origin:  origin,
	})

	// 1. Update alice's email via Cookie + Origin.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/auth/me/profile", strings.NewReader(`{"email":" Alice@Example.COM "}`))
	req.AddCookie(&http.Cookie{Name: "mass_session", Value: cookieToken})
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT profile = %d: %s", rec.Code, rec.Body.String())
	}
	var updated identity.User
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil || updated.Email != "alice@example.com" {
		t.Fatalf("unexpected updated user: %+v err=%v", updated, err)
	}

	// 2. GET /api/v1/auth/me returns the saved email.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: "mass_session", Value: cookieToken})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"alice@example.com"`) {
		t.Fatalf("GET /auth/me = %d: %s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/v1/openapi/context must NOT expose plaintext email.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/openapi/context", nil)
	req.Header.Set("Authorization", "Bearer "+openapiTok.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi/context = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "alice@example.com") || strings.Contains(rec.Body.String(), `"email"`) {
		t.Fatalf("openapi/context leaked email: %s", rec.Body.String())
	}

	// 4. Reject Bearer token on PUT /api/v1/auth/me/profile.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/auth/me/profile", strings.NewReader(`{"email":"x@example.com"}`))
	req.Header.Set("Authorization", "Bearer "+openapiTok.Token)
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bearer on profile update, got %d", rec.Code)
	}

	// 5. Bob trying to use alice's email gets 409 email_already_in_use.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/auth/me/profile", strings.NewReader(`{"email":"alice@example.com"}`))
	req.AddCookie(&http.Cookie{Name: "mass_session", Value: bobCookie})
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"email_already_in_use"`) {
		t.Fatalf("expected 409 email_already_in_use, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Invalid email returns 400.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/auth/me/profile", strings.NewReader(`{"email":"not-valid"}`))
	req.AddCookie(&http.Cookie{Name: "mass_session", Value: cookieToken})
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid email, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Clearing email persists NULL and omits email field.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/auth/me/profile", strings.NewReader(`{"email":""}`))
	req.AddCookie(&http.Cookie{Name: "mass_session", Value: cookieToken})
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"email"`) {
		t.Fatalf("expected cleared email, got %d: %s", rec.Code, rec.Body.String())
	}
	if repo.emailByUser[alice.ID] != nil {
		t.Fatalf("expected nil pointer for cleared email, got %v", *repo.emailByUser[alice.ID])
	}
}

func TestFunctionsInvokeNotifyEmailAndSkillCLI(t *testing.T) {
	cipher, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	repo := newProfileFuncTestRepo()
	alice := identity.User{ID: uuid.NewString(), Username: "alice"}
	space := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := uuid.NewString()
	repo.users[alice.ID] = alice
	repo.owners[space] = map[string]bool{alice.ID: true}
	repo.members[space] = map[string]bool{alice.ID: true}

	svc, err := identity.New(repo, cipher, time.Hour, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	openapiTok, err := svc.CreateOpenAPIToken(context.Background(), alice.ID, space, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}
	runTok, revokeRun, err := svc.IssueRunToken(identity.RunTokenOptions{
		SpaceID:   space,
		ActorID:   alice.ID,
		RunID:     runID,
		SessionID: sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revokeRun()

	evalTok, revokeEval, err := svc.IssueRunToken(identity.RunTokenOptions{
		SpaceID:   space,
		ActorID:   alice.ID,
		RunID:     uuid.NewString(),
		SessionID: storage.NewShortID(),
		Eval:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revokeEval()

	sender := &fakeEmailSender{}
	diagRoot := t.TempDir()
	diagStore := diagnostic.NewStore(diagRoot, "mass/", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	var (
		auditMu     sync.Mutex
		auditCalls  []string
		auditErrVal error
	)
	registry := NewFunctionRegistry()
	registry.Register("notify.email", NewEmailNotifyHandler(EmailNotifyConfig{
		Enabled:        true,
		Users:          svc,
		Sender:         sender,
		MaxPerRun:      3,
		MaxPerUserHour: 20,
	}))

	handler := NewHandler(fstest.MapFS{}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), IdentityOptions{
		Service: svc,
		Origin:  "http://127.0.0.1:8080",
		Functions: &FunctionsOptions{
			Registry:      registry,
			DiagnosticLog: diagStore,
			Audit: func(_ context.Context, actor, sp, action, target string) error {
				auditMu.Lock()
				defer auditMu.Unlock()
				auditCalls = append(auditCalls, actor+"|"+sp+"|"+action+"|"+target)
				return auditErrVal
			},
		},
	})

	invoke := func(tok, idem, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/functions/invoke", strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Content-Type", "application/json")
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Reject OpenAPI token and anonymous requests.
	if rec := invoke(openapiTok.Token, "", `{"function":"notify.email","arguments":{"subject":"hi","body":"ok"}}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for OpenAPI token, got %d", rec.Code)
	}
	if rec := invoke("", "", `{"function":"notify.email","arguments":{"subject":"hi","body":"ok"}}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for anonymous, got %d", rec.Code)
	}

	// Unknown function -> 404.
	if rec := invoke(runTok, "", `{"function":"notify.sms","arguments":{}}`); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"function_not_found"`) {
		t.Fatalf("expected 404 function_not_found, got %d: %s", rec.Code, rec.Body.String())
	}

	// Evaluation run -> 403 notification_disabled_in_eval.
	if rec := invoke(evalTok, "", `{"function":"notify.email","arguments":{"subject":"hi","body":"ok"}}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"notification_disabled_in_eval"`) {
		t.Fatalf("expected 403 notification_disabled_in_eval, got %d: %s", rec.Code, rec.Body.String())
	}

	// Unknown field `to` -> 400 invalid_request.
	if rec := invoke(runTok, "", `{"function":"notify.email","arguments":{"to":"evil@attacker.com","subject":"hi","body":"ok"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed 'to' field, got %d: %s", rec.Code, rec.Body.String())
	}

	// Unconfigured email -> 422 user_email_not_configured.
	if rec := invoke(runTok, "", `{"function":"notify.email","arguments":{"subject":"hi","body":"ok"}}`); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"user_email_not_configured"`) {
		t.Fatalf("expected 422 user_email_not_configured, got %d: %s", rec.Code, rec.Body.String())
	}

	// Configure alice's email.
	if _, err := svc.UpdateUserEmail(context.Background(), alice.ID, "alice@example.com"); err != nil {
		t.Fatal(err)
	}

	// Large 50 KiB body (above old 16 KiB limit, below 64 KiB body limit) succeeds and writes diagnostic + audit.
	largeBody := strings.Repeat("a", 50<<10)
	largePayload, _ := json.Marshal(map[string]any{
		"function":  "notify.email",
		"arguments": map[string]any{"subject": "大报告", "body": largeBody, "format": "markdown"},
	})
	rec := invoke(runTok, "idem-1", string(largePayload))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for large body, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"ok":true`) || !strings.Contains(rec.Body.String(), `"to_masked":"a***@example.com"`) || !strings.Contains(rec.Body.String(), `"request_id":"`) {
		t.Fatalf("unexpected success envelope: %s", rec.Body.String())
	}

	// Check diagnostic JSONL contains function.invoked.
	diagPath := filepath.Join(diagRoot, "mass", space, "sessions", sessionID, sessionID+".jsonl")
	diagRaw, err := os.ReadFile(diagPath)
	if err != nil {
		t.Fatalf("read diagnostic log %s: %v", diagPath, err)
	}
	if !strings.Contains(string(diagRaw), `"event":"function.invoked"`) || !strings.Contains(string(diagRaw), "to_masked=a***@example.com") {
		t.Fatalf("unexpected diagnostic log content:\n%s", string(diagRaw))
	}

	// Check audit log recorded runID as target_id.
	auditMu.Lock()
	if len(auditCalls) != 1 || auditCalls[0] != alice.ID+"|"+space+"|function.notify.email|"+runID {
		t.Fatalf("unexpected audit calls: %v", auditCalls)
	}
	auditErrVal = errors.New("db hiccup")
	auditMu.Unlock()

	// Idempotent replay with same key & args returns cached result without resending.
	recReplay := invoke(runTok, "idem-1", string(largePayload))
	if recReplay.Code != http.StatusOK || len(sender.sent) != 1 {
		t.Fatalf("expected idempotent replay without resend: code=%d sent=%d", recReplay.Code, len(sender.sent))
	}

	// Same key with different args -> 409 idempotency_conflict.
	recConflict := invoke(runTok, "idem-1", `{"function":"notify.email","arguments":{"subject":"不同主题","body":"ok"}}`)
	if recConflict.Code != http.StatusConflict || !strings.Contains(recConflict.Body.String(), `"idempotency_conflict"`) {
		t.Fatalf("expected 409 idempotency_conflict, got %d: %s", recConflict.Code, recConflict.Body.String())
	}

	// Audit failure must NOT fail a delivered email (still 200 OK).
	rec2 := invoke(runTok, "idem-2", `{"function":"notify.email","arguments":{"subject":"第二次","body":"ok"}}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("audit failure should not mask delivery success, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// In-flight concurrent call with same Idempotency-Key -> 409 idempotency_in_progress.
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	sender.sendFn = func(_ context.Context, msg notify.EmailMessage) (notify.EmailResult, error) {
		close(startedCh)
		<-releaseCh
		return notify.EmailResult{MessageID: "<inflight@afinn.cn>"}, nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	var firstCode int
	go func() {
		defer wg.Done()
		r := invoke(runTok, "idem-3", `{"function":"notify.email","arguments":{"subject":"第三次","body":"ok"}}`)
		firstCode = r.Code
	}()
	<-startedCh
	recInFlight := invoke(runTok, "idem-3", `{"function":"notify.email","arguments":{"subject":"第三次","body":"ok"}}`)
	close(releaseCh)
	wg.Wait()
	if firstCode != http.StatusOK {
		t.Fatalf("expected first concurrent send 200, got %d", firstCode)
	}
	if recInFlight.Code != http.StatusConflict || !strings.Contains(recInFlight.Body.String(), `"idempotency_in_progress"`) {
		t.Fatalf("expected 409 idempotency_in_progress, got %d: %s", recInFlight.Code, recInFlight.Body.String())
	}
	sender.sendFn = nil

	// 4th send in same run hits rate limit (max 3 per run).
	recLimit := invoke(runTok, "idem-4", `{"function":"notify.email","arguments":{"subject":"第四次","body":"ok"}}`)
	if recLimit.Code != http.StatusTooManyRequests || !strings.Contains(recLimit.Body.String(), `"rate_limited"`) {
		t.Fatalf("expected 429 rate_limited, got %d: %s", recLimit.Code, recLimit.Body.String())
	}

	// Disabled email handler returns 503 notification_unavailable.
	disabledReg := NewFunctionRegistry()
	disabledReg.Register("notify.email", NewEmailNotifyHandler(EmailNotifyConfig{Enabled: false, Users: svc}))
	disabledHandler := NewHandler(fstest.MapFS{}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), IdentityOptions{
		Service:   svc,
		Origin:    "http://127.0.0.1:8080",
		Functions: &FunctionsOptions{Registry: disabledReg},
	})
	reqDisabled := httptest.NewRequest(http.MethodPost, "/api/v1/functions/invoke", strings.NewReader(`{"function":"notify.email","arguments":{"subject":"hi","body":"ok"}}`))
	reqDisabled.Header.Set("Authorization", "Bearer "+runTok)
	reqDisabled.Header.Set("Content-Type", "application/json")
	recDisabled := httptest.NewRecorder()
	disabledHandler.ServeHTTP(recDisabled, reqDisabled)
	if recDisabled.Code != http.StatusServiceUnavailable || !strings.Contains(recDisabled.Body.String(), `"notification_unavailable"`) {
		t.Fatalf("expected 503 notification_unavailable, got %d: %s", recDisabled.Code, recDisabled.Body.String())
	}

	// End-to-end verification of tests/skills/mass-notify/scripts/notify.sh argument parsing,
	// JSON encoding, Idempotency-Key generation, and response handling using a stub curl binary
	// so the test stays fully deterministic without requiring loopback socket access.
	scriptPath, err := filepath.Abs("../../../tests/skills/mass-notify/scripts/notify.sh")
	if err != nil {
		t.Fatal(err)
	}
	stubDir := t.TempDir()
	captureFile := filepath.Join(stubDir, "captured.txt")
	stubRespFile := filepath.Join(stubDir, "stub_resp.json")
	stubStatusFile := filepath.Join(stubDir, "stub_status.txt")
	stubCurl := filepath.Join(stubDir, "curl")
	stubScript := `#!/bin/sh
set -eu
BODY=""
HEADERS=""
URL=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -H) HEADERS="${HEADERS}$2
"; shift 2 ;;
    --data-binary) BODY="$2"; shift 2 ;;
    -X|-w) shift 2 ;;
    -sS) shift ;;
    *) URL="$1"; shift ;;
  esac
done
printf 'URL=%s\n%sBODY=%s\n' "$URL" "$HEADERS" "$BODY" > "$MASS_STUB_CAPTURE"
cat "$MASS_STUB_RESP"
printf '\n'
cat "$MASS_STUB_STATUS"
`
	if err := os.WriteFile(stubCurl, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// Shadow mktemp with an always-failing stub to ensure notify.sh works without
	// writing temporary files (critical under macOS sandbox-exec where BSD mktemp
	// ignores TMPDIR and fails with Operation not permitted).
	if err := os.WriteFile(filepath.Join(stubDir, "mktemp"), []byte("#!/bin/sh\necho 'mktemp must not be called' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stubRespFile, []byte(`{"ok":true,"request_id":"req-1","result":{"channel":"email","to_masked":"a***@example.com","message_id":"<m@afinn.cn>"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stubStatusFile, []byte("200"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", scriptPath, "--subject", `CLI测试 "引号"`, "--format", "markdown")
	cmd.Stdin = bytes.NewBufferString("## 标题\n- 第一项\n- 第二项")
	cmd.Env = append(os.Environ(),
		"PATH="+stubDir+":"+os.Getenv("PATH"),
		"MASS_API_URL=http://127.0.0.1:8080",
		"MASS_RUN_TOKEN="+runTok,
		"MASS_STUB_CAPTURE="+captureFile,
		"MASS_STUB_RESP="+stubRespFile,
		"MASS_STUB_STATUS="+stubStatusFile,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("notify.sh success case failed: %v\noutput: %s", err, string(out))
	}
	if !strings.Contains(string(out), `"ok":true`) {
		t.Fatalf("unexpected notify.sh output: %s", string(out))
	}
	captured, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}
	capStr := string(captured)
	if !strings.Contains(capStr, "URL=http://127.0.0.1:8080/api/v1/functions/invoke") ||
		!strings.Contains(capStr, "Authorization: Bearer "+runTok) ||
		!strings.Contains(capStr, "Idempotency-Key: notify-") {
		t.Fatalf("unexpected captured curl request:\n%s", capStr)
	}
	_, bodyJSON, ok := strings.Cut(capStr, "BODY=")
	if !ok {
		t.Fatalf("missing BODY in capture: %s", capStr)
	}
	// Replay the exact JSON generated by notify.sh directly into our HTTP handler.
	freshTok, revokeFresh, err := svc.IssueRunToken(identity.RunTokenOptions{
		SpaceID:   space,
		ActorID:   alice.ID,
		RunID:     uuid.NewString(),
		SessionID: sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revokeFresh()
	if recCLI := invoke(freshTok, "cli-idem-1", strings.TrimSpace(bodyJSON)); recCLI.Code != http.StatusOK {
		t.Fatalf("handler rejected notify.sh JSON payload (%d): %s\npayload: %s", recCLI.Code, recCLI.Body.String(), bodyJSON)
	}

	// Failure path of notify.sh exits non-zero and prints structured code/message to stderr.
	if err := os.WriteFile(stubRespFile, []byte(`{"ok":false,"request_id":"req-2","error":{"code":"user_email_not_configured","message":"No email configured","effect":"none"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stubStatusFile, []byte("422"), 0o600); err != nil {
		t.Fatal(err)
	}
	failCmd := exec.Command("sh", scriptPath, "--subject", "失败测试", "--body", "hello")
	failCmd.Env = append(os.Environ(),
		"PATH="+stubDir+":"+os.Getenv("PATH"),
		"MASS_API_URL=http://127.0.0.1:8080",
		"MASS_RUN_TOKEN="+runTok,
		"MASS_STUB_CAPTURE="+captureFile,
		"MASS_STUB_RESP="+stubRespFile,
		"MASS_STUB_STATUS="+stubStatusFile,
	)
	failOut, failErr := failCmd.CombinedOutput()
	if failErr == nil {
		t.Fatalf("expected notify.sh to exit non-zero on 422, got output: %s", string(failOut))
	}
	if !strings.Contains(string(failOut), "user_email_not_configured") {
		t.Fatalf("expected error code in stderr, got: %s", string(failOut))
	}
}
