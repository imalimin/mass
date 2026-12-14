package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	storearchive "github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/adapter/command"
	einoadapter "github.com/imalimin/mass/internal/adapter/eino"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/runtime/context/planner"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/internal/runtime/control"
	"github.com/imalimin/mass/internal/runtime/executor"
	"github.com/imalimin/mass/internal/runtime/modelgateway"
	"github.com/imalimin/mass/internal/runtime/scheduler"
	"github.com/imalimin/mass/internal/runtime/subagent"
	"github.com/imalimin/mass/internal/runtime/supervisor"
	"github.com/imalimin/mass/internal/runtime/tool/builtin"
	"github.com/imalimin/mass/internal/runtime/tool/dispatcher"
	"github.com/imalimin/mass/internal/runtime/tool/registry"
	"github.com/imalimin/mass/internal/transport/agui"
	httptransport "github.com/imalimin/mass/internal/transport/http"
)

type runtimeLifecycle struct {
	lease         *mariadb.RuntimeLease
	supervisor    *supervisor.Supervisor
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
	tok, revoke, err := auth.IssueRunReadToken(s.SpaceID, s.ActorID)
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
	scheduler.Repository
	supervisor.Coordinator
	RecoveryCandidates(context.Context) ([]run.Snapshot, error)
}

func StartRuntime(parent context.Context, c Config, store *mariadb.Store, auth *identity.Service, catalogue *catalog.Service, content *resource.ContentStore, workspaces resource.Workspaces, snapshots *resource.SnapshotStore, build string, logger *slog.Logger, transport modelgateway.Transport, persisted ...*storearchive.Runtime) (options *httptransport.RuntimeOptions, lifecycle *runtimeLifecycle, err error) {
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
		lease, err = store.OpenRuntimeNode(parent, nodeID)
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
		repo, coordinator, responseText, scope = sessions, sessions, sessions.ResponseText, sessions.Cleanup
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
	registryService := &registry.Registry{}
	workspaceService := &resource.RunWorkspaces{Workspaces: workspaces, Repo: repo, Content: content, Journal: journalService,
		Limits: storage.Limits{MaxArchiveFileBytes: c.Storage.MaxObjectBytes, MaxTotalBytes: c.Storage.MaxWorkspaceBytes}}
	if sessions != nil {
		workspaceService.Iteration = func(ctx context.Context, actor, space, id string, write func(string, []byte) error) (bool, error) {
			session, err := sessions.RuntimeSession(ctx, actor, space, id)
			if err != nil || session.Creativity == nil || session.Creativity.TargetAgentID == "" || session.LatestSnapshotID != "" {
				return false, err
			}
			return true, catalogue.RestoreIteration(ctx, actor, space, *session.Creativity, write)
		}
	}
	finisher := &resource.Finisher{Scope: scope, Content: content, Workspaces: workspaces, Timeout: c.Runtime.SnapshotTimeout, DiagnosticLog: diagnosticLog}
	snapshots.DiagnosticLog = diagnosticLog
	supervisorService := &supervisor.Supervisor{Guard: auth, Coordinator: coordinator, Workspaces: workspaceService, Finisher: finisher, CleanupTimeout: c.Runtime.SnapshotTimeout + 5*time.Second, DiagnosticLog: diagnosticLog}
	schedulerService := &scheduler.Scheduler{Repo: coordinator, Launcher: supervisorService, Logger: logger}
	fault := func(err error) {
		schedulerService.Fault(err)
		cancel(fmt.Errorf("runtime_fault: %w", err))
		supervisorService.Stop()
		logger.Error("runtime stopped; restart required", "code", "runtime_unavailable", "error", err)
	}
	supervisorService.Fault = fault
	if transport == nil {
		transport = &einoadapter.ModelTransport{Timeout: c.LLM.Timeout}
	}
	policy := run.ToolPolicy{Version: "mass-tools-v1", TimeoutMS: c.Tools.Code.Timeout.Milliseconds(), MaxLogBytes: c.Tools.Code.MaxLogBytes}
	if policy.TimeoutMS == 0 {
		policy.TimeoutMS = 5000
	}
	if policy.MaxLogBytes == 0 {
		policy.MaxLogBytes = 65536
	}
	skillCache := &resource.SkillCache{
		Root:               filepath.Join(traceRoot, ".skill-cache"),
		SharedSkillPackage: catalogue.OpenPublicAgentSkillPackage,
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
	commandRunner := command.NewRunner(command.Config{
		WorkspaceRoot:       traceRoot,
		LinuxSandbox:        c.Tools.Command.LinuxSandbox,
		Logger:              logger,
		AndroidNativeLibDir: c.Tools.Command.AndroidVM.NativeLibDir,
		AndroidVMDir:        c.Tools.Command.AndroidVM.VMDir,
		AndroidVMMemoryMB:   c.Tools.Command.AndroidVM.MemoryMB,
		AndroidVMIdle:       c.Tools.Command.AndroidVM.IdleTimeout,
	})
	supervisorService.NewRunner = func(ctx context.Context, s run.Snapshot, started time.Time, missingLocalFiles []string) (supervisor.Runner, error) {
		budget := control.New(s, started)
		budget.DiagnosticContext = ctx
		runJournal, runContent := journalService, content
		if sessions != nil {
			runJournal, runContent = sessions.RunServices(s, content)
		}
		subagentExcerptBytes := run.SubagentResultExcerptBytes(c.Runtime.Subagent.MaxSummaryTokens)
		contextExcerptBytes := c.Tools.Output.ContextExcerptBytes
		var archiveMu sync.Mutex
		var archives []run.SpilledOutput
		onArchive := func(sp run.SpilledOutput) {
			archiveMu.Lock()
			defer archiveMu.Unlock()
			archives = append(archives, sp)
		}
		newPlanner := func(j *journal.Journal, cstore *resource.ContentStore, lookup func(string, string) json.RawMessage) *planner.Planner {
			return &planner.Planner{
				Journal: j, Content: cstore, Tools: registryService,
				ToolOutputs: toolOutputs, EmergencyTargetPercent: c.Runtime.Context.EmergencyTargetPercent, OnArchive: onArchive,
				Projector: &projector.Projector{
					Content: cstore, ToolResult: lookup, MissingLocalFiles: missingLocalFiles,
					ExcerptBytes: contextExcerptBytes, SubagentExcerptBytes: subagentExcerptBytes,
				},
			}
		}
		contextPlanner := newPlanner(runJournal, runContent, toolResult)
		var credentials modelgateway.Credentials = auth
		if s.AgentSourceSpaceID != "" {
			credentials = identity.SharedRunCredentials{Identity: auth, Run: s}
		}
		gateway := &modelgateway.Gateway{Journal: runJournal, Content: runContent, Transport: transport, Credentials: credentials, Control: budget, Trace: recorder, Delta: store.LiveUI.Delta}
		fileService := &resource.FileService{
			Workspaces:       workspaces,
			Content:          runContent,
			Skills:           skillCache,
			ToolOutputs:      toolOutputs,
			ReadPreviewBytes: contextExcerptBytes,
			InlineBytes:      c.Tools.Output.InlineBytes,
			MaxBytes:         1 << 20,
			Limits:           storage.Limits{MaxArchiveFileBytes: c.Storage.MaxObjectBytes, MaxTotalBytes: c.Storage.MaxWorkspaceBytes},
			Check:            func(ctx context.Context, _ run.Snapshot) error { return budget.Check(ctx) },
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
			Check:            func(ctx context.Context, _ run.Snapshot) error { return budget.Check(ctx) },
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
		var buildChildFactory func(*control.Control) func(subagent.ChildSpec) (subagent.ChildRunner, error)
		buildChildFactory = func(parentBudget *control.Control) func(subagent.ChildSpec) (subagent.ChildRunner, error) {
			return func(spec subagent.ChildSpec) (subagent.ChildRunner, error) {
				childBudget := parentBudget.SpawnChild(spec.SubagentID, spec.Snapshot.Definition.MaxSteps)
				childBudget.DiagnosticContext = spec.Context
				toolLookup := spec.ToolResult
				if toolLookup == nil {
					toolLookup = spec.Recorder.ToolResult
				}
				childPlanner := newPlanner(spec.Journal, spec.Content, toolLookup)
				childGateway := &modelgateway.Gateway{
					Journal:     spec.Journal,
					Content:     spec.Content,
					Transport:   transport,
					Credentials: credentials,
					Control:     childBudget,
					Trace:       spec.Recorder,
				}
				obsModel := &observedChildModel{inner: childGateway, onModel: spec.OnModel}
				var nested builtin.Subagent
				if spec.NewNested != nil {
					nested = spec.NewNested(childBudget, buildChildFactory(childBudget))
				}
				childDispatcher := &dispatcher.Dispatcher{
					Registry: registryService,
					Handler:  &builtin.Handler{Files: fileService, Command: commands, Journal: spec.Journal, Compactor: childPlanner, Subagent: nested, Web: webService},
					Control:  childBudget,
					Journal:  spec.Journal,
					Trace:    spec.Recorder,
				}
				return &executor.Executor{
					Planner: childPlanner,
					Model:   obsModel,
					Tools:   &observedChildTools{inner: childDispatcher, onStart: spec.OnToolStart, onDone: spec.OnToolDone},
					Control: childBudget,
				}, nil
			}
		}
		var historyLoader subagent.HistoryLoader
		if sessions != nil {
			historyLoader = sessions
		}
		subRunner := &subagent.Runner{
			RootRunID:        s.ID,
			Depth:            0,
			MaxDepth:         max(1, c.Runtime.Subagent.MaxDepth),
			MaxSummaryTokens: c.Runtime.Subagent.MaxSummaryTokens,
			ExcerptBytes:     contextExcerptBytes,
			Tools:            registryService,
			Content:          runContent,
			Budget:           budget,
			ParentRecorder:   recorder,
			History:          historyLoader,
			NewChild:         buildChildFactory(budget),
			OnProgress: func(p run.SubagentProgress) {
				if live != nil {
					live.Subagent(s.SpaceID, s.ID, p)
				}
				if sessions != nil {
					sessions.SyncStepProgress(ctx, s.ActorID, s.SpaceID, s.ID)
				}
			},
		}
		tools := &dispatcher.Dispatcher{Registry: registryService, Handler: &builtin.Handler{Files: fileService, Command: commands, Journal: runJournal, Compactor: contextPlanner, Subagent: subRunner, Web: webService}, Control: budget, Journal: runJournal, Trace: recorder}
		return &executor.Executor{Planner: contextPlanner, Model: gateway, Tools: tools, Control: budget}, nil
	}
	finalizeInterrupted := func(rctx context.Context, s run.Snapshot, reason string) error {
		plan := run.CleanupPlan{Outcome: run.Outcome{Status: "failed", Error: "interrupted"}, At: time.Now().UTC().Truncate(time.Microsecond), WorkspaceReady: false}
		diagnostic.Record(diagnostic.WithRun(rctx, diagnosticLog, s), "warn", "run.interrupted", "reason=%s state=running", reason)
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
	service := &sessionapp.Service{ModelAttempts: max(1, c.LLM.MaxAttempts), ContextExcerptBytes: c.Tools.Output.ContextExcerptBytes, ToolPolicy: policy, Repo: repo, Catalog: catalogue, Identity: auth, Content: content, Workspaces: workspaceService, Build: build, Ready: schedulerService.Ready, Notify: schedulerService.Notify, ResolveTools: registryService.Describe}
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
	lifecycle.wg.Add(2)
	go func() {
		defer lifecycle.wg.Done()
		if err := schedulerService.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			fault(err)
		}
	}()
	go func() {
		defer lifecycle.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		lastExpiry := time.Time{}
		lastStaleRecovery := time.Now()
		lastCacheSweep := time.Time{}
		for {
			ready := saveTraces(ctx)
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

type observedChildModel struct {
	inner   executor.ModelCaller
	onModel func(purpose string, reply run.Reply)
}

func (m *observedChildModel) Call(ctx context.Context, s run.Snapshot, p run.Prepared) (run.Reply, error) {
	reply, err := m.inner.Call(ctx, s, p)
	if err == nil && m.onModel != nil {
		m.onModel(p.Spec.Purpose, reply)
	}
	return reply, err
}

type observedChildTools struct {
	inner   executor.ToolDispatcher
	onStart func(name string)
	onDone  func(call run.Call)
}

func (t *observedChildTools) DispatchAndRecord(ctx context.Context, s run.Snapshot, call run.Call) error {
	if t.onStart != nil {
		t.onStart(call.Name)
	}
	err := t.inner.DispatchAndRecord(ctx, s, call)
	if t.onDone != nil {
		t.onDone(call)
	}
	return err
}
