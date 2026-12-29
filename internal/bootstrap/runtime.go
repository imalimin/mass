package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	storearchive "github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/adapter/command"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass"
	"github.com/imalimin/mass/internal/hosts/mass/attention"
	"github.com/imalimin/mass/internal/hosts/mass/orchestrator"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/transport/agui"
	httptransport "github.com/imalimin/mass/internal/transport/http"
	"github.com/imalimin/mass/pkg/harness"
)

type prefetchedRunCredentials struct {
	inner    mass.Credentials
	auth     *identity.Service
	sessions *storearchive.Runtime
	run      run.Snapshot
}

func (c *prefetchedRunCredentials) ResolveRunSecret(ctx context.Context, actor, space string, m run.ModelConfig) ([]byte, string, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", 0, err
	}
	if model, ok := c.sessions.TakePrefetchedModel(c.run.ID); ok &&
		actor == c.run.ActorID && space == c.run.SpaceID && model.ID == m.ID {
		secretSpace := space
		if c.run.AgentSourceSpaceID != "" {
			secretSpace = c.run.AgentSourceSpaceID
		}
		return c.auth.OpenRunSecret(secretSpace, model)
	}
	return c.inner.ResolveRunSecret(ctx, actor, space, m)
}

type runtimeLifecycle struct {
	lease         *mariadb.RuntimeLease
	supervisor    *orchestrator.Supervisor
	commandRunner *command.Runner
	cancel        context.CancelFunc
	saveTraces    func(context.Context) map[string][]run.View
	wg            sync.WaitGroup
}

func (r *runtimeLifecycle) NodeID() string {
	if r == nil || r.lease == nil {
		return ""
	}
	return r.lease.NodeID()
}

func buildCommandEnv(c Config, auth *identity.Service, s run.Snapshot) ([]string, func(), error) {
	apiURL := localAPIBaseURL(c)
	if apiURL == "" || auth == nil {
		if s.SessionID != "" {
			return []string{"MASS_SESSION_ID=" + s.SessionID}, nil, nil
		}
		return nil, nil, nil
	}
	tok, revoke, err := auth.IssueRunToken(identity.RunTokenOptions{
		SpaceID:   s.SpaceID,
		ActorID:   s.ActorID,
		RunID:     s.ID,
		SessionID: s.SessionID,
		Eval:      s.Hide,
	})
	if err != nil {
		return nil, nil, err
	}
	env := []string{
		"MASS_API_URL=" + apiURL,
		"MASS_SPACE_ID=" + s.SpaceID,
		"MASS_RUN_TOKEN=" + tok,
	}
	if s.SessionID != "" {
		env = append(env, "MASS_SESSION_ID="+s.SessionID)
	}
	return env, revoke, nil
}

func loadOrCreateInstanceID(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return uuid.NewString(), nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(root, ".instance_id")
	if raw, err := os.ReadFile(path); err == nil {
		id := strings.TrimSpace(string(raw))
		if _, parseErr := uuid.Parse(id); parseErr == nil {
			return id, nil
		}
	}
	id := uuid.NewString()
	tmp := path + ".tmp." + uuid.NewString()
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return id, nil
}

func (r *runtimeLifecycle) Close(ctx context.Context) error {
	r.cancel()
	r.supervisor.Stop()
	if err := r.supervisor.Wait(ctx); err != nil {
		if r.commandRunner != nil {
			_ = r.commandRunner.Close()
		}
		return err
	}
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		if r.commandRunner != nil {
			_ = r.commandRunner.Close()
		}
		// The supervisor can commit terminal runs after the worker stops.
		// Save their in-memory steps before releasing the runtime lease.
		r.saveTraces(ctx)
		return r.lease.Close()
	case <-ctx.Done():
		if r.commandRunner != nil {
			_ = r.commandRunner.Close()
		}
		return ctx.Err()
	}
}

type runtimeStore interface {
	httptransport.RuntimeRepository
	RunBaseSnapshot(context.Context, run.Snapshot) (storage.Snapshot, error)
	journal.Repository
	agui.Repository
}

type runCoordinator interface {
	orchestrator.SchedulerRepository
	orchestrator.Coordinator
	RecoveryCandidates(context.Context) ([]run.Snapshot, error)
}

