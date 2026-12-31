package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/notify"
	"github.com/imalimin/mass/internal/resource"
)

const (
	MaxActiveEpisodesPerParent = 4
	maxEpisodeTitleBytes       = 120
	maxEpisodeTaskBytes        = 32768
)

var (
	ErrTooManyActiveEpisodes = errors.New("too_many_active_tasks")
	ErrNestedEpisode         = errors.New("nested_episode_forbidden")
)

type CompanionSessionInput struct {
	AgentID            string `json:"agent_id"`
	AgentSourceSpaceID string `json:"agent_source_space_id,omitempty"`
	VersionID          string `json:"version_id,omitempty"`
	Title              string `json:"title,omitempty"`
}

type SpawnEpisodeInput struct {
	Title         string `json:"title"`
	Task          string `json:"task"`
	Subagent      string `json:"subagent,omitempty"`
	CopyWorkspace bool   `json:"copy_workspace,omitempty"`
	ScheduleID    string `json:"-"`
	ConsumeDigest bool   `json:"-"`
	Autonomous    bool   `json:"-"`
}

type companionRepo interface {
	FindCompanionPrimarySession(ctx context.Context, actor, space, agentID string) (string, bool, error)
	ActiveEpisodeCount(ctx context.Context, space, parentSessionID string) (int, error)
	ListEpisodes(ctx context.Context, actor, space, parentSessionID string, limit int) ([]run.EpisodeView, error)
	EpisodeBelongsToParent(ctx context.Context, space, parentSessionID, episodeRunID string) (bool, error)
}

type companionGovernanceRepo interface {
	EnsureCompanionInitialized(ctx context.Context, space, actor, agentID, primarySessionID string) (run.CompanionPolicy, error)
	EnsureCompanionInitializedWithLimit(ctx context.Context, space, actor, agentID, primarySessionID string, defaultMaxTokens *uint64) (run.CompanionPolicy, error)
	GetCompanionPolicy(ctx context.Context, actor, space, sessionID string) (run.CompanionPolicy, error)
	PatchCompanionPolicy(ctx context.Context, actor, space, sessionID string, patch run.CompanionPolicyPatch) (run.CompanionPolicy, error)
	ListCompanionSchedules(ctx context.Context, actor, space, primarySessionID string) ([]run.CompanionSchedule, error)
	CreateCompanionSchedule(ctx context.Context, actor, space, primarySessionID string, in run.CompanionScheduleCreateInput) (run.CompanionSchedule, error)
	UpdateCompanionSchedule(ctx context.Context, actor, space, primarySessionID, scheduleID string, patch run.CompanionSchedulePatch) (run.CompanionSchedule, error)
	DeleteCompanionSchedule(ctx context.Context, actor, space, primarySessionID, scheduleID string) error
	DeliverUpdate(ctx context.Context, snap run.Snapshot, in run.DeliverUpdateInput, emailSender notify.EmailSender, lookupEmail func(context.Context, string) (string, error)) (run.DeliverUpdateResult, error)
}

// GetOrCreateCompanionSession idempotently retrieves or creates the unique
// companion_primary session for (space, actor, agent_id).
func (s *Service) GetOrCreateCompanionSession(ctx context.Context, actor, space string, in CompanionSessionInput) (run.Session, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(in.AgentID) {
		return run.Session{}, identity.ErrInvalid
	}
	if in.AgentSourceSpaceID == space {
		in.AgentSourceSpaceID = ""
	}
	if in.AgentSourceSpaceID != "" && !storage.ValidShortID(in.AgentSourceSpaceID) {
		return run.Session{}, identity.ErrInvalid
	}
	if len(in.Title) > 200 || !utf8.ValidString(in.Title) {
		return run.Session{}, identity.ErrInvalid
	}
	crepo, ok := s.Repo.(companionRepo)
	if !ok {
		return run.Session{}, run.ErrUnavailable
	}
	if existingID, found, err := crepo.FindCompanionPrimarySession(ctx, actor, space, in.AgentID); err != nil {
		return run.Session{}, err
	} else if found {
		sess, err := s.Repo.RuntimeSession(ctx, actor, space, existingID)
		if err != nil {
			return run.Session{}, err
		}
		if gov, ok := s.Repo.(companionGovernanceRepo); ok {
			_, _ = gov.EnsureCompanionInitializedWithLimit(ctx, space, actor, in.AgentID, sess.ID, s.resolveAgentMaxDailyAmbientTokens(ctx, actor, space, sess))
		}
		return sess, nil
	}

	createIn := CreateInput{
		Key:                "companion:" + in.AgentID + ":" + uuid.NewString(),
		AgentID:            in.AgentID,
		AgentSourceSpaceID: in.AgentSourceSpaceID,
		VersionID:          in.VersionID,
		Title:              "个人助理",
		Kind:               run.SessionKindCompanionPrimary,
	}
	sess, err := s.Create(ctx, actor, space, createIn)
	if err != nil {
		return run.Session{}, err
	}
	if gov, ok := s.Repo.(companionGovernanceRepo); ok {
		_, _ = gov.EnsureCompanionInitializedWithLimit(ctx, space, actor, in.AgentID, sess.ID, s.resolveAgentMaxDailyAmbientTokens(ctx, actor, space, sess))
	}
	return sess, nil
}

