package httptransport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/transport/agui"
)

type RuntimeRepository interface {
	RuntimePlan(context.Context, string, string, string) (run.Plan, error)
	BeginWorkspaceMaintenance(context.Context, string, string, string) error
	EndWorkspaceMaintenance(context.Context, string, string, string) error
	RuntimeLastRun(context.Context, string, string, string) (run.View, error)
	RuntimeMessagesBefore(context.Context, string, string, string, int64, int) ([]run.MessageView, error)
	sessionapp.Repository
	RuntimeRuns(context.Context, string, string, string, identity.Query) ([]run.View, error)
	RuntimeTrace(context.Context, string, string, string, int64, *int64, int) (journal.Page, error)
	RuntimeDiagnosticSpace(context.Context, string, string, string) (string, error)
	RuntimeSnapshots(context.Context, string, string, string) ([]storage.Snapshot, error)
	RuntimeCleanupPlan(context.Context, string, string, string) (run.CleanupPlan, error)
}
type RuntimeOptions struct {
	CreativityAgentID    string
	CreativityAgentSpace string
	DiagnosticLog        *diagnostic.Store
	Service              *sessionapp.Service
	Repo                 RuntimeRepository
	UI                   *agui.Projector
	Trace                *trace.Archive
	Workspaces           *resource.RunWorkspaces
	Snapshots            *resource.SnapshotStore
	Finisher             *resource.Finisher
	Cancel               func(string)
}

type remoteProgressReader interface {
	RemoteProgressCheckpoint(context.Context, string, string, string) (agui.Checkpoint, bool, error)
	IsRemoteActiveRun(context.Context, string, string, string) (bool, error)
}

type forceStaleCanceller interface {
	CancelRuntimeRunWithOptions(context.Context, string, string, string, bool) (run.View, error)
}

type turnMessagesReader interface {
	RuntimeMessagesBeforeTurns(context.Context, string, string, string, int64, int) ([]run.MessageView, bool, error)
}

type inlineContentReader interface {
	ReadInlineRaw(space, id string) ([]byte, bool)
}

type runResponse struct {
	run.View
	BaseSnapshotID    *string `json:"base_workspace_snapshot_id,omitempty"`
	SnapshotID        *string `json:"workspace_snapshot_id,omitempty"`
	SnapshotCommitted bool    `json:"workspace_snapshot_committed"`
}

type sessionResponse struct {
	run.Session
	SnapshotID *string `json:"latest_workspace_snapshot_id,omitempty"`
}

func (r *RuntimeOptions) runResponse(v run.View) any {
	if _, ok := r.Repo.(sessionDiagnostics); ok {
		return committedRunResponse(v)
	}
	return v
}

func committedRunResponse(v run.View) runResponse {
	response := runResponse{View: v, SnapshotCommitted: v.WorkspaceSnapshotID != "" && v.FinishedAt != nil}
	if response.SnapshotCommitted {
		response.SnapshotID = &v.WorkspaceSnapshotID
	}
	return response
}

func (r *RuntimeOptions) sessionResponse(v run.Session) any {
	if _, ok := r.Repo.(sessionDiagnostics); ok {
		return sessionResponse{Session: v}
	}
	return v
}

func publicSessionEvents(items []journal.Event) []journal.Event {
	result := make([]journal.Event, 0, len(items))
	for _, e := range items {
		switch e.Type {
		case "workspace.snapshot.created":
			e.Data = json.RawMessage(`{"workspace_snapshot_committed":true}`)
			e.Refs = []storage.Ref{}
		case "workspace.restored":
			var d journal.RestoreData
			_ = journal.Decode(e.Data, &d)
			e.Data, _ = json.Marshal(map[string]string{"reason": d.Reason})
		case "run.created":
			var data struct {
				Snapshot struct {
					run.Snapshot
					BaseID *string `json:"base_workspace_snapshot_id,omitempty"`
				} `json:"snapshot"`
			}
			if json.Unmarshal(e.Data, &data) == nil {
				data.Snapshot.BaseID = nil
				e.Data, _ = json.Marshal(data)
			}
		}
		result = append(result, e)
	}
	return result
}

type sessionWriteGuard interface {
	EnsureSessionWritable(ctx context.Context, actor, space, sessionID string) error
	EnsureRunCancellable(ctx context.Context, actor, space, runID string) error
	EnsureRunAnswerable(ctx context.Context, actor, space, runID string) error
}