func StartRuntime(parent context.Context, c Config, store *mariadb.Store, auth *identity.Service, catalogue *catalog.Service, content *resource.ContentStore, workspaces resource.Workspaces, snapshots *resource.SnapshotStore, build string, logger *slog.Logger, transport harness.ModelClient, persisted ...*storearchive.Runtime) (options *httptransport.RuntimeOptions, lifecycle *runtimeLifecycle, err error) {
	var lease *mariadb.RuntimeLease
	if len(persisted) > 0 {
		instanceRoot := c.Runtime.WorkspaceTempRoot
		if local, ok := workspaces.(interface{ LocalPath() string }); ok && local.LocalPath() != "" {
			instanceRoot = local.LocalPath()
		}
		nodeID, idErr := loadOrCreateInstanceID(instanceRoot)
		if idErr != nil {
			return nil, nil, idErr
		}
		lease, err = store.OpenRuntimeNode(parent, nodeID, logger)
		if err == nil {
			logger.Info("runtime node registered", "node_id", lease.ID, "pid", os.Getpid())
		}
	} else {
		lease, err = store.OpenRuntime(parent)
	}
	if err != nil {
		return nil, nil, err
	}
	success := false
	defer func() {
		if !success {
			lease.Close()
		}
	}()
	ctx, cancel := context.WithCancelCause(parent)
	var repo runtimeStore = store
	var coordinator runCoordinator = lease
	var sessions *storearchive.Runtime
	var diagnosticLog *diagnostic.Store
	live := store.LiveUI
	responseText := store.UIResponseText
	scope := func(s run.Snapshot) resource.CleanupStore { return lease.Cleanup(s) }
	if len(persisted) > 0 {
		sessions = persisted[0]
		diagnosticLog = sessions.DiagnosticLog
		sessions.Lease, sessions.Live = lease, live
		repo, coordinator, responseText, scope = sessions, sessions, sessions.LocalResponseText, sessions.Cleanup
	}
	journalService := &journal.Journal{Repo: repo}
	traceRoot := c.Runtime.WorkspaceTempRoot
	if local, ok := workspaces.(interface{ LocalPath() string }); ok {
		traceRoot = local.LocalPath()
	}
	recorder := &trace.Recorder{}
	if sessions != nil {
		sessions.Recorder = recorder
	}
	toolState := recorder.ToolState
	toolResult := recorder.ToolResult
	if sessions != nil {
		toolState = sessions.ToolState
		toolResult = sessions.ToolResult
	}
	var archive *trace.Archive
	if sessions == nil {
		archive = &trace.Archive{Root: filepath.Join(traceRoot, ".traces"), Prefix: content.Prefix, Blobs: content.Blobs, Recorder: recorder}
	}
	store.UIContent = content
	store.UIToolState = recorder.ToolState
	workspaceService := &resource.RunWorkspaces{Workspaces: workspaces, Repo: repo, Content: content, Journal: journalService,
		Limits: storage.Limits{MaxArchiveFileBytes: c.Storage.MaxObjectBytes, MaxTotalBytes: c.Storage.MaxWorkspaceBytes}}
	if sessions != nil {
		workspaceService.Iteration = func(ctx context.Context, actor, space, id string, write func(string, []byte) error) (bool, error) {
			if creativity, latestSnapshot, loaded := sessions.LoadedSessionCreativity(space, id); loaded {
				if creativity == nil || creativity.TargetAgentID == "" || latestSnapshot != "" {
					return false, nil
				}
				return true, catalogue.RestoreIteration(ctx, actor, space, *creativity, write)
			}
			session, err := sessions.RuntimeSession(ctx, actor, space, id)
			if err != nil || session.Creativity == nil || session.Creativity.TargetAgentID == "" || session.LatestSnapshotID != "" {
				return false, err
			}
			return true, catalogue.RestoreIteration(ctx, actor, space, *session.Creativity, write)
		}
	}
	finisher := &resource.Finisher{Scope: scope, Content: content, Workspaces: workspaces, Timeout: c.Runtime.SnapshotTimeout, DiagnosticLog: diagnosticLog}
	snapshots.DiagnosticLog = diagnosticLog
	supervisorService := &orchestrator.Supervisor{Guard: auth, Coordinator: coordinator, Workspaces: workspaceService, Finisher: finisher, CleanupTimeout: c.Runtime.SnapshotTimeout + 5*time.Second, MaxConcurrent: c.Runtime.MaxConcurrentRuns, DiagnosticLog: diagnosticLog}
	schedulerService := &orchestrator.Scheduler{Repo: coordinator, Launcher: supervisorService, Logger: logger, MaxConcurrent: c.Runtime.MaxConcurrentRuns}
	supervisorService.OnDone = schedulerService.Notify
	runtimeLogger := logger.With("node_id", lease.ID, "pid", os.Getpid())
	fault := func(err error) {
		active := supervisorService.ActiveIDs()
		schedulerService.Fault(err)
		cause := fmt.Errorf("runtime_fault: %w", err)
		cancel(cause)
		supervisorService.Stop()
		if context.Cause(ctx) != cause {
			return
		}
		var source *orchestrator.RuntimeFault
		if errors.As(err, &source) {
			runtimeLogger.Error("runtime stopped; restart required", "code", "runtime_unavailable",
				"component", source.Component, "stage", source.Stage, "run_id", source.RunID, "session_id", source.SessionID,
				"active_run_ids", active, "error", source.Err)
		} else {
			runtimeLogger.Error("runtime stopped; restart required", "code", "runtime_unavailable", "active_run_ids", active, "error", err)
		}
	}
	supervisorService.Fault = fault
	policy := run.ToolPolicy{Version: "mass-tools-v1", TimeoutMS: c.Tools.Code.Timeout.Milliseconds(), MaxLogBytes: c.Tools.Code.MaxLogBytes}
	if policy.TimeoutMS == 0 {
		policy.TimeoutMS = 5000
	}
	if policy.MaxLogBytes == 0 {
		policy.MaxLogBytes = 65536
	}
	skillCacheRoot := filepath.Join(traceRoot, ".skill-cache")
	var androidSkillRoot string
	if runtime.GOOS == "android" {
		// Keep immutable packages outside the Android VM's writable workspace export.
		androidSkillRoot = filepath.Join(filepath.Dir(traceRoot), "."+filepath.Base(traceRoot)+"-skills")
		skillCacheRoot = androidSkillRoot
	}
	skillCache := &resource.SkillCache{
		Root:                    skillCacheRoot,
		SharedSkillPackage:      catalogue.OpenPublicAgentSkillPackage,
		BuiltinSkillFiles:       catalogue.BuiltinSkillFiles,
		LatestBuiltinSkillFiles: catalogue.LatestBuiltinSkillFiles,
		Logger:                  logger,
	}
	toolOutputRoot := filepath.Join(traceRoot, ".sessions")
	toolOutputPrefix := content.Prefix
	toolOutputBlobs := content.Blobs
	if sessions != nil && sessions.Log != nil {
		if sessions.Log.Root != "" {
			toolOutputRoot = sessions.Log.Root
		}
		toolOutputPrefix = sessions.Log.Prefix
		if sessions.Log.Blobs != nil {
			toolOutputBlobs = sessions.Log.Blobs
		}
	}
	toolOutputs := &resource.ToolOutputStore{
		Root:          toolOutputRoot,
		Prefix:        toolOutputPrefix,
		Blobs:         toolOutputBlobs,
		MaxSpillBytes: c.Tools.Output.MaxSpillBytes,
		CacheTTL:      c.Tools.Output.CacheTTL,
		Logger:        logger,
	}
	var knowledgeStore *resource.KnowledgeStore
	if sessions != nil {
		knowledgeStore = &resource.KnowledgeStore{
			Prefix:          toolOutputPrefix,
			Blobs:           toolOutputBlobs,
			DistributedLock: sessions,
			OnMemoryUpdated: sessions.NoteMemoryUpdated,
		}
		sessions.Knowledge = knowledgeStore
	}
	commandRunner := command.NewRunner(command.Config{
		WorkspaceRoot:       traceRoot,
		LinuxSandbox:        c.Tools.Command.LinuxSandbox,
		Logger:              logger,
		AndroidNativeLibDir: c.Tools.Command.AndroidVM.NativeLibDir,
		AndroidVMDir:        c.Tools.Command.AndroidVM.VMDir,
		AndroidSkillRoot:    androidSkillRoot,
		AndroidVMMemoryMB:   c.Tools.Command.AndroidVM.MemoryMB,
		AndroidVMIdle:       c.Tools.Command.AndroidVM.IdleTimeout,
	})
	var service *sessionapp.Service
	supervisorService.NewRunner = func(ctx context.Context, s run.Snapshot, started time.Time, missingLocalFiles []string) (orchestrator.Runner, error) {
		runJournal, runContent := journalService, content
		if sessions != nil {
			runJournal, runContent = sessions.RunServices(s, content)
		}
		var archiveMu sync.Mutex
		var archives []run.SpilledOutput
		onArchive := func(sp run.SpilledOutput) {
			archiveMu.Lock()
			defer archiveMu.Unlock()
			archives = append(archives, sp)
		}
		var credentials mass.Credentials = auth
		if s.AgentSourceSpaceID != "" {
			credentials = identity.SharedRunCredentials{Identity: auth, Run: s}
		}
		if sessions != nil {
			credentials = &prefetchedRunCredentials{
				inner:    credentials,
				auth:     auth,
				sessions: sessions,
				run:      s,
			}
		}
		checkCtx := func(ctx context.Context, _ run.Snapshot) error {
			if err := ctx.Err(); err != nil {
				if cause := context.Cause(ctx); cause != nil {
					return cause
				}
				return err
			}
			return nil
		}
		fileService := &resource.FileService{
			Workspaces:       workspaces,
			Content:          runContent,
			Skills:           skillCache,
			ToolOutputs:      toolOutputs,
			Knowledge:        knowledgeStore,
			ReadPreviewBytes: c.Tools.Output.ContextExcerptBytes,
			InlineBytes:      c.Tools.Output.InlineBytes,
			MaxBytes:         1 << 20,
			Limits:           storage.Limits{MaxArchiveFileBytes: c.Storage.MaxObjectBytes, MaxTotalBytes: c.Storage.MaxWorkspaceBytes},
			Check:            checkCtx,
		}
		webService := &resource.WebService{
			Credentials: identity.RunWebCredentials{
				Identity:    auth,
				RootRun:     s,
				RootAgentID: s.Definition.AgentID,
			},
			ToolOutputs:      toolOutputs,
			BaseURL:          c.Tools.Web.BaseURL,
			SearchTimeout:    c.Tools.Web.SearchTimeout,
			FetchTimeout:     c.Tools.Web.FetchTimeout,
			MaxRetries:       c.Tools.Web.MaxRetries,
			MaxResponseBytes: c.Tools.Web.MaxResponseBytes,
			InlineBytes:      c.Tools.Output.InlineBytes,
			Check:            checkCtx,
		}
		commands := &resource.CommandService{
			Workspaces:         workspaces,
			Content:            runContent,
			Skills:             skillCache,
			ToolOutputs:        toolOutputs,
			InlineBytes:        c.Tools.Output.InlineBytes,
			StderrReserveBytes: c.Tools.Output.StderrReserveBytes,
			MaxSpillBytes:      c.Tools.Output.MaxSpillBytes,
			SpilledRefs: func(spaceID, sessionID string) []run.SpilledOutput {
				var refs []run.SpilledOutput
				seen := map[string]bool{}
				add := func(list []run.SpilledOutput) {
					for _, item := range list {
						if item.Path != "" && !seen[item.Path] {
							seen[item.Path] = true
							refs = append(refs, item)
						}
					}
				}
				if sessions != nil {
					add(sessions.SpilledOutputs(spaceID, sessionID))
				}
				add(recorder.SpilledOutputs(s.ID))
				archiveMu.Lock()
				add(archives)
				archiveMu.Unlock()
				return refs
			},
			ExecuteWithOptions: commandRunner.ExecuteWithOptions,
			Env: func(s run.Snapshot) ([]string, func(), error) {
				return buildCommandEnv(c, auth, s)
			},
		}
		var historyLoader mass.SubagentHistoryLoader
		if sessions != nil {
			historyLoader = sessions
		}
		modelSource := ""
		if transport != nil {
			if src, ok := transport.(interface{ Source() string }); ok {
				modelSource = src.Source()
			} else {
				modelSource = "fake"
			}
		}
		var bgTasks mass.BackgroundTaskService
		var compSchedules mass.CompanionScheduleService
		var compDeliveries mass.CompanionDeliveryService
		var compWatchers mass.CompanionWatcherService
		if service != nil && sessions != nil {
			bgTasks = backgroundTaskBridge{service: service, cancel: supervisorService.Cancel}
			compSchedules = companionScheduleBridge{service: service}
			compDeliveries = companionDeliveryBridge{service: service}
			compWatchers = companionWatcherBridge{service: service}
		}
		return mass.NewRunner(mass.RunnerConfig{
			Snapshot:            s,
			StartedAt:           started,
			MissingLocalFiles:   missingLocalFiles,
			Journal:             runJournal,
			Content:             runContent,
			Knowledge:           knowledgeStore,
			Recorder:            recorder,
			Files:               fileService,
			Command:             commands,
			ToolOutputs:         toolOutputs,
			Web:                 webService,
			BackgroundTasks:     bgTasks,
			CompanionSchedules:  compSchedules,
			CompanionDeliveries: compDeliveries,
			CompanionWatchers:   compWatchers,
			SubagentHistory:   historyLoader,
			ToolResultLookup:  toolResult,
			Credentials:       credentials,
			ModelClient:       transport,
			ModelSource:       modelSource,
			ModelTimeout:      c.LLM.Timeout,
			OnDelta:           store.LiveUI.Delta,
			OnSpill:           onArchive,
			OnWorkspaceMutate: func(mctx context.Context) error {
				if sessions != nil {
					return sessions.MarkRunWorkspaceDirty(mctx, s)
				}
				return nil
			},
			InlineBytes:            c.Tools.Output.InlineBytes,
			ContextExcerptBytes:    c.Tools.Output.ContextExcerptBytes,
			EmergencyTargetPercent: c.Runtime.Context.EmergencyTargetPercent,
			ReasoningPolicy:        c.Runtime.Context.ReasoningPolicy,
			MaxToolImages:          c.Runtime.Context.MaxToolImages,
			SubagentMaxDepth:       max(1, c.Runtime.Subagent.MaxDepth),
			SubagentMaxSummary:     c.Runtime.Subagent.MaxSummaryTokens,
			GatesEnabled:           c.Runtime.Gates.Enabled,
			OnSubagentProgress: func(p run.SubagentProgress) {
				if live != nil {
					live.Subagent(s.SpaceID, s.ID, p)
				}
				if sessions != nil {
					sessions.ScheduleStepProgress(s.ActorID, s.SpaceID, s.SessionID, s.ID)
				}
			},
		}), nil
	}
	finalizeInterrupted := func(rctx context.Context, s run.Snapshot, reason string) error {
		// In archive mode, Recover/RecoverStale hydrates WorkspaceDirty from runs.workspace_dirty.
		// In legacy MariaDB mode (sessions == nil), fail closed and assume workspace may be dirty.
		plan := run.CleanupPlan{
			Outcome:        run.Outcome{Status: "failed", Error: "interrupted"},
			At:             time.Now().UTC().Truncate(time.Microsecond),
			WorkspaceReady: false,
			WorkspaceDirty: sessions == nil || s.WorkspaceCleanup,
		}
		diagnostic.Record(diagnostic.WithRun(rctx, diagnosticLog, s), "warn", "run.interrupted", "reason=%s state=running node_id=%s", reason, lease.ID)
		if err := scope(s).SavePlan(rctx, plan); err != nil {
			return err
		}
		cleanup, stop := context.WithTimeout(rctx, c.Runtime.SnapshotTimeout)
		err := finisher.Finish(cleanup, s, plan)
		stop()
		return err
	}
	recoverExpired := func(rctx context.Context) error {
		interrupted, err := coordinator.RecoveryCandidates(rctx)
		if err != nil {
			return err
		}
		for _, s := range interrupted {
			if sessions != nil {
				done, err := sessions.Recover(rctx, s)
				if err != nil {
					return err
				}
				if done {
					continue
				}
			} else if err = lease.AdoptInterrupted(rctx, s); err != nil {
				return err
			}
			if err = finalizeInterrupted(rctx, s, "recovery"); err != nil {
				return err
			}
		}
		return nil
	}
	recoverStaleRemote := func(rctx context.Context) (int, error) {
		if sessions == nil {
			return 0, nil
		}
		stale, err := sessions.StaleRecoveryCandidates(rctx)
		if err != nil {
			return 0, err
		}
		recovered := 0
		for _, s := range stale {
			if rctx.Err() != nil {
				break
			}
			done, err := sessions.RecoverStale(rctx, s)
			if err != nil {
				if rctx.Err() == nil {
					logger.Warn("stale run recovery claim pending", "run_id", s.ID, "error", err)
				}
				continue
			}
			if done {
				continue
			}
			if err := finalizeInterrupted(rctx, s, "stale_remote_recovery"); err != nil {
				if rctx.Err() == nil {
					logger.Warn("stale run recovery finish pending", "run_id", s.ID, "error", err)
				}
				continue
			}
			recovered++
		}
		return recovered, nil
	}
	if err := recoverExpired(ctx); err != nil {
		cancel(nil)
		return nil, nil, err
	}
	if sessions == nil {
		if _, err = store.DB.ExecContext(ctx, "UPDATE sessions SET workspace_maintenance=FALSE,workspace_maintenance_actor=NULL"); err != nil {
			cancel(nil)
			return nil, nil, err
		}
	}
	readCompanionWorkspaceFile := func(rctx context.Context, actor, space, sessionID, relPath string) ([]byte, error) {
		if workspaceService == nil || repo == nil {
			return nil, run.ErrUnavailable
		}
		sess, err := repo.RuntimeSession(rctx, actor, space, sessionID)
		if err != nil {
			return nil, err
		}
		if sess.Kind == run.SessionKindBackgroundEpisode && sess.ParentSessionID != "" {
			sess, err = repo.RuntimeSession(rctx, actor, space, sess.ParentSessionID)
			if err != nil {
				return nil, err
			}
		}
		return workspaceService.ReadFileBytes(rctx, actor, sess, relPath, snapshots, 64<<10)
	}
	service = &sessionapp.Service{
		ModelAttempts:       max(1, c.LLM.MaxAttempts),
		ContextExcerptBytes: c.Tools.Output.ContextExcerptBytes,
		ToolPolicy:          policy,
		Repo:                repo,
		Catalog:             catalogue,
		Identity:            auth,
		Content:             content,
		Workspaces:          workspaceService,
		Build:               build,
		Ready:               schedulerService.Ready,
		Notify:              schedulerService.Notify,
		ResolveTools:        mass.DescribeTools,
		PublicURL:           strings.TrimSuffix(c.HTTP.PublicURL, "/"),
		WatcherPreflight: func(pctx context.Context, actor, space, sessionID string, cfg run.HTTPJSONWatcherConfig) (run.WatcherCursorState, error) {
			return attention.PreflightHTTPJSONWatcher(pctx, nil, cfg, func(fctx context.Context, relPath string) ([]byte, error) {
				return readCompanionWorkspaceFile(fctx, actor, space, sessionID, relPath)
			})
		},
	}
	options = &httptransport.RuntimeOptions{Service: service, Repo: repo, UI: &agui.Projector{Repo: repo, Live: live, ResponseText: responseText, ToolState: toolState}, Trace: archive, Workspaces: workspaceService, Snapshots: snapshots, Finisher: finisher, Cancel: supervisorService.Cancel, DiagnosticLog: diagnosticLog}
	options.CreativityAgentID = c.Creativity.AgentID
	options.CreativityAgentSpace = c.Creativity.AgentWorkspaceID
	saveTraces := func(ctx context.Context) map[string][]run.View {
		if err := toolOutputs.RetryUploads(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("tool output upload pending", "error", err)
		}
		if sessions != nil {
			if err := sessions.RetryUploads(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("session upload pending", "error", err)
			}
			return nil
		}
		jobs, err := lease.PendingTraces(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Warn("could not load pending session traces", "error", err)
		}
		// Save all pending runs locally before any network upload. A later
		// failure in one session must not erase an earlier complete batch.
		ready := make(map[string][]run.View)
		for _, job := range jobs {
			store.LiveUI.Finished(job.Run.SpaceID, job.Run.ID)
			jobCtx, stop := context.WithTimeout(ctx, 45*time.Second)
			err := archive.Save(jobCtx, job.Run, job.Failure, job.HasPrevious)
			stop()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("could not save session trace", "run_id", job.Run.ID, "error", err)
				}
				continue
			}
			key := job.Run.SpaceID + "/" + job.Run.SessionID
			ready[key] = append(ready[key], job.Run)
		}
		return ready
	}
	lifecycle = &runtimeLifecycle{lease: lease, supervisor: supervisorService, commandRunner: commandRunner, cancel: func() { cancel(nil) }, saveTraces: saveTraces}
	if diagnosticLog != nil {
		lifecycle.wg.Add(1)
		go func() {
			defer lifecycle.wg.Done()
			diagnosticLog.Run(ctx, lease.Check)
		}()
	}
	if sessions != nil {
		dispatcher := &attention.ScheduleDispatcher{
			Store:   sessions,
			Access:  auth,
			Spawner: service,
			Logger:  logger,
		}
		watcherEngine := &attention.WatcherEngine{
			Store:             sessions,
			Access:            auth,
			Spawner:           service,
			ReadWorkspaceFile: readCompanionWorkspaceFile,
			Logger:            logger,
		}
		lifecycle.wg.Add(2)
		go func() {
			defer lifecycle.wg.Done()
			dispatcher.Run(ctx)
		}()
		go func() {
			defer lifecycle.wg.Done()
			watcherEngine.Run(ctx)
		}()
	}
	lifecycle.wg.Add(2)
	go func() {
		defer lifecycle.wg.Done()
		if err := schedulerService.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			fault(err)
		} else if errors.Is(context.Cause(ctx), context.Canceled) {
			runtimeLogger.Info("run scheduler stopped", "reason", "service_stopping")
		}
	}()
	go func() {
		defer lifecycle.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		lastExpiry := time.Time{}
		lastStaleRecovery := time.Now()
		lastCacheSweep := time.Time{}
		lastSessionSweep := time.Time{}
		sessionSweepInterval := 30 * time.Second
		if c.Runtime.SessionIdleTTL > 0 && c.Runtime.SessionIdleTTL/4 < sessionSweepInterval {
			sessionSweepInterval = max(time.Second, c.Runtime.SessionIdleTTL/4)
		}
		for {
			ready := saveTraces(ctx)
			if sessions != nil && time.Since(lastSessionSweep) >= sessionSweepInterval {
				lastSessionSweep = time.Now()
				sessions.SweepIdleSessions(lastSessionSweep)
			}
			if time.Since(lastCacheSweep) >= 10*time.Minute {
				lastCacheSweep = time.Now()
				toolOutputs.SweepCache(lastCacheSweep)
			}
			for _, runs := range ready {
				jobCtx, stop := context.WithTimeout(ctx, 45*time.Second)
				err := archive.Upload(jobCtx, runs[0].Snapshot)
				if err == nil {
					err = lease.MarkTraceUploaded(jobCtx, runs)
				}
				stop()
				if err != nil && ctx.Err() == nil {
					logger.Warn("session trace upload pending", "session_id", runs[0].SessionID, "error", err)
				}
			}
			if sessions != nil {
				if activeIDs := supervisorService.ActiveIDs(); len(activeIDs) > 0 {
					cmdCtx, stop := context.WithTimeout(ctx, 5*time.Second)
					records, err := store.PollRunCommands(cmdCtx, activeIDs)
					if err != nil {
						if ctx.Err() == nil {
							logger.Warn("run command poll pending", "error", err)
						}
					} else {
						for _, rec := range records {
							var maxSeq uint64
							for _, cmd := range rec.PendingCommands() {
								if cmd.Seq > maxSeq {
									maxSeq = cmd.Seq
								}
								switch cmd.Command {
								case "cancel":
									sessions.MarkLocalCancelRequested(cmdCtx, rec.RunID, cmd.ActorID)
									supervisorService.Cancel(rec.RunID)
								}
							}
							if maxSeq > 0 {
								if ackErr := store.AckRunCommands(cmdCtx, rec.RunID, maxSeq); ackErr != nil && ctx.Err() == nil {
									logger.Warn("run command ack pending", "run_id", rec.RunID, "error", ackErr)
								}
							}
						}
					}
					stop()
				}
			}
			if sessions != nil && time.Since(lastExpiry) >= 5*time.Second {
				lastExpiry = time.Now()
				expCtx, stop := context.WithTimeout(ctx, 15*time.Second)
				resumed, err := sessions.ExpireWaitingRuns(expCtx)
				stop()
				if err != nil && ctx.Err() == nil {
					logger.Warn("waiting run expiry pending", "error", err)
				} else if resumed > 0 {
					schedulerService.Notify()
				}
			}
			if sessions != nil && time.Since(lastStaleRecovery) >= 30*time.Second {
				lastStaleRecovery = time.Now()
				recTimeout := max(30*time.Second, c.Runtime.SnapshotTimeout+15*time.Second)
				recCtx, stop := context.WithTimeout(ctx, recTimeout)
				recovered, err := recoverStaleRemote(recCtx)
				stop()
				if err != nil && ctx.Err() == nil {
					logger.Warn("stale run recovery pending", "error", err)
				} else if recovered > 0 {
					logger.Info("recovered stale remote runs", "count", recovered)
				}
			}
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				store.LiveUI.Expire(now)
			}
		}
	}()
	success = true
	return options, lifecycle, nil
}