func (s *Service) resolveAgentMaxDailyAmbientTokens(ctx context.Context, actor, space string, sess run.Session) *uint64 {
	if s == nil || s.Catalog == nil || sess.AgentSourceSpaceID != "" || sess.DefinitionID == "" || sess.VersionID == "" {
		return nil
	}
	ver, err := s.Catalog.Version(ctx, actor, space, "agent", sess.DefinitionID, sess.VersionID)
	if err != nil || ver.Bundle.Config == nil || ver.Bundle.Config.Companion == nil {
		return nil
	}
	return ver.Bundle.Config.Companion.MaxDailyAmbientTokens
}

// GetCompanionPolicy returns the governance policy and daily ambient budget
// for a companion_primary session.
func (s *Service) GetCompanionPolicy(ctx context.Context, actor, space, sessionID string) (run.CompanionPolicy, error) {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return run.CompanionPolicy{}, run.ErrUnavailable
	}
	return gov.GetCompanionPolicy(ctx, actor, space, sessionID)
}

// PatchCompanionPolicy updates mutable fields of a companion_primary session's policy.
func (s *Service) PatchCompanionPolicy(ctx context.Context, actor, space, sessionID string, patch run.CompanionPolicyPatch) (run.CompanionPolicy, error) {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return run.CompanionPolicy{}, run.ErrUnavailable
	}
	return gov.PatchCompanionPolicy(ctx, actor, space, sessionID, patch)
}

// ListCompanionSchedules lists schedules owned by a companion_primary session.
func (s *Service) ListCompanionSchedules(ctx context.Context, actor, space, primarySessionID string) ([]run.CompanionSchedule, error) {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return []run.CompanionSchedule{}, nil
	}
	return gov.ListCompanionSchedules(ctx, actor, space, primarySessionID)
}

// CreateCompanionSchedule creates a schedule on a companion_primary session.
func (s *Service) CreateCompanionSchedule(ctx context.Context, actor, space, primarySessionID string, in run.CompanionScheduleCreateInput) (run.CompanionSchedule, error) {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return run.CompanionSchedule{}, run.ErrUnavailable
	}
	return gov.CreateCompanionSchedule(ctx, actor, space, primarySessionID, in)
}

// UpdateCompanionSchedule updates an existing schedule on a companion_primary session.
func (s *Service) UpdateCompanionSchedule(ctx context.Context, actor, space, primarySessionID, scheduleID string, patch run.CompanionSchedulePatch) (run.CompanionSchedule, error) {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return run.CompanionSchedule{}, run.ErrUnavailable
	}
	return gov.UpdateCompanionSchedule(ctx, actor, space, primarySessionID, scheduleID, patch)
}

// DeleteCompanionSchedule deletes a schedule on a companion_primary session.
func (s *Service) DeleteCompanionSchedule(ctx context.Context, actor, space, primarySessionID, scheduleID string) error {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return run.ErrUnavailable
	}
	return gov.DeleteCompanionSchedule(ctx, actor, space, primarySessionID, scheduleID)
}