func registerRuntime(mux *http.ServeMux, register func(string, bool, endpoint), registerBearerWithTimeout func(string, time.Duration, endpoint), options IdentityOptions, query func(*http.Request, identity.User) (identity.Query, int, string, error), token func(*http.Request) string, logger *slog.Logger) {
	runtime := options.Runtime
	if runtime == nil {
		return
	}
	svc := runtime.Service
	writeGuard, _ := runtime.Repo.(sessionWriteGuard)
	base := "/api/v1/spaces/{space_id}"
	const sessionReadTimeout = time.Minute
	const sessionDeleteTimeout = 3 * time.Minute
	registerBearer := func(pattern string, fn endpoint) {
		registerBearerWithTimeout(pattern, defaultBearerTimeout, fn)
	}
	registerCreativity(register, options, base)
	registerBearer("POST "+base+"/sessions/{session_id}/attachments", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureSessionWritable(r.Context(), u.ID, space, session); err != nil {
				return err
			}
		}
		var b struct {
			Name      string `json:"name"`
			MediaType string `json:"media_type"`
			Content   string `json:"content_base64"`
		}
		if err := decodeCatalog(w, r, &b, 32<<20); err != nil {
			return err
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(b.Content)
		if err != nil {
			return identity.ErrInvalid
		}
		a, err := svc.UploadAttachment(r.Context(), u.ID, space, session, b.Name, b.MediaType, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		writeJSON(w, 201, a)
		return nil
	})
	register("GET "+base+"/runs/{run_id}/plan", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		v, err := runtime.Repo.RuntimePlan(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("run_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	registerBearer("POST "+base+"/sessions", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var b sessionapp.CreateInput
		if err := decodeBody(w, r, &b); err != nil {
			return err
		}
		if b.Interactive == nil {
			_, hasBearer, _ := parseBearerHeader(r)
			interactive := !hasBearer
			b.Interactive = &interactive
		}
		v, err := svc.Create(r.Context(), u.ID, r.PathValue("space_id"), b)
		if err != nil {
			return err
		}
		writeJSON(w, 201, runtime.sessionResponse(v))
		return nil
	})
	registerBearer("POST "+base+"/sessions/start", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var b sessionapp.StartInput
		if err := decodeCatalog(w, r, &b, 1<<20); err != nil {
			return err
		}
		if b.Interactive == nil {
			_, hasBearer, _ := parseBearerHeader(r)
			interactive := !hasBearer
			b.Interactive = &interactive
		}
		res, err := svc.CreateAndSubmit(r.Context(), u.ID, r.PathValue("space_id"), b)
		if err != nil {
			return err
		}
		writeJSON(w, 202, map[string]any{
			"session": runtime.sessionResponse(res.Session),
			"run":     runtime.runResponse(res.Run),
		})
		return nil
	})
	listSessions := func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		agent := r.PathValue("agent_id")
		if agent != "" && !storage.ValidShortID(agent) {
			return storage.ErrInvalid
		}
		limit := 20
		if value := r.URL.Query().Get("limit"); value != "" {
			n, err := strconv.Atoi(value)
			if err != nil {
				return identity.ErrInvalid
			}
			limit = n
		}
		if limit < 1 || limit > 100 {
			return identity.ErrInvalid
		}
		scope := u.ID + ":" + r.URL.Path + ":sessions_updated"
		q := identity.Query{Limit: limit + 1}
		if rawCursor := r.URL.Query().Get("cursor"); rawCursor != "" {
			after, err := options.Service.OpenPage(scope, rawCursor)
			if err != nil {
				return err
			}
			q.After = after
		}
		items, err := svc.Repo.RuntimeSessions(r.Context(), u.ID, r.PathValue("space_id"), agent, q)
		if err != nil {
			return err
		}
		page := identity.Page[run.Session]{Items: items}
		if len(items) > limit {
			page.Items = items[:limit]
			last := items[limit-1]
			ts := last.UpdatedAt
			if ts.IsZero() {
				ts = last.CreatedAt
			}
			cursor := options.Service.SealPage(scope, fmt.Sprintf("%d|%s", ts.UTC().UnixMicro(), last.ID))
			page.NextCursor = &cursor
		}
		if _, ok := runtime.Repo.(sessionDiagnostics); ok {
			output := make([]sessionResponse, 0, len(page.Items))
			for _, item := range page.Items {
				output = append(output, sessionResponse{Session: item})
			}
			writeJSON(w, 200, map[string]any{"items": output, "next_cursor": page.NextCursor})
		} else {
			writeJSON(w, 200, page)
		}
		return nil
	}
	registerBearer("GET "+base+"/sessions", listSessions)
	registerBearer("GET "+base+"/agents/{agent_id}/sessions", listSessions)
	registerBearer("POST "+base+"/agents/{agent_id}/companion/session", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var b sessionapp.CompanionSessionInput
		if r.Body != nil && r.ContentLength != 0 {
			if err := decodeBody(w, r, &b); err != nil {
				return err
			}
		}
		b.AgentID = r.PathValue("agent_id")
		v, err := svc.GetOrCreateCompanionSession(r.Context(), u.ID, r.PathValue("space_id"), b)
		if err != nil {
			return err
		}
		writeJSON(w, 200, runtime.sessionResponse(v))
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/episodes", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		limit := 20
		if value := r.URL.Query().Get("limit"); value != "" {
			n, err := strconv.Atoi(value)
			if err != nil {
				return identity.ErrInvalid
			}
			limit = n
		}
		if limit < 1 || limit > 100 {
			return identity.ErrInvalid
		}
		items, err := svc.ListEpisodes(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"), limit)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/knowledge/{name}", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		kr, ok := runtime.Repo.(interface {
			ReadKnowledgeFile(ctx context.Context, actor, space, sessionID, name string) (run.KnowledgeFileView, error)
		})
		if !ok {
			return run.ErrUnavailable
		}
		view, err := kr.ReadKnowledgeFile(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"), r.PathValue("name"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, view)
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/companion/policy", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		policy, err := svc.GetCompanionPolicy(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, policy)
		return nil
	})
	registerBearer("PATCH "+base+"/sessions/{session_id}/companion/policy", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var patch run.CompanionPolicyPatch
		if err := decodeBody(w, r, &patch); err != nil {
			return err
		}
		policy, err := svc.PatchCompanionPolicy(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"), patch)
		if err != nil {
			return err
		}
		writeJSON(w, 200, policy)
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/companion/schedules", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		items, err := svc.ListCompanionSchedules(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/companion/watchers", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		snap, err := svc.ListCompanionWatchersSnapshot(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, snap)
		return nil
	})
	// Passive external webhook ingestion endpoint: pure URL with ?token=<openapi_token>
	// (or Authorization: Bearer <openapi_token>), scoped strictly to the
	// companion_webhooks OpenAPI permission and (space_id, actor_id) ownership.
	mux.HandleFunc("POST /api/v1/webhooks/companion/{webhook_id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		r = r.WithContext(ctx)
		rawToken := ""
		if bearer, hasAuth, authErr := parseBearerHeader(r); hasAuth {
			if authErr != nil {
				apiError(w, authErr, logger)
				return
			}
			rawToken = bearer
		} else {
			rawToken = strings.TrimSpace(r.URL.Query().Get("token"))
		}
		if rawToken == "" {
			apiError(w, identity.ErrUnauthenticated, logger)
			return
		}
		principal, err := options.Service.AuthenticateOpenAPITokenWithPermission(ctx, rawToken, identity.OpenAPIPermissionCompanionWebhooks)
		if err != nil {
			apiError(w, err, logger)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, run.MaxWebhookPayloadBytes+1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Webhook payload exceeds 128 KiB limit")
				return
			}
			apiError(w, identity.ErrInvalid, logger)
			return
		}
		if len(body) == 0 || len(body) > run.MaxWebhookPayloadBytes {
			if len(body) > run.MaxWebhookPayloadBytes {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Webhook payload exceeds 128 KiB limit")
				return
			}
			apiError(w, identity.ErrInvalid, logger)
			return
		}
		matched, pendingCount, err := svc.EnqueueCompanionWebhookEvent(ctx, principal.SpaceID, principal.User.ID, r.PathValue("webhook_id"), body)
		if err != nil {
			apiError(w, err, logger)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"accepted":      true,
			"matched":       matched,
			"pending_count": pendingCount,
		})
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		v, err := svc.Repo.RuntimeSession(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"))
		if err != nil {
			return err
		}
		if v.VersionLabel == "" && !v.VersionDebug && v.DraftRevision == 0 && v.VersionID != "" && svc.Catalog != nil {
			v.VersionLabel, v.VersionDebug = svc.Catalog.AgentVersionLabel(r.Context(), u.ID, v.SpaceID, v.AgentSourceSpaceID, v.DefinitionID, v.VersionID)
		}
		writeJSON(w, 200, runtime.sessionResponse(v))
		return nil
	})
	registerBearerWithTimeout("DELETE "+base+"/sessions/{session_id}", sessionDeleteTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		if err := svc.Delete(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/workspace/files", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		viewSession, err := svc.Repo.RuntimeSession(r.Context(), u.ID, space, session)
		if err != nil {
			return err
		}
		if err := svc.PrepareIteration(r.Context(), u.ID, viewSession); err != nil {
			return err
		}
		path := r.URL.Query().Get("path")
		if path == "" {
			path = "."
		}
		view, err := runtime.Workspaces.Browse(r.Context(), u.ID, viewSession, path, runtime.Snapshots)
		if errors.Is(err, storage.ErrBlobNotFound) {
			return identity.ErrNotFound
		}
		if err != nil {
			return err
		}
		writeJSON(w, 200, view)
		return nil
	})
	register("GET "+base+"/sessions/{session_id}/workspace/download", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		ctx, release := options.Service.SubscribeSessionAccess(r.Context(), token(r), u.ID, space)
		defer release()
		viewSession, err := svc.Repo.RuntimeSession(ctx, u.ID, space, session)
		if err != nil {
			return err
		}
		if err := svc.PrepareIteration(ctx, u.ID, viewSession); err != nil {
			return err
		}
		archive, err := runtime.Workspaces.Archive(ctx, u.ID, viewSession, runtime.Snapshots)
		if err != nil {
			return err
		}
		defer archive.Close()
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "workspace-" + session + ".zip"}))
		w.Header().Set("Content-Length", strconv.FormatInt(archive.Size, 10))
		_ = copyAuthorized(ctx, w, archive)
		return nil
	})
	registerBearer("POST "+base+"/sessions/{session_id}/runs", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureSessionWritable(r.Context(), u.ID, space, session); err != nil {
				return err
			}
		}
		var b sessionapp.SubmitInput
		if err := decodeCatalog(w, r, &b, 1<<20); err != nil {
			return err
		}
		v, err := svc.Submit(r.Context(), u.ID, space, session, b)
		if err != nil {
			return err
		}
		writeJSON(w, 202, runtime.runResponse(v))
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/runs", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		q, n, scope, err := query(r, u)
		if err != nil {
			return err
		}
		items, err := runtime.Repo.RuntimeRuns(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"), q)
		if err != nil {
			return err
		}
		page := identity.Paginate(options.Service, scope, items, n, func(v run.View) string { return v.ID })
		if _, ok := runtime.Repo.(sessionDiagnostics); ok {
			output := make([]runResponse, 0, len(page.Items))
			for _, item := range page.Items {
				output = append(output, committedRunResponse(item))
			}
			writeJSON(w, 200, map[string]any{"items": output, "next_cursor": page.NextCursor})
		} else {
			writeJSON(w, 200, page)
		}
		return nil
	})
	registerBearer("GET "+base+"/runs/{run_id}", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		v, err := svc.Repo.RuntimeRun(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("run_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, runtime.runResponse(v))
		return nil
	})
	register("GET /api/v1/diagnostics", true, runtime.diagnostics)
	register("GET /api/v1/diagnostic-logs", true, runtime.diagnosticLogs)
	registerBearer("POST "+base+"/runs/{run_id}/cancel", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, id := r.PathValue("space_id"), r.PathValue("run_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureRunCancellable(r.Context(), u.ID, space, id); err != nil {
				return err
			}
		}
		forceStale := false
		if raw := r.URL.Query().Get("force_stale"); raw != "" {
			parsed, parseErr := strconv.ParseBool(raw)
			if parseErr != nil {
				return identity.ErrInvalid
			}
			forceStale = parsed
		}
		var (
			v   run.View
			err error
		)
		if canceller, ok := svc.Repo.(forceStaleCanceller); ok {
			v, err = canceller.CancelRuntimeRunWithOptions(r.Context(), u.ID, space, id, forceStale)
		} else {
			if forceStale {
				return run.ErrState
			}
			v, err = svc.Repo.CancelRuntimeRun(r.Context(), u.ID, space, id)
		}
		if err != nil {
			return err
		}
		if runtime.Cancel != nil && v.OwnedLocally {
			runtime.Cancel(v.ID)
		}
		writeJSON(w, 200, runtime.runResponse(v))
		return nil
	})
	registerBearer("POST "+base+"/runs/{run_id}/answer", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, id := r.PathValue("space_id"), r.PathValue("run_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureRunAnswerable(r.Context(), u.ID, space, id); err != nil {
				return err
			}
		}
		var b run.AnswerInput
		if err := decodeCatalog(w, r, &b, 1<<20); err != nil {
			return err
		}
		v, err := svc.Answer(r.Context(), u.ID, space, id, b)
		if err != nil {
			return err
		}
		writeJSON(w, 202, runtime.runResponse(v))
		return nil
	})
	registerBearerWithTimeout("GET "+base+"/sessions/{session_id}/messages", sessionReadTimeout, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		after, _, limit, err := journalQuery(r)
		if err != nil {
			return err
		}
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		beforeSequence := r.URL.Query().Get("before_sequence")
		turnLimitRaw := r.URL.Query().Get("turn_limit")
		var items []run.MessageView
		var more bool
		if turnLimitRaw != "" {
			turnLimit, parseErr := strconv.Atoi(turnLimitRaw)
			if parseErr != nil || turnLimit < 1 || turnLimit > 50 || beforeSequence == "" || r.URL.Query().Has("after_sequence") {
				return storage.ErrInvalid
			}
			before, parseErr := agui.ParseCursor(beforeSequence)
			if parseErr != nil {
				return storage.ErrInvalid
			}
			if reader, ok := runtime.Repo.(turnMessagesReader); ok {
				items, more, err = reader.RuntimeMessagesBeforeTurns(r.Context(), u.ID, space, session, before, turnLimit)
				if err != nil {
					return err
				}
			} else {
				const batchSize = 100
				cursor := before
				var collected []run.MessageView
				var exhausted bool
				for {
					batch, batchErr := runtime.Repo.RuntimeMessagesBefore(r.Context(), u.ID, space, session, cursor, batchSize)
					if batchErr != nil {
						return batchErr
					}
					batchMore := len(batch) > batchSize
					if batchMore {
						batch = batch[:batchSize]
					}
					if len(batch) == 0 {
						exhausted = true
						break
					}
					collected = append(collected, batch...)
					cursor = batch[len(batch)-1].Sequence
					chron := slices.Clone(collected)
					slices.Reverse(chron)
					selected, hasOlder := run.SelectTurnsBefore(chron, before, turnLimit)
					if hasOlder || !batchMore {
						items = selected
						more = hasOlder || batchMore
						exhausted = true
						break
					}
				}
				if !exhausted {
					slices.Reverse(collected)
					items, more = run.SelectTurnsBefore(collected, before, turnLimit)
				}
			}
		} else if beforeSequence != "" {
			before, parseErr := agui.ParseCursor(beforeSequence)
			if parseErr != nil || r.URL.Query().Has("after_sequence") {
				return storage.ErrInvalid
			}
			items, err = runtime.Repo.RuntimeMessagesBefore(r.Context(), u.ID, space, session, before, limit)
			if err != nil {
				return err
			}
			more = len(items) > limit
			if more {
				items = items[:limit]
			}
			slices.Reverse(items)
		} else {
			items, err = svc.Repo.RuntimeMessages(r.Context(), u.ID, space, session, after, limit)
			if err != nil {
				return err
			}
			more = len(items) == limit
		}
		type item struct {
			run.MessageView
			Content   string           `json:"content"`
			Truncated bool             `json:"truncated"`
			Tools     []agui.ToolState `json:"tools,omitempty"`
		}
		result := []item{}
		next := after
		inlineReader, _ := runtime.Repo.(inlineContentReader)
		for _, m := range items {
			var raw []byte
			if inlineReader != nil {
				if cached, ok := inlineReader.ReadInlineRaw(space, m.ContentID); ok {
					raw = cached
				}
			}
			if raw == nil {
				var readErr error
				raw, readErr = resource.ReadBytes(r.Context(), svc.Content, u.ID, space, m.ContentID, 4<<20)
				if readErr != nil {
					return readErr
				}
			}
			text := string(raw)
			var tools []agui.ToolState
			if m.Role == "assistant" {
				var reply run.Reply
				if json.Unmarshal(raw, &reply) != nil {
					return storage.ErrIntegrity
				}
				text = reply.Message.Content
				tools = runtime.UI.MessageTools(m.RunID, m.ID, reply.Message.ToolCalls)
			}
			truncated := len(text) > 8192
			if truncated {
				text = text[:8192]
				for !utf8.ValidString(text) {
					text = text[:len(text)-1]
				}
			}
			result = append(result, item{MessageView: m, Content: text, Truncated: truncated, Tools: tools})
			next = m.Sequence
		}
		writeJSON(w, 200, map[string]any{"items": result, "next_after": strconv.FormatInt(next, 10), "has_more": more})
		return nil
	})
	for _, kind := range []string{"trace", "contexts"} {
		register("GET "+base+"/runs/{run_id}/"+kind, true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
			after, through, limit, err := journalQuery(r)
			if err != nil {
				return err
			}
			page, err := runtime.Repo.RuntimeTrace(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("run_id"), after, through, limit)
			if err != nil {
				return err
			}
			if kind == "contexts" {
				filtered := []journal.Event{}
				for _, e := range page.Events {
					if e.Type == "context.projected" || e.Type == "context.summary.created" {
						filtered = append(filtered, e)
					}
				}
				page.Events = filtered
			}
			if _, ok := runtime.Repo.(sessionDiagnostics); ok {
				page.Events = publicSessionEvents(page.Events)
			}
			writeJSON(w, 200, page)
			return nil
		})
	}
	register("GET "+base+"/runs/{run_id}/contexts/{projection_id}", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space := r.PathValue("space_id")
		view, err := runtime.Repo.RuntimeRun(r.Context(), u.ID, space, r.PathValue("run_id"))
		if err != nil {
			return err
		}
		history, err := resource.RunHistory(r.Context(), runtime.Snapshots.Journal, u.ID, space, view.SessionID, view.ID, "context.projected")
		if err != nil {
			return err
		}
		var projection run.Prepared
		found := false
		for _, e := range history {
			if e.RunID == view.ID && e.Type == "context.projected" {
				var d journal.ProjectionData
				journal.Decode(e.Data, &d)
				if d.ID == r.PathValue("projection_id") {
					if err = resource.ReadJSON(r.Context(), svc.Content, u.ID, space, d.ContentID, 32<<20, &projection); err != nil {
						return err
					}
					found = true
					break
				}
			}
		}
		if !found {
			return identity.ErrNotFound
		}
		selected := map[string]bool{}
		for _, id := range projection.Spec.SourceEventIDs {
			selected[id] = true
		}
		sources := []journal.Event{}
		_, err = resource.WalkHistory(r.Context(), runtime.Snapshots.Journal, u.ID, space, view.SessionID, func(e journal.Event) error {
			if selected[e.EventID] {
				sources = append(sources, e)
			}
			return nil
		})
		if err != nil {
			return err
		}
		var summary *run.ContextSummary
		if projection.Spec.SummaryRef != nil {
			summary = &run.ContextSummary{}
			if err = resource.ReadJSON(r.Context(), svc.Content, u.ID, space, projection.Spec.SummaryRef.ObjectID, 32<<20, summary); err != nil {
				return err
			}
		}
		if _, ok := runtime.Repo.(sessionDiagnostics); ok {
			sources = publicSessionEvents(sources)
		}
		writeJSON(w, 200, map[string]any{"projection": projection, "source_events": sources, "requests": []journal.Event{}, "summary": summary})
		return nil
	})

	register("GET "+base+"/runs/{run_id}/metrics", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		v, err := runtime.Repo.RuntimeRun(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("run_id"))
		if err != nil {
			return err
		}
		groups, through, err := modelMetrics(r.Context(), runtime.Repo, u.ID, v.SpaceID, v.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"model_id": v.Definition.Model.ModelID, "model_revision": v.Definition.Model.Revision, "through_sequence": strconv.FormatInt(through, 10), "groups": groups})
		return nil
	})

	register("GET "+base+"/runs/{run_id}/artifacts", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		items, err := svc.Repo.RuntimeArtifacts(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("run_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return nil
	})
	register("GET "+base+"/artifacts/{id}/download", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space := r.PathValue("space_id")
		sessionID := r.URL.Query().Get("session_id")
		if sessionID != "" && !storage.ValidShortID(sessionID) {
			return identity.ErrInvalid
		}
		ctx, release := options.Service.SubscribeSessionAccess(r.Context(), token(r), u.ID, space)
		defer release()
		var (
			artifact run.Artifact
			err      error
		)
		if sessionID != "" {
			if scoped, ok := svc.Repo.(interface {
				SessionArtifact(context.Context, string, string, string, string) (run.Artifact, error)
			}); ok {
				artifact, err = scoped.SessionArtifact(ctx, u.ID, space, sessionID, r.PathValue("id"))
			} else {
				artifact, err = svc.Repo.RuntimeArtifact(ctx, u.ID, space, r.PathValue("id"))
			}
		} else {
			artifact, err = svc.Repo.RuntimeArtifact(ctx, u.ID, space, r.PathValue("id"))
		}
		if err != nil {
			return err
		}
		_, file, err := svc.Content.ReadInSession(ctx, u.ID, space, artifact.SessionID, artifact.ObjectID)
		if err != nil {
			return err
		}
		defer file.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": artifact.Name}))
		info, err := file.Stat()
		if err != nil {
			return err
		}
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		_ = copyAuthorized(ctx, w, file)
		return nil
	})
	register("GET "+base+"/sessions/{session_id}/workspace-snapshots", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		if _, ok := runtime.Repo.(sessionDiagnostics); ok {
			return identity.ErrNotFound
		}
		items, err := runtime.Repo.RuntimeSnapshots(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("session_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return nil
	})
	register("POST "+base+"/sessions/{session_id}/workspace/cleanup", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureSessionWritable(r.Context(), u.ID, space, session); err != nil {
				return err
			}
		}
		var b struct {
			Key string `json:"idempotency_key"`
		}
		if err := decodeBody(w, r, &b); err != nil {
			return err
		}
		v, err := svc.SubmitWorkspaceCleanup(r.Context(), u.ID, space, session, b.Key)
		if err != nil {
			return err
		}
		writeJSON(w, 202, runtime.runResponse(v))
		return nil
	})
	registerBearer("POST "+base+"/sessions/{session_id}/workspace-snapshots/retry", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureSessionWritable(r.Context(), u.ID, space, session); err != nil {
				return err
			}
		}
		if err := runtime.Repo.BeginWorkspaceMaintenance(r.Context(), u.ID, space, session); err != nil {
			return err
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = runtime.Repo.EndWorkspaceMaintenance(ctx, u.ID, space, session)
		}()

		v, err := svc.Repo.RuntimeSession(r.Context(), u.ID, space, session)
		if err != nil {
			return err
		}
		if v.WorkspaceError == "" {
			return storage.ErrConflict
		}
		if !runtime.Workspaces.Available(space, session) {
			return storage.ErrWorkspace
		}
		last, err := runtime.Repo.RuntimeLastRun(r.Context(), u.ID, space, session)
		if err != nil {
			return err
		}
		if !run.Terminal(last.Status) {
			return storage.ErrActive
		}
		plan, err := runtime.Repo.RuntimeCleanupPlan(r.Context(), u.ID, space, last.ID)
		if err != nil {
			return err
		}
		snapshot, err := runtime.Finisher.Retry(r.Context(), u.ID, last.Snapshot, plan, runtime.Snapshots)
		if err != nil {
			return err
		}
		if _, ok := runtime.Repo.(sessionDiagnostics); ok {
			writeJSON(w, 200, map[string]bool{"workspace_snapshot_committed": true})
		} else {
			writeJSON(w, 200, snapshot)
		}
		return nil
	})
	registerBearer("POST "+base+"/sessions/{session_id}/workspace/restore", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, session := r.PathValue("space_id"), r.PathValue("session_id")
		if writeGuard != nil {
			if err := writeGuard.EnsureSessionWritable(r.Context(), u.ID, space, session); err != nil {
				return err
			}
		}
		if err := runtime.Repo.BeginWorkspaceMaintenance(r.Context(), u.ID, space, session); err != nil {
			return err
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = runtime.Repo.EndWorkspaceMaintenance(ctx, u.ID, space, session)
		}()

		if _, err := svc.Repo.RuntimeSession(r.Context(), u.ID, space, session); err != nil {
			return err
		}
		if err := runtime.Workspaces.RestoreIdle(r.Context(), u.ID, space, session, runtime.Snapshots); err != nil {
			return err
		}
		writeJSON(w, 200, map[string]bool{"restored": true})
		return nil
	})
	registerBearer("GET "+base+"/runs/{run_id}/ui-snapshot", func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space, id := r.PathValue("space_id"), r.PathValue("run_id")
		if reader, ok := runtime.Repo.(remoteProgressReader); ok {
			cp, remote, err := reader.RemoteProgressCheckpoint(r.Context(), u.ID, space, id)
			if err != nil {
				return err
			}
			if remote {
				writeJSON(w, 200, cp)
				return nil
			}
		}
		cp, err := runtime.UI.CatchUp(r.Context(), u.ID, space, id)
		if err != nil {
			return err
		}
		writeJSON(w, 200, cp)
		return nil
	})
	mux.HandleFunc("GET "+base+"/runs/{run_id}/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		space, id := r.PathValue("space_id"), r.PathValue("run_id")
		bearer, hasAuth, authErr := parseBearerHeader(r)
		var (
			user    identity.User
			ctx     context.Context
			unwatch func()
			err     error
		)
		if hasAuth {
			if authErr != nil {
				apiError(w, authErr, logger)
				return
			}
			var principal identity.BearerPrincipal
			principal, err = options.Service.AuthenticateBearer(r.Context(), bearer, space, identity.BearerScopeOpenAPI)
			if err != nil {
				apiError(w, err, logger)
				return
			}
			if !principal.HasPermission(identity.OpenAPIPermissionSessions) {
				apiError(w, identity.ErrForbidden, logger)
				return
			}
			user = principal.User
			ctx, unwatch, err = options.Service.WatchBearerAccess(r.Context(), bearer, space, principal)
			if err != nil {
				apiError(w, err, logger)
				return
			}
		} else {
			user, err = options.Service.Me(r.Context(), token(r))
			if err != nil {
				apiError(w, err, logger)
				return
			}
			ctx, unwatch, err = options.Service.WatchSessionAccess(r.Context(), token(r), user.ID, space)
			if err != nil {
				apiError(w, err, logger)
				return
			}
		}
		defer unwatch()
		if reader, ok := runtime.Repo.(remoteProgressReader); ok {
			remote, remoteErr := reader.IsRemoteActiveRun(ctx, user.ID, space, id)
			if remoteErr != nil {
				apiError(w, remoteErr, logger)
				return
			}
			if remote {
				apiError(w, run.ErrState, logger)
				return
			}
		}
		cp, err := runtime.UI.CatchUp(ctx, user.ID, space, id)
		if err != nil {
			apiError(w, err, logger)
			return
		}
		after := r.URL.Query().Get("after")
		last := r.Header.Get("Last-Event-ID")
		if after != "" && last != "" && after != last {
			apiError(w, run.ErrCursor, logger)
			return
		}
		if after == "" {
			after = last
		}
		if after == "" {
			after = "0"
		}
		cursor, err := agui.ParseCursor(after)
		if streamID := r.URL.Query().Get("stream_id"); err != nil || cursor > cp.Cursor || (streamID != "" && streamID != cp.StreamID) {
			apiError(w, run.ErrCursor, logger)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		controller := http.NewResponseController(w)
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		heartbeat := time.Now()
		authorizedReader, hasAuthorizedReader := runtime.UI.Repo.(agui.AuthorizedFrameReader)
		for {
			if ctx.Err() != nil {
				return
			}
			var (
				frames []agui.Frame
				closed bool
			)
			if hasAuthorizedReader && cp.SessionID != "" {
				frames, closed, err = authorizedReader.ReadAuthorizedFrames(ctx, user.ID, space, cp.SessionID, id, cursor, 100)
			} else {
				frames, closed, err = runtime.UI.Repo.ReadFrames(ctx, user.ID, space, id, cursor, 100)
			}
			if err != nil {
				return
			}
			for _, frame := range frames {
				if ctx.Err() != nil {
					return
				}
				var compact bytes.Buffer
				if json.Compact(&compact, frame.JSON) != nil {
					return
				}
				_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if _, err = fmt.Fprintf(w, "id: %d\ndata: %s\n\n", frame.Sequence, compact.Bytes()); err != nil {
					return
				}
				cursor = frame.Sequence
			}
			if len(frames) > 0 && controller.Flush() != nil {
				return
			}
			if closed {
				return
			}
			if time.Since(heartbeat) > 3*time.Second {
				_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if _, err = fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
					return
				}
				if controller.Flush() != nil {
					return
				}
				heartbeat = time.Now()
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}