type backgroundTaskBridge struct {
	service *sessionapp.Service
	cancel  func(string)
}

func (b backgroundTaskBridge) Spawn(ctx context.Context, parent run.Snapshot, req mass.BackgroundSpawnRequest) (run.EpisodeView, error) {
	return b.service.SpawnBackgroundEpisode(ctx, parent.ActorID, parent.SpaceID, parent.SessionID, sessionapp.SpawnEpisodeInput{
		Title:         req.Title,
		Task:          req.Task,
		Subagent:      req.Subagent,
		CopyWorkspace: req.CopyWorkspace,
	})
}

func (b backgroundTaskBridge) List(ctx context.Context, parent run.Snapshot, status string) ([]run.EpisodeView, error) {
	items, err := b.service.ListEpisodes(ctx, parent.ActorID, parent.SpaceID, parent.SessionID, 20)
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return items, nil
	}
	active := make([]run.EpisodeView, 0, len(items))
	for _, item := range items {
		if !run.Terminal(item.Status) {
			active = append(active, item)
		}
	}
	return active, nil
}

func (b backgroundTaskBridge) Cancel(ctx context.Context, parent run.Snapshot, episodeRunID string) (run.View, error) {
	view, err := b.service.CancelEpisode(ctx, parent.ActorID, parent.SpaceID, parent.SessionID, episodeRunID)
	if err != nil {
		return run.View{}, err
	}
	if b.cancel != nil {
		b.cancel(view.ID)
	}
	return view, nil
}