type companionWatcherRepo interface {
	ListCompanionWatchersSnapshot(ctx context.Context, actor, space, sessionID, publicURL string) (run.CompanionWatchersSnapshot, error)
	ListCompanionWatchers(ctx context.Context, actor, space, sessionID string) ([]run.CompanionWatcher, error)
	GetCompanionWatcherRawTarget(ctx context.Context, actor, space, sessionID, watcherID string) (string, map[string]string, error)
	UpsertCompanionWatcher(ctx context.Context, actor, space, sessionID string, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error)
	DeleteCompanionWatcher(ctx context.Context, actor, space, sessionID, watcherID string) error
	ListCompanionWebhooks(ctx context.Context, actor, space, sessionID, publicURL string) ([]run.CompanionWebhook, error)
	CreateCompanionWebhook(ctx context.Context, actor, space, sessionID, publicURL string, in run.CompanionWebhookCreateInput) (run.CompanionWebhook, error)
	DeleteCompanionWebhook(ctx context.Context, actor, space, sessionID, webhookID string) error
	EnqueueCompanionWebhookEvent(ctx context.Context, space, actor, webhookID string, rawPayload []byte, now time.Time) (bool, int, error)
}

// ListCompanionWatchersSnapshot returns the read-only watchers and webhooks
// snapshot for a companion_primary session.
func (s *Service) ListCompanionWatchersSnapshot(ctx context.Context, actor, space, primarySessionID string) (run.CompanionWatchersSnapshot, error) {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return run.CompanionWatchersSnapshot{Watchers: []run.CompanionWatcher{}, Webhooks: []run.CompanionWebhook{}}, nil
	}
	return wr.ListCompanionWatchersSnapshot(ctx, actor, space, primarySessionID, s.PublicURL)
}

// ListCompanionWatchers lists watchers for a companion session (or companion-spawned scheduled episode).
func (s *Service) ListCompanionWatchers(ctx context.Context, actor, space, sessionID string) ([]run.CompanionWatcher, error) {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return []run.CompanionWatcher{}, nil
	}
	return wr.ListCompanionWatchers(ctx, actor, space, sessionID)
}

// UpsertCompanionWatcher restores any redacted ("***") or omitted headers when
// updating an existing watcher, runs SSRF + connectivity preflight when enabled,
// and persists the watcher.
func (s *Service) UpsertCompanionWatcher(ctx context.Context, actor, space, sessionID string, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error) {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return run.CompanionWatcher{}, run.ErrUnavailable
	}
	if id := strings.TrimSpace(in.WatcherID); id != "" {
		existingURL, existingHeaders, err := wr.GetCompanionWatcherRawTarget(ctx, actor, space, sessionID, id)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		if len(existingHeaders) > 0 {
			if in.Config.Headers == nil && strings.TrimSpace(in.Config.URL) == strings.TrimSpace(existingURL) {
				in.Config.Headers = existingHeaders
			} else if len(in.Config.Headers) > 0 {
				merged := make(map[string]string, len(in.Config.Headers))
				for k, v := range in.Config.Headers {
					if v == "***" {
						if orig, ok := existingHeaders[k]; ok {
							merged[k] = orig
							continue
						}
					}
					merged[k] = v
				}
				in.Config.Headers = merged
			}
		}
	}
	if err := run.ValidateHTTPJSONWatcherConfig(in.Config); err != nil {
		return run.CompanionWatcher{}, err
	}
	if err := run.ValidateActiveWindow(in.ActiveWindow); err != nil {
		return run.CompanionWatcher{}, err
	}
	enabled := in.Enabled == nil || *in.Enabled
	if enabled && s.WatcherPreflight != nil {
		cursor, err := s.WatcherPreflight(ctx, actor, space, sessionID, in.Config)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		in.CursorState = &cursor
	}
	return wr.UpsertCompanionWatcher(ctx, actor, space, sessionID, in)
}

// DeleteCompanionWatcher removes a watcher.
func (s *Service) DeleteCompanionWatcher(ctx context.Context, actor, space, sessionID, watcherID string) error {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return run.ErrUnavailable
	}
	return wr.DeleteCompanionWatcher(ctx, actor, space, sessionID, watcherID)
}

// ListCompanionWebhooks lists webhooks bound to the companion session.
func (s *Service) ListCompanionWebhooks(ctx context.Context, actor, space, sessionID string) ([]run.CompanionWebhook, error) {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return []run.CompanionWebhook{}, nil
	}
	return wr.ListCompanionWebhooks(ctx, actor, space, sessionID, s.PublicURL)
}

// CreateCompanionWebhook creates a passive webhook bound to the companion session.
func (s *Service) CreateCompanionWebhook(ctx context.Context, actor, space, sessionID string, in run.CompanionWebhookCreateInput) (run.CompanionWebhook, error) {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return run.CompanionWebhook{}, run.ErrUnavailable
	}
	return wr.CreateCompanionWebhook(ctx, actor, space, sessionID, s.PublicURL, in)
}

// DeleteCompanionWebhook deletes a webhook bound to the companion session.
func (s *Service) DeleteCompanionWebhook(ctx context.Context, actor, space, sessionID, webhookID string) error {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return run.ErrUnavailable
	}
	return wr.DeleteCompanionWebhook(ctx, actor, space, sessionID, webhookID)
}

// EnqueueCompanionWebhookEvent validates and buffers a passive webhook POST payload.
func (s *Service) EnqueueCompanionWebhookEvent(ctx context.Context, space, actor, webhookID string, rawPayload []byte) (bool, int, error) {
	wr, ok := s.Repo.(companionWatcherRepo)
	if !ok {
		return false, 0, run.ErrUnavailable
	}
	return wr.EnqueueCompanionWebhookEvent(ctx, space, actor, webhookID, rawPayload, time.Now().UTC())
}

// DeliverUpdate routes a background_episode delivery through the 4-level
// anti-noise gate (urgent/normal/digest/silent) and topic cooldown table.
func (s *Service) DeliverUpdate(ctx context.Context, snap run.Snapshot, in run.DeliverUpdateInput) (run.DeliverUpdateResult, error) {
	gov, ok := s.Repo.(companionGovernanceRepo)
	if !ok {
		return run.DeliverUpdateResult{}, run.ErrUnavailable
	}
	var lookupEmail func(context.Context, string) (string, error)
	if s.Identity != nil {
		lookupEmail = func(ctx context.Context, actorID string) (string, error) {
			u, err := s.Identity.UserByID(ctx, actorID)
			if err != nil {
				return "", err
			}
			return u.Email, nil
		}
	}
	return gov.DeliverUpdate(ctx, snap, in, s.EmailSender, lookupEmail)
}

// ListEpisodes returns background episodes spawned by parentSessionID.
func (s *Service) ListEpisodes(ctx context.Context, actor, space, parentSessionID string, limit int) ([]run.EpisodeView, error) {
	crepo, ok := s.Repo.(companionRepo)
	if !ok {
		return []run.EpisodeView{}, nil
	}
	return crepo.ListEpisodes(ctx, actor, space, parentSessionID, limit)
}

// CancelEpisode cancels a background episode run belonging to parentSessionID.
func (s *Service) CancelEpisode(ctx context.Context, actor, space, parentSessionID, episodeRunID string) (run.View, error) {
	crepo, ok := s.Repo.(companionRepo)
	if !ok {
		return run.View{}, run.ErrUnavailable
	}
	belongs, err := crepo.EpisodeBelongsToParent(ctx, space, parentSessionID, episodeRunID)
	if err != nil {
		return run.View{}, err
	}
	if !belongs {
		return run.View{}, identity.ErrNotFound
	}
	return s.Repo.CancelRuntimeRun(ctx, actor, space, episodeRunID)
}

const backgroundEpisodePlatformSuffix = "\n\n[Background Task Execution Mode] You are executing an asynchronous background task in an isolated session on behalf of the parent conversation. You cannot ask the user interactive questions. Complete the task thoroughly and return a clear, concise final Markdown report containing your verified findings, exact numbers, and any artifact paths. Your final response will be delivered automatically back to the parent conversation (or you may call deliver_update explicitly to control urgency/cooldown)."