type companionScheduleBridge struct {
	service *sessionapp.Service
}

func (b companionScheduleBridge) List(ctx context.Context, snap run.Snapshot) ([]run.CompanionSchedule, error) {
	return b.service.ListCompanionSchedules(ctx, snap.ActorID, snap.SpaceID, snap.SessionID)
}

func (b companionScheduleBridge) Create(ctx context.Context, snap run.Snapshot, in run.CompanionScheduleCreateInput) (run.CompanionSchedule, error) {
	return b.service.CreateCompanionSchedule(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, in)
}

func (b companionScheduleBridge) Update(ctx context.Context, snap run.Snapshot, scheduleID string, patch run.CompanionSchedulePatch) (run.CompanionSchedule, error) {
	return b.service.UpdateCompanionSchedule(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, scheduleID, patch)
}

func (b companionScheduleBridge) Delete(ctx context.Context, snap run.Snapshot, scheduleID string) error {
	return b.service.DeleteCompanionSchedule(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, scheduleID)
}

type companionDeliveryBridge struct {
	service *sessionapp.Service
}

func (b companionDeliveryBridge) Deliver(ctx context.Context, snap run.Snapshot, in run.DeliverUpdateInput) (run.DeliverUpdateResult, error) {
	return b.service.DeliverUpdate(ctx, snap, in)
}