const scheduledEpisodePlatformSuffix = "\n\n[Autonomous Background Mode] You were woken autonomously by a companion schedule, watcher, or webhook on behalf of the companion primary conversation. You cannot ask the user interactive questions. Be respectful of the user's attention: use deliver_update to choose the right channel — call deliver_update(level=\"silent\") if there is nothing actionable, deliver_update(level=\"digest\") for non-urgent findings to fold into the next briefing, deliver_update(level=\"normal\") for important updates/briefings, or deliver_update(level=\"urgent\") only for truly time-critical alerts. If you finish without calling deliver_update, this autonomous run stays silent by default."

// SpawnBackgroundEpisode creates an isolated hidden background_episode session
// and enqueues its ambient-lane Run on behalf of parentSessionID.
func (s *Service) SpawnBackgroundEpisode(ctx context.Context, actor, space, parentSessionID string, in SpawnEpisodeInput) (run.EpisodeView, error) {
	in.Title = strings.TrimSpace(in.Title)
	in.Task = strings.TrimSpace(in.Task)
	in.Subagent = strings.TrimSpace(in.Subagent)
	if !storage.ValidShortID(space) || !storage.ValidShortID(parentSessionID) {
		return run.EpisodeView{}, identity.ErrInvalid
	}
	if in.Title == "" || len(in.Title) > maxEpisodeTitleBytes || !utf8.ValidString(in.Title) {
		return run.EpisodeView{}, identity.ErrInvalid
	}
	if in.Task == "" || len(in.Task) > maxEpisodeTaskBytes || !utf8.ValidString(in.Task) {
		return run.EpisodeView{}, identity.ErrInvalid
	}
	crepo, ok := s.Repo.(companionRepo)
	if !ok {
		return run.EpisodeView{}, run.ErrUnavailable
	}
	if err := s.ready(ctx); err != nil {
		return run.EpisodeView{}, err
	}

	parent, err := s.Repo.RuntimeSession(ctx, actor, space, parentSessionID)
	if err != nil {
		return run.EpisodeView{}, err
	}
	if parent.Kind == run.SessionKindBackgroundEpisode {
		return run.EpisodeView{}, ErrNestedEpisode
	}
	parent = s.syncCompanionDefinitionIfNeeded(ctx, actor, space, parent)
	activeCount, err := crepo.ActiveEpisodeCount(ctx, space, parentSessionID)
	if err != nil {
		return run.EpisodeView{}, err
	}
	if activeCount >= MaxActiveEpisodesPerParent {
		return run.EpisodeView{}, ErrTooManyActiveEpisodes
	}

	parentDef, err := s.Definition(ctx, actor, space, parent.DefinitionRef)
	if err != nil {
		return run.EpisodeView{}, err
	}

	epDef := cloneRunDefinition(parentDef)
	epAgentID := parent.DefinitionID
	epVersionID := parent.VersionID
	epVersionLabel := parent.VersionLabel
	epAgentName := parent.AgentName
	epSourceSpace := parent.AgentSourceSpaceID

	// Model & definition resolution precedence:
	// 1. Explicit pre-configured subagent alias -> subagent's own bound definition & model
	// 2. Parent definition's companion.episode_model (when configured)
	// 3. Inherit parent definition's model
	if in.Subagent != "" {
		var matched *run.SubagentDefinition
		for i := range parentDef.Subagents {
			if parentDef.Subagents[i].Alias == in.Subagent {
				matched = &parentDef.Subagents[i]
				break
			}
		}
		if matched == nil {
			return run.EpisodeView{}, identity.ErrNotFound
		}
		epDef.Instructions = matched.Instructions
		epDef.Skills = slicesCloneSkills(matched.Skills)
		epDef.Tools = slicesCloneTools(matched.Tools)
		epDef.Subagents = nil
		epDef.AgentID = matched.AgentID
		epDef.VersionID = matched.VersionID
		epAgentID = matched.AgentID
		epVersionID = matched.VersionID
		epVersionLabel = matched.Version
		if matched.AgentName != "" {
			epAgentName = matched.AgentName
		}
		// Resolve the subagent's own model from its published version when local.
		if epSourceSpace == "" && s.Catalog != nil {
			if subVer, loadErr := s.Catalog.Version(ctx, actor, space, "agent", matched.AgentID, matched.VersionID); loadErr == nil && subVer.Bundle.Model != nil {
				epDef.Model = Model(*subVer.Bundle.Model)
			}
		}
	} else if parentDef.EpisodeModel != nil && parentDef.EpisodeModel.ID != "" {
		epDef.Model = *parentDef.EpisodeModel
	}

	// Prune foreground-only / governance / recursive tools from background_episode
	// and normalize ordering for deterministic cross-episode prefix caching.
	epDef.Subagents = nil
	pruned := make([]run.ToolSpec, 0, len(epDef.Tools))
	for _, t := range epDef.Tools {
		switch t.Name {
		case run.BackgroundTaskTool, run.AskUserTool, run.ScheduleTool, run.WatcherTool, run.SubagentTool, "update_plan":
			continue
		}
		pruned = append(pruned, t)
	}
	slices.SortFunc(pruned, func(a, b run.ToolSpec) int {
		return strings.Compare(a.Name, b.Name)
	})
	epDef.Tools = pruned
	if len(epDef.Skills) > 1 {
		mountNames := run.SkillMountNames(epDef.Skills)
		type skillEntry struct {
			mount string
			skill run.Skill
		}
		entries := make([]skillEntry, len(epDef.Skills))
		for i, sk := range epDef.Skills {
			entries[i] = skillEntry{mount: mountNames[i], skill: sk}
		}
		slices.SortFunc(entries, func(a, b skillEntry) int {
			if c := strings.Compare(a.mount, b.mount); c != 0 {
				return c
			}
			return strings.Compare(a.skill.ID, b.skill.ID)
		})
		for i, e := range entries {
			epDef.Skills[i] = e.skill
		}
	}
	if in.ScheduleID != "" || in.Autonomous {
		epDef.Platform = epDef.Platform + scheduledEpisodePlatformSuffix
	} else {
		epDef.Platform = epDef.Platform + backgroundEpisodePlatformSuffix
	}

	runDef := cloneRunDefinition(epDef)
	if err := s.validateRunModelAndTools(ctx, actor, space, epSourceSpace, &runDef); err != nil {
		return run.EpisodeView{}, err
	}

	sessionID := storage.NewShortID()
	baseSnapshotID := ""
	clonedLiveWorkspace := false
	if in.CopyWorkspace {
		if s.Workspaces != nil {
			cloned, cloneErr := s.Workspaces.CloneLive(ctx, space, parentSessionID, sessionID)
			if cloneErr != nil {
				return run.EpisodeView{}, cloneErr
			}
			clonedLiveWorkspace = cloned
		}
		if !clonedLiveWorkspace && parent.LatestSnapshotID != "" {
			baseSnapshotID = parent.LatestSnapshotID
		}
	}
	cleanupClonedWorkspace := func() {
		if !clonedLiveWorkspace || s.Workspaces == nil {
			return
		}
		s.Workspaces.Forget(space, sessionID)
		if s.Workspaces.Workspaces != nil {
			_ = s.Workspaces.Workspaces.With(context.WithoutCancel(ctx), space, sessionID, func(dir resource.WorkspaceDir) error {
				return dir.Clear(context.WithoutCancel(ctx), nil)
			})
		}
	}

	defRaw, _ := json.Marshal(epDef)
	defObj, err := s.Content.Put(ctx, actor, space, uuid.NewString(), "session.definition", "application/json", bytes.NewReader(defRaw))
	if err != nil {
		cleanupClonedWorkspace()
		return run.EpisodeView{}, err
	}
	defRef := Ref(defObj, "definition")

	msgObj, err := s.Content.Put(ctx, actor, space, uuid.NewString(), "user.message", "text/plain; charset=utf-8", strings.NewReader(in.Task))
	if err != nil {
		cleanupClonedWorkspace()
		return run.EpisodeView{}, err
	}
	msgRefs := []storage.Ref{Ref(msgObj, "content")}

	now := time.Now().UTC().Truncate(time.Microsecond)
	sessionEvent := journal.New(actor, "session.created", "", journal.SessionData{
		Hide:                      true,
		Kind:                      run.SessionKindBackgroundEpisode,
		ParentSessionID:           parentSessionID,
		Interactive:               false,
		InteractionTimeoutSeconds: run.DefaultInteractionTimeoutSeconds,
		SourceSnapshotID:          baseSnapshotID,
		DefinitionRef:             &defRef,
		DefinitionID:              epAgentID,
		VersionID:                 epVersionID,
		VersionLabel:              epVersionLabel,
		Title:                     in.Title,
		AgentSourceSpaceID:        epSourceSpace,
		AgentName:                 epAgentName,
	}, defRef)

	messageEvent := journal.New(actor, "user.message.accepted", "", journal.UserMessageData{
		ID: uuid.NewString(), ContentID: msgObj.ID, Attachments: []run.Attachment{},
	}, msgRefs...)

	runDef.ToolPolicy = s.ToolPolicy
	runDef.ModelAttempts = max(1, s.ModelAttempts)
	stripRunDefinition(&runDef)
	runID := storage.NewShortID()
	if s.Content.Inline == nil {
		runID = uuid.NewString()
	}
	snapshot := run.Snapshot{
		ID:                        runID,
		SpaceID:                   space,
		SessionID:                 sessionID,
		ActorID:                   actor,
		AgentSourceSpaceID:        epSourceSpace,
		DefinitionRef:             defRef,
		UserEventID:               messageEvent.EventID,
		BaseSnapshotID:            baseSnapshotID,
		Definition:                runDef,
		Build:                     s.Build,
		Profile:                   "mass-agui-v1",
		MapperVersion:             1,
		ParserVersion:             1,
		Interactive:               false,
		InteractionTimeoutSeconds: run.DefaultInteractionTimeoutSeconds,
		Hide:                      true,
		Lane:                      run.RunLaneAmbient,
		SessionKind:               run.SessionKindBackgroundEpisode,
		ParentSessionID:           parentSessionID,
		ParentSessionKind:         run.NormalizeSessionKind(parent.Kind),
		ScheduleID:                in.ScheduleID,
		ConsumeDigest:             in.ConsumeDigest,
		Autonomous:                in.Autonomous || in.ScheduleID != "",
		CreatedAt:                 now,
	}
	runEvent := journal.New(actor, "run.created", runID, journal.RunData{Snapshot: &snapshot})
	runEvent.CausationID = messageEvent.EventID

	batch, err := journal.Prepare(actor, journal.Request{
		SpaceID: space, SessionID: sessionID, AppendKey: uuid.NewString(),
		Events: []journal.Proposed{sessionEvent, messageEvent, runEvent},
	})
	if err != nil {
		cleanupClonedWorkspace()
		return run.EpisodeView{}, err
	}
	reqKey := "episode:" + parentSessionID + ":" + uuid.NewString()
	reqDigest := journal.Digest(in)

	var sess run.Session
	var view run.View
	accept := func() error {
		if acceptor, ok := s.Repo.(sessionRunAcceptor); ok {
			var e error
			sess, view, e = acceptor.AcceptSessionRun(ctx, actor, space, reqKey, reqDigest, batch)
			return e
		}
		sid, rid, e := s.Repo.AcceptRuntimeRequest(ctx, actor, space, "session_run", reqKey, reqDigest, batch)
		if e != nil {
			return e
		}
		res, e := s.loadStartedResult(ctx, actor, space, sid, rid)
		sess, view = res.Session, res.Run
		return e
	}
	if epSourceSpace != "" && s.Catalog != nil {
		err = s.Catalog.WithPublicAgent(ctx, epSourceSpace, epAgentID, epVersionID, accept)
	} else {
		err = accept()
	}
	if err != nil {
		cleanupClonedWorkspace()
		return run.EpisodeView{}, err
	}
	if s.Notify != nil {
		s.Notify()
	}
	return run.EpisodeView{
		SessionID:       sess.ID,
		ParentSessionID: parentSessionID,
		RunID:           view.ID,
		Title:           in.Title,
		Status:          view.Status,
		CreatedAt:       sess.CreatedAt,
		UpdatedAt:       sess.UpdatedAt,
	}, nil
}

func slicesCloneSkills(src []run.Skill) []run.Skill {
	out := make([]run.Skill, len(src))
	copy(out, src)
	return out
}

func slicesCloneTools(src []run.ToolSpec) []run.ToolSpec {
	out := make([]run.ToolSpec, len(src))
	copy(out, src)
	return out
}

// Keep catalog import used cleanly even if future refactors simplify lookup.
var _ = catalog.ErrConfig