type companionWatcherBridge struct {
	service *sessionapp.Service
}

func (b companionWatcherBridge) ListWatchers(ctx context.Context, snap run.Snapshot) ([]run.CompanionWatcher, error) {
	return b.service.ListCompanionWatchers(ctx, snap.ActorID, snap.SpaceID, snap.SessionID)
}

func (b companionWatcherBridge) UpsertWatcher(ctx context.Context, snap run.Snapshot, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error) {
	return b.service.UpsertCompanionWatcher(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, in)
}

func (b companionWatcherBridge) DeleteWatcher(ctx context.Context, snap run.Snapshot, watcherID string) error {
	return b.service.DeleteCompanionWatcher(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, watcherID)
}

func (b companionWatcherBridge) ListWebhooks(ctx context.Context, snap run.Snapshot) ([]run.CompanionWebhook, error) {
	return b.service.ListCompanionWebhooks(ctx, snap.ActorID, snap.SpaceID, snap.SessionID)
}

func (b companionWatcherBridge) CreateWebhook(ctx context.Context, snap run.Snapshot, in run.CompanionWebhookCreateInput) (run.CompanionWebhook, error) {
	return b.service.CreateCompanionWebhook(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, in)
}

func (b companionWatcherBridge) DeleteWebhook(ctx context.Context, snap run.Snapshot, webhookID string) error {
	return b.service.DeleteCompanionWebhook(ctx, snap.ActorID, snap.SpaceID, snap.SessionID, webhookID)
}
