// Package session accepts requests by committing facts; it never executes runs.
package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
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

type Repository interface {
	RegisterAttachment(context.Context, string, string, run.Attachment) error
	RuntimeAttachment(context.Context, string, string, string, string) (run.Attachment, error)
	FindRuntimeRequest(context.Context, string, string, string, string, string) (string, string, bool, error)
	AcceptRuntimeRequest(context.Context, string, string, string, string, string, journal.Batch) (string, string, error)
	RuntimeSession(context.Context, string, string, string) (run.Session, error)
	RuntimeSessions(context.Context, string, string, string, identity.Query) ([]run.Session, error)
	RuntimeRun(context.Context, string, string, string) (run.View, error)
	RuntimeMessages(context.Context, string, string, string, int64, int) ([]run.MessageView, error)
	CancelRuntimeRun(context.Context, string, string, string) (run.View, error)
	AnswerRuntimeRun(context.Context, string, string, string, string, string, run.AnswerInput) (run.View, error)
	RuntimeArtifacts(context.Context, string, string, string) ([]run.Artifact, error)
	RuntimeArtifact(context.Context, string, string, string) (run.Artifact, error)
}
type Service struct {
	ModelAttempts       int
	ContextExcerptBytes int
	ToolPolicy          run.ToolPolicy
	ResolveTools        func([]run.ToolSpec) ([]run.ToolSpec, error)
	Repo                Repository
	Catalog             *catalog.Service
	Identity            *identity.Service
	Content             *resource.ContentStore
	Workspaces          *resource.RunWorkspaces
	EmailSender         notify.EmailSender
	PublicURL           string
	WatcherPreflight    func(ctx context.Context, actor, space, sessionID string, cfg run.HTTPJSONWatcherConfig) (run.WatcherCursorState, error)
	Build               string
	Ready               func(context.Context) error
	Notify              func()
}
type CreateInput struct {
	AgentSourceSpaceID        string           `json:"agent_source_space_id,omitempty"`
	Creativity                *run.Creativity  `json:"-"`
	Hide                      bool             `json:"hide,omitempty"`
	Kind                      string           `json:"-"`
	ParentSessionID           string           `json:"-"`
	Interactive               *bool            `json:"interactive,omitempty"`
	InteractionTimeoutSeconds int              `json:"interaction_timeout_seconds,omitempty"`
	Key                       string           `json:"idempotency_key"`
	AgentID                   string           `json:"agent_id"`
	VersionID                 string           `json:"version_id"`
	SourceSnapshotID          string           `json:"source_workspace_snapshot_id"`
	Title                     string           `json:"title"`
	ExpectedDraftRevision     int64            `json:"expected_draft_revision,omitempty"`
	ExpectedSkillDrafts       map[string]int64 `json:"-"`
}
type SubmitInput struct {
	Key                       string   `json:"idempotency_key"`
	Text                      string   `json:"text"`
	Attachments               []string `json:"attachment_ids,omitempty"`
	Interactive               *bool    `json:"interactive,omitempty"`
	InteractionTimeoutSeconds int      `json:"interaction_timeout_seconds,omitempty"`
}

type StartInput struct {
	CreateInput
	Text string `json:"text"`
}

type StartResult struct {
	Session run.Session `json:"session"`
	Run     run.View    `json:"run"`
}

type sessionRunAcceptor interface {
	AcceptSessionRun(context.Context, string, string, string, string, journal.Batch) (run.Session, run.View, error)
}

type sessionDeleter interface {
	DeleteRuntimeSession(context.Context, string, string, string) ([]string, error)
}

type modelWithSecretReader interface {
	ModelWithSecret(context.Context, string, string, string) (identity.Model, error)
}

type resolvedCreate struct {
	definition    run.Definition
	refs          []storage.Ref
	agentName     string
	versionLabel  string
	draftRevision int64
	draftPackages []run.DraftSkillPackage
	shared        bool
}

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func ValidRequestKey(key string) bool { return keyPattern.MatchString(key) }

func Ref(o storage.Object, role string) storage.Ref {
	return storage.Ref{Role: role, ObjectID: o.ID, SHA256: o.SHA256}
}
func (s *Service) ready(ctx context.Context) error {
	if s.Ready != nil {
		return s.Ready(ctx)
	}
	return nil
}
func (s *Service) validateCreateInput(space string, in *CreateInput) (shared, draftRequested bool, err error) {
	if in.AgentSourceSpaceID == space {
		in.AgentSourceSpaceID = ""
	}
	shared = in.AgentSourceSpaceID != ""
	draftRequested = in.VersionID == catalog.Latest
	if (draftRequested && (shared || s.Content.Inline == nil || in.Creativity != nil)) || in.ExpectedDraftRevision < 0 || (in.ExpectedDraftRevision != 0 && !draftRequested) {
		return false, false, identity.ErrInvalid
	}
	if shared && (!storage.ValidShortID(in.AgentSourceSpaceID) || in.VersionID != "" || in.SourceSnapshotID != "") {
		return false, false, identity.ErrInvalid
	}
	if shared && s.Content.Inline == nil {
		return false, false, catalog.ErrAgentNotPublic
	}
	if s.Content.Inline != nil && in.SourceSnapshotID != "" {
		return false, false, identity.ErrInvalid
	}
	if !ValidRequestKey(in.Key) || !storage.ValidShortID(in.AgentID) || len(in.Title) > 200 || !utf8.ValidString(in.Title) || (in.VersionID != "" && !draftRequested && !storage.ValidID(in.VersionID)) || (in.SourceSnapshotID != "" && !storage.ValidID(in.SourceSnapshotID)) {
		return false, false, identity.ErrInvalid
	}
	if in.InteractionTimeoutSeconds < 0 || in.InteractionTimeoutSeconds > run.MaxInteractionTimeoutSeconds {
		return false, false, identity.ErrInvalid
	}
	return shared, draftRequested, nil
}

func (s *Service) resolveCreateDefinition(ctx context.Context, actor, space string, in *CreateInput, shared, draftRequested bool) (resolvedCreate, error) {
	var err error
	if in.Creativity != nil && in.Creativity.TargetAgentID != "" {
		if s.Content.Inline == nil || !storage.ValidShortID(in.Creativity.TargetAgentID) {
			return resolvedCreate{}, identity.ErrInvalid
		}
		in.Creativity, err = s.Catalog.ResolveIteration(ctx, actor, space, in.Creativity.TargetAgentID)
		if err != nil {
			return resolvedCreate{}, err
		}
	}
	var agentName string
	var version catalog.Version
	var boundSkills []catalog.Bundle
	var boundPublicSubagents []catalog.PublicSubagent
	var draftRevision int64
	var draftPackages []run.DraftSkillPackage
	if shared {
		publicAgent, loadErr := s.Catalog.LoadPublicAgent(ctx, in.AgentSourceSpaceID, in.AgentID)
		if loadErr != nil {
			return resolvedCreate{}, loadErr
		}
		agentName, version, boundSkills, boundPublicSubagents = publicAgent.Name, publicAgent.Version, publicAgent.Skills, publicAgent.Subagents
	} else if draftRequested {
		var selection catalog.DraftAgentSelection
		selection, boundSkills, draftPackages, err = s.Catalog.LoadDraftAgent(ctx, actor, space, in.AgentID, in.ExpectedDraftRevision, in.ExpectedSkillDrafts)
		if err != nil {
			return resolvedCreate{}, err
		}
		version, draftRevision = selection.Version, selection.Revision
		if draftRevision > 0 {
			agentName = version.Bundle.Name
		}
	} else {
		version, err = s.localAgentVersion(ctx, actor, space, *in)
		if err != nil {
			return resolvedCreate{}, err
		}
	}
	if version.Archived || in.Creativity != nil && version.Debug || version.Bundle.Config == nil || version.Bundle.Model == nil {
		return resolvedCreate{}, catalog.ErrConfig
	}
	b := version.Bundle
	c := b.Config
	c.Context.Normalize()
	d := run.Definition{VersionID: version.ID, AgentID: in.AgentID, Debug: version.Debug, PlatformVersion: run.PlatformVersion, Platform: run.FormatPlatformInstructions(s.ContextExcerptBytes), Instructions: b.Document.Markdown, Skills: []run.Skill{}, Model: Model(*b.Model), Tools: []run.ToolSpec{}, Compression: c.Context.Compression, MaxInputTokens: c.Context.MaxInputTokens, OutputTokens: c.Context.MaxTokens, MaxSteps: c.Limits.MaxSteps, TimeoutSeconds: c.Limits.TimeoutSeconds}
	if b.EpisodeModel != nil {
		epModel := Model(*b.EpisodeModel)
		d.EpisodeModel = &epModel
	}
	var refs []storage.Ref
	if !shared && draftRevision == 0 {
		refs = append(refs, storage.Ref{Role: "agent_version", ObjectID: version.ContentID, SHA256: version.SHA256})
	}
	for i, binding := range b.Bindings {
		var skillBundle catalog.Bundle
		if shared || draftRevision > 0 {
			skillBundle = boundSkills[i]
		} else {
			skill, err := s.Catalog.Version(ctx, actor, space, "skill", binding.SkillID, binding.VersionID)
			if err != nil {
				return resolvedCreate{}, err
			}
			if skill.SHA256 != binding.SHA256 {
				return resolvedCreate{}, storage.ErrIntegrity
			}
			skillBundle = skill.Bundle
			refs = append(refs, storage.Ref{Role: "skill_version", Ordinal: i, ObjectID: skill.ContentID, SHA256: skill.SHA256})
		}
		resources := []run.SkillResource{}
		for _, a := range skillBundle.Document.Assets {
			resources = append(resources, run.SkillResource{Path: a.Path, ObjectID: a.ObjectID, SHA256: a.SHA256, Size: a.Size, MediaType: a.MediaType, Package: a.Package})
		}
		objectID := skillBundle.PackageObjectID
		d.Skills = append(d.Skills, run.Skill{
			Resources:   resources,
			ID:          binding.SkillID,
			Name:        skillBundle.Name,
			Description: catalog.ExtractSkillDescription(skillBundle.Document.Markdown),
			ObjectID:    objectID,
			VersionID:   binding.VersionID,
			Version:     binding.Version,
			SHA256:      binding.SHA256,
			Markdown:    skillBundle.Document.Markdown,
		})
	}
	if s.Catalog != nil {
		builtinSkills, err := s.Catalog.EnabledBuiltinSkills(ctx, actor, space)
		if err != nil {
			return resolvedCreate{}, err
		}
		if len(builtinSkills) > 0 {
			boundNames := make(map[string]bool, len(d.Skills))
			for _, existing := range d.Skills {
				boundNames[existing.Name] = true
			}
			for _, bs := range builtinSkills {
				if boundNames[bs.Name] {
					continue
				}
				boundNames[bs.Name] = true
				d.Skills = append(d.Skills, bs)
			}
		}
	}
	for _, name := range c.Tools {
		d.Tools = append(d.Tools, run.ToolSpec{Name: name, Version: "1"})
	}
	if len(b.SubagentBindings) > 0 {
		d.Subagents = make([]run.SubagentDefinition, 0, len(b.SubagentBindings))
		for i, sub := range b.SubagentBindings {
			var subVer catalog.Version
			var subSkillBundles []catalog.Bundle
			if shared {
				subVer = boundPublicSubagents[i].Version
				subSkillBundles = boundPublicSubagents[i].Skills
			} else {
				loaded, loadErr := s.Catalog.Version(ctx, actor, space, "agent", sub.AgentID, sub.VersionID)
				if loadErr != nil {
					return resolvedCreate{}, loadErr
				}
				if loaded.SHA256 != sub.SHA256 || loaded.Bundle.Config == nil {
					return resolvedCreate{}, storage.ErrIntegrity
				}
				subVer = loaded
			}
			subSkills := make([]run.Skill, 0, len(subVer.Bundle.Bindings))
			for j, sb := range subVer.Bundle.Bindings {
				var skillBundle catalog.Bundle
				if shared {
					skillBundle = subSkillBundles[j]
				} else {
					sk, skErr := s.Catalog.Version(ctx, actor, space, "skill", sb.SkillID, sb.VersionID)
					if skErr != nil {
						return resolvedCreate{}, skErr
					}
					if sk.SHA256 != sb.SHA256 {
						return resolvedCreate{}, storage.ErrIntegrity
					}
					skillBundle = sk.Bundle
				}
				resources := make([]run.SkillResource, 0, len(skillBundle.Document.Assets))
				for _, a := range skillBundle.Document.Assets {
					resources = append(resources, run.SkillResource{Path: a.Path, ObjectID: a.ObjectID, SHA256: a.SHA256, Size: a.Size, MediaType: a.MediaType, Package: a.Package})
				}
				subSkills = append(subSkills, run.Skill{
					Resources:   resources,
					ID:          sb.SkillID,
					Name:        skillBundle.Name,
					Description: catalog.ExtractSkillDescription(skillBundle.Document.Markdown),
					ObjectID:    skillBundle.PackageObjectID,
					VersionID:   sb.VersionID,
					Version:     sb.Version,
					SHA256:      sb.SHA256,
					Markdown:    skillBundle.Document.Markdown,
				})
			}
			subTools := make([]run.ToolSpec, 0, len(subVer.Bundle.Config.Tools))
			for _, name := range subVer.Bundle.Config.Tools {
				subTools = append(subTools, run.ToolSpec{Name: name, Version: "1"})
			}
			d.Subagents = append(d.Subagents, run.SubagentDefinition{
				Alias:        sub.Alias,
				AgentID:      sub.AgentID,
				AgentName:    subVer.Bundle.Name,
				VersionID:    sub.VersionID,
				Version:      sub.Version,
				SHA256:       sub.SHA256,
				Description:  sub.Description,
				Instructions: subVer.Bundle.Document.Markdown,
				Skills:       subSkills,
				Tools:        subTools,
			})
		}
	}
	if shared {
		d.Model.Endpoint = ""
		if d.EpisodeModel != nil {
			d.EpisodeModel.Endpoint = ""
		}
	}
	return resolvedCreate{
		definition:    d,
		refs:          refs,
		agentName:     agentName,
		versionLabel:  version.Label,
		draftRevision: draftRevision,
		draftPackages: draftPackages,
		shared:        shared,
	}, nil
}

func (s *Service) Create(ctx context.Context, actor, space string, in CreateInput) (run.Session, error) {
	shared, draftRequested, err := s.validateCreateInput(space, &in)
	if err != nil {
		return run.Session{}, err
	}
	digest := journal.Digest(in)
	if in.Creativity != nil {
		digest = journal.Digest(struct {
			CreateInput
			Creativity *run.Creativity `json:"creativity"`
		}{in, in.Creativity})
	}
	id, _, found, err := s.Repo.FindRuntimeRequest(ctx, actor, space, "session", in.Key, digest)
	if err != nil {
		return run.Session{}, err
	}
	if found {
		return s.Repo.RuntimeSession(ctx, actor, space, id)
	}
	if err = s.ready(ctx); err != nil {
		return run.Session{}, err
	}
	resolved, err := s.resolveCreateDefinition(ctx, actor, space, &in, shared, draftRequested)
	if err != nil {
		return run.Session{}, err
	}
	accept := func() error {
		var acceptErr error
		id, acceptErr = s.acceptSession(ctx, actor, space, in, resolved.definition, resolved.refs, resolved.agentName, resolved.versionLabel, digest, resolved.draftRevision, resolved.draftPackages)
		return acceptErr
	}
	if shared {
		err = s.Catalog.WithPublicAgent(ctx, in.AgentSourceSpaceID, in.AgentID, resolved.definition.VersionID, accept)
	} else {
		err = accept()
	}
	if err != nil {
		return run.Session{}, err
	}
	return s.Repo.RuntimeSession(ctx, actor, space, id)
}

func (s *Service) CreateAndSubmit(ctx context.Context, actor, space string, in StartInput) (StartResult, error) {
	shared, draftRequested, err := s.validateCreateInput(space, &in.CreateInput)
	if err != nil {
		return StartResult{}, err
	}
	if len(in.Text) > 256<<10 || !utf8.ValidString(in.Text) || strings.TrimSpace(in.Text) == "" {
		return StartResult{}, identity.ErrInvalid
	}
	digest := journal.Digest(in)
	if in.Creativity != nil {
		digest = journal.Digest(struct {
			StartInput
			Creativity *run.Creativity `json:"creativity"`
		}{in, in.Creativity})
	}
	sessionID, runID, found, err := s.Repo.FindRuntimeRequest(ctx, actor, space, "session_run", in.Key, digest)
	if err != nil {
		return StartResult{}, err
	}
	if found {
		return s.loadStartedResult(ctx, actor, space, sessionID, runID)
	}
	if err = s.ready(ctx); err != nil {
		return StartResult{}, err
	}
	resolved, err := s.resolveCreateDefinition(ctx, actor, space, &in.CreateInput, shared, draftRequested)
	if err != nil {
		return StartResult{}, err
	}
	runDef := cloneRunDefinition(resolved.definition)
	if err := s.validateRunModelAndTools(ctx, actor, space, in.AgentSourceSpaceID, &runDef); err != nil {
		return StartResult{}, err
	}
	var result StartResult
	accept := func() error {
		var acceptErr error
		result, acceptErr = s.acceptSessionAndRun(ctx, actor, space, in, resolved, runDef, digest)
		return acceptErr
	}
	if shared {
		err = s.Catalog.WithPublicAgent(ctx, in.AgentSourceSpaceID, in.AgentID, resolved.definition.VersionID, accept)
	} else {
		err = accept()
	}
	if err != nil {
		return StartResult{}, err
	}
	if err := s.PrepareIteration(ctx, actor, result.Session); err != nil {
		return StartResult{}, err
	}
	if s.Notify != nil {
		s.Notify()
	}
	return result, nil
}

func (s *Service) loadStartedResult(ctx context.Context, actor, space, sessionID, runID string) (StartResult, error) {
	sess, err := s.Repo.RuntimeSession(ctx, actor, space, sessionID)
	if err != nil {
		return StartResult{}, err
	}
	var view run.View
	if runID != "" {
		view, err = s.Repo.RuntimeRun(ctx, actor, space, runID)
	} else if lastReader, ok := s.Repo.(interface {
		RuntimeLastRun(context.Context, string, string, string) (run.View, error)
	}); ok {
		view, err = lastReader.RuntimeLastRun(ctx, actor, space, sessionID)
	} else {
		return StartResult{}, identity.ErrNotFound
	}
	if err != nil {
		return StartResult{}, err
	}
	return StartResult{Session: sess, Run: view}, nil
}

func cloneRunDefinition(d run.Definition) run.Definition {
	out := d
	out.Tools = slices.Clone(d.Tools)
	out.Skills = slices.Clone(d.Skills)
	if len(d.Subagents) > 0 {
		out.Subagents = make([]run.SubagentDefinition, len(d.Subagents))
		for i, sub := range d.Subagents {
			sub.Skills = slices.Clone(sub.Skills)
			sub.Tools = slices.Clone(sub.Tools)
			out.Subagents[i] = sub
		}
	}
	return out
}

func stripRunDefinition(d *run.Definition) {
	d.Instructions = ""
	d.Platform = ""
	for i := range d.Skills {
		d.Skills[i].Markdown = ""
		// The fixed version inventory is retained in the immutable definition and
		// session.created references, rather than duplicated in the bounded event.
		d.Skills[i].Resources = nil
	}
	for i := range d.Subagents {
		d.Subagents[i].Instructions = ""
		for j := range d.Subagents[i].Skills {
			d.Subagents[i].Skills[j].Markdown = ""
			d.Subagents[i].Skills[j].Resources = nil
		}
	}
}

func (s *Service) acceptSessionAndRun(ctx context.Context, actor, space string, in StartInput, resolved resolvedCreate, runDef run.Definition, digest string) (StartResult, error) {
	defRaw, _ := json.Marshal(resolved.definition)
	defObj, err := s.Content.Put(ctx, actor, space, uuid.NewString(), "session.definition", "application/json", bytes.NewReader(defRaw))
	if err != nil {
		return StartResult{}, err
	}
	defRef := Ref(defObj, "definition")
	refs := append(slices.Clone(resolved.refs), defRef)

	msgObj, err := s.Content.Put(ctx, actor, space, uuid.NewString(), "user.message", "text/plain; charset=utf-8", strings.NewReader(in.Text))
	if err != nil {
		return StartResult{}, err
	}
	msgRefs := []storage.Ref{Ref(msgObj, "content")}

	sessionID := storage.NewShortID()
	interactive := true
	if in.Interactive != nil {
		interactive = *in.Interactive
	}
	timeoutSec := in.InteractionTimeoutSeconds
	if timeoutSec == 0 {
		timeoutSec = run.DefaultInteractionTimeoutSeconds
	}
	sessionEvent := journal.New(actor, "session.created", "", journal.SessionData{
		Hide: in.Hide, Kind: run.NormalizeSessionKind(in.Kind), ParentSessionID: in.ParentSessionID,
		Interactive: interactive, InteractionTimeoutSeconds: timeoutSec,
		Creativity: in.Creativity, SourceSnapshotID: in.SourceSnapshotID,
		DefinitionRef: &defRef, DefinitionID: in.AgentID, VersionID: resolved.definition.VersionID,
		VersionLabel: resolved.versionLabel, Title: in.Title,
		AgentSourceSpaceID: in.AgentSourceSpaceID, AgentName: resolved.agentName,
		DraftRevision: resolved.draftRevision, DraftSkillPackages: resolved.draftPackages,
	}, refs...)

	messageEvent := journal.New(actor, "user.message.accepted", "", journal.UserMessageData{
		ID: uuid.NewString(), ContentID: msgObj.ID, Attachments: []run.Attachment{},
	}, msgRefs...)

	runDef.ToolPolicy = s.ToolPolicy
	runDef.ModelAttempts = max(1, s.ModelAttempts)
	stripRunDefinition(&runDef)
	runID := uuid.NewString()
	if s.Content.Inline != nil {
		runID = storage.NewShortID()
	}
	snapshot := run.Snapshot{
		ID: runID, SpaceID: space, SessionID: sessionID, ActorID: actor,
		AgentSourceSpaceID: in.AgentSourceSpaceID,
		DefinitionRef:      defRef, UserEventID: messageEvent.EventID,
		BaseSnapshotID: in.SourceSnapshotID, Definition: runDef, Build: s.Build,
		Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1,
		Interactive: interactive, InteractionTimeoutSeconds: timeoutSec,
		Hide:            in.Hide,
		Lane:            run.RunLaneInteractive,
		SessionKind:     run.NormalizeSessionKind(in.Kind),
		ParentSessionID: in.ParentSessionID,
		CreatedAt:       time.Now().UTC().Truncate(time.Microsecond),
	}
	runEvent := journal.New(actor, "run.created", runID, journal.RunData{Snapshot: &snapshot})
	runEvent.CausationID = messageEvent.EventID

	batch, err := journal.Prepare(actor, journal.Request{
		SpaceID: space, SessionID: sessionID, AppendKey: uuid.NewString(),
		Events: []journal.Proposed{sessionEvent, messageEvent, runEvent},
	})
	if err != nil {
		return StartResult{}, err
	}
	if acceptor, ok := s.Repo.(sessionRunAcceptor); ok {
		sess, view, err := acceptor.AcceptSessionRun(ctx, actor, space, in.Key, digest, batch)
		if err != nil {
			return StartResult{}, err
		}
		return StartResult{Session: sess, Run: view}, nil
	}
	committedSession, committedRun, err := s.Repo.AcceptRuntimeRequest(ctx, actor, space, "session_run", in.Key, digest, batch)
	if err != nil {
		return StartResult{}, err
	}
	return s.loadStartedResult(ctx, actor, space, committedSession, committedRun)
}

func (s *Service) localAgentVersion(ctx context.Context, actor, space string, in CreateInput) (catalog.Version, error) {
	draft, err := s.Catalog.Repo.CatalogDraft(ctx, actor, space, "agent", in.AgentID)
	if err != nil {
		return catalog.Version{}, err
	}
	if draft.Archived {
		return catalog.Version{}, catalog.ErrConfig
	}
	versionID := in.VersionID
	if versionID == "" {
		latest, _, err := s.Catalog.Repo.LatestFormalVersion(ctx, actor, space, "agent", in.AgentID)
		if err != nil {
			return catalog.Version{}, err
		}
		versionID = latest.ID
	}
	if versionID == "" {
		return catalog.Version{}, catalog.ErrConfig
	}
	return s.Catalog.Version(ctx, actor, space, "agent", in.AgentID, versionID)
}

func (s *Service) acceptSession(ctx context.Context, actor, space string, in CreateInput, d run.Definition, refs []storage.Ref, agentName, versionLabel, digest string, draftRevision int64, draftPackages []run.DraftSkillPackage) (string, error) {
	raw, _ := json.Marshal(d)
	o, err := s.Content.Put(ctx, actor, space, uuid.NewString(), "session.definition", "application/json", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defRef := Ref(o, "definition")
	refs = append(refs, defRef)
	id := storage.NewShortID()
	title := in.Title
	interactive := true
	if in.Interactive != nil {
		interactive = *in.Interactive
	}
	timeoutSec := in.InteractionTimeoutSeconds
	if timeoutSec == 0 {
		timeoutSec = run.DefaultInteractionTimeoutSeconds
	}
	event := journal.New(actor, "session.created", "", journal.SessionData{Hide: in.Hide, Kind: run.NormalizeSessionKind(in.Kind), ParentSessionID: in.ParentSessionID, Interactive: interactive, InteractionTimeoutSeconds: timeoutSec, Creativity: in.Creativity, SourceSnapshotID: in.SourceSnapshotID, DefinitionRef: &defRef, DefinitionID: in.AgentID, VersionID: d.VersionID, VersionLabel: versionLabel, Title: title, AgentSourceSpaceID: in.AgentSourceSpaceID, AgentName: agentName, DraftRevision: draftRevision, DraftSkillPackages: draftPackages}, refs...)
	batch, err := journal.Prepare(actor, journal.Request{SpaceID: space, SessionID: id, AppendKey: uuid.NewString(), Events: []journal.Proposed{event}})
	if err != nil {
		return "", err
	}
	id, _, err = s.Repo.AcceptRuntimeRequest(ctx, actor, space, "session", in.Key, digest, batch)
	return id, err
}
func Model(m identity.Model) run.ModelConfig {
	return run.ModelConfig{ID: m.ID, Provider: m.Provider, ModelID: m.ModelID, Endpoint: m.BaseURL, Revision: m.Revision, ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens, Temperature: m.Temperature}
}
func (s *Service) Definition(ctx context.Context, actor, space string, ref storage.Ref) (run.Definition, error) {
	var d run.Definition
	o, raw, err := s.Content.ReadObjectBytes(ctx, actor, space, ref.ObjectID, 16<<20)
	if err != nil {
		return d, err
	}
	if o.SHA256 != ref.SHA256 {
		return d, storage.ErrIntegrity
	}
	if err = journal.Decode(raw, &d); err != nil {
		return d, err
	}
	return d, nil
}

func (s *Service) PrepareIteration(ctx context.Context, actor string, session run.Session) error {
	if session.Creativity == nil || session.Creativity.TargetAgentID == "" || session.LatestSnapshotID != "" {
		return nil
	}
	return s.Workspaces.InitializeIteration(ctx, actor, session.SpaceID, session.ID)
}
func (s *Service) Submit(ctx context.Context, actor, space, sessionID string, in SubmitInput) (run.View, error) {
	return s.submit(ctx, actor, space, sessionID, in, false)
}

func (s *Service) SubmitWorkspaceCleanup(ctx context.Context, actor, space, sessionID, key string) (run.View, error) {
	return s.submit(ctx, actor, space, sessionID, SubmitInput{Key: key, Text: "帮我清理当前工作区的非产物中间文件"}, true)
}

func (s *Service) submit(ctx context.Context, actor, space, sessionID string, in SubmitInput, workspaceCleanup bool) (run.View, error) {
	if !keyPattern.MatchString(in.Key) || len(in.Text) > 256<<10 || !utf8.ValidString(in.Text) || (strings.TrimSpace(in.Text) == "" && len(in.Attachments) == 0) {
		return run.View{}, identity.ErrInvalid
	}
	if in.InteractionTimeoutSeconds < 0 || in.InteractionTimeoutSeconds > run.MaxInteractionTimeoutSeconds {
		return run.View{}, identity.ErrInvalid
	}
	if len(in.Attachments) > 16 {
		return run.View{}, identity.ErrInvalid
	}
	seen := map[string]bool{}
	for _, id := range in.Attachments {
		if !storage.ValidID(id) || seen[id] {
			return run.View{}, identity.ErrInvalid
		}
		seen[id] = true
	}
	digest := journal.Digest(struct {
		Session          string
		Input            SubmitInput
		WorkspaceCleanup bool `json:",omitempty"`
	}{sessionID, in, workspaceCleanup})
	var id string
	var found bool
	var err error
	if repo, ok := s.Repo.(interface {
		FindRunRequest(context.Context, string, string, string, string, string) (string, bool, error)
	}); ok {
		id, found, err = repo.FindRunRequest(ctx, actor, space, sessionID, in.Key, digest)
	} else {
		_, id, found, err = s.Repo.FindRuntimeRequest(ctx, actor, space, "run", in.Key, digest)
	}
	if err != nil {
		return run.View{}, err
	}
	if found {
		return s.Repo.RuntimeRun(ctx, actor, space, id)
	}
	if err = s.ready(ctx); err != nil {
		return run.View{}, err
	}
	session, err := s.Repo.RuntimeSession(ctx, actor, space, sessionID)
	if err != nil {
		return run.View{}, err
	}
	if !workspaceCleanup {
		if err := s.PrepareIteration(ctx, actor, session); err != nil {
			return run.View{}, err
		}
	}
	if session.AgentSourceSpaceID == "" {
		return s.submitNewRun(ctx, actor, session, in, digest, workspaceCleanup)
	}
	var view run.View
	err = s.Catalog.WithPublicAgent(ctx, session.AgentSourceSpaceID, session.DefinitionID, session.VersionID, func() error {
		var submitErr error
		view, submitErr = s.submitNewRun(ctx, actor, session, in, digest, workspaceCleanup)
		return submitErr
	})
	return view, err
}

func (s *Service) validateRunModelAndTools(ctx context.Context, actor, space, agentSourceSpaceID string, definition *run.Definition) error {
	var err error
	definition.Tools = run.ContextTools(definition.Tools, definition.Compression)
	if s.ResolveTools != nil {
		definition.Tools, err = s.ResolveTools(definition.Tools)
		if err != nil {
			return err
		}
	}
	var model identity.Model
	checkedSecret := false
	if agentSourceSpaceID == "" {
		if reader, ok := s.Identity.Repo.(modelWithSecretReader); ok {
			model, err = reader.ModelWithSecret(ctx, actor, space, definition.Model.ID)
			checkedSecret = true
		} else {
			model, err = s.Identity.Repo.Model(ctx, actor, space, definition.Model.ID)
		}
	} else {
		model, err = s.Identity.CheckSharedRunModel(ctx, actor, space, agentSourceSpaceID, definition.Model.ID)
		checkedSecret = true
	}
	if err != nil {
		return err
	}
	definition.Model = Model(model)
	if !model.Enabled || definition.MaxInputTokens+definition.OutputTokens > model.ContextWindow || definition.OutputTokens > model.MaxOutputTokens {
		return identity.ErrCapability
	}
	if agentSourceSpaceID == "" {
		if checkedSecret {
			key, _, _, secretErr := s.Identity.OpenRunSecret(space, model)
			if secretErr != nil {
				return secretErr
			}
			clear(key)
		} else {
			key, secretErr := s.Identity.ModelSecret(ctx, actor, space, model.ID)
			if secretErr != nil {
				return secretErr
			}
			clear(key)
		}
	}
	hasWebTool := false
	for _, t := range definition.Tools {
		if t.Name == run.WebTool {
			hasWebTool = true
			break
		}
	}
	if hasWebTool {
		if agentSourceSpaceID == "" {
			key, keyErr := s.Identity.ResolveAgentWebAPIKey(ctx, actor, space, definition.AgentID)
			if keyErr != nil {
				if errors.Is(keyErr, identity.ErrNotFound) {
					return catalog.ErrToolCredentialRequired
				}
				return keyErr
			}
			clear(key)
		} else {
			if keyErr := s.Identity.CheckSharedAgentWebAPIKey(ctx, actor, space, agentSourceSpaceID, definition.AgentID); keyErr != nil {
				if errors.Is(keyErr, identity.ErrNotFound) {
					return catalog.ErrToolCredentialRequired
				}
				return keyErr
			}
		}
	}
	return nil
}

type sessionDefinitionUpdater interface {
	UpdateSessionDefinition(ctx context.Context, actor, space, sessionID string, def run.Definition, versionLabel, agentName string) (run.Session, error)
}

func (s *Service) syncCompanionDefinitionIfNeeded(ctx context.Context, actor, space string, session run.Session) run.Session {
	if run.NormalizeSessionKind(session.Kind) != run.SessionKindCompanionPrimary ||
		session.VersionDebug || session.DraftRevision > 0 || session.Hide ||
		session.DefinitionID == "" || s.Catalog == nil {
		return session
	}
	updater, ok := s.Repo.(sessionDefinitionUpdater)
	if !ok {
		return session
	}
	shared := session.AgentSourceSpaceID != "" && session.AgentSourceSpaceID != space
	if !shared {
		if s.Catalog.Repo == nil {
			return session
		}
		draft, err := s.Catalog.Repo.CatalogDraft(ctx, actor, space, "agent", session.DefinitionID)
		if err != nil || draft.Archived {
			return session
		}
		latest, found, err := s.Catalog.Repo.LatestFormalVersion(ctx, actor, space, "agent", session.DefinitionID)
		if err != nil || !found || latest.ID == "" || latest.ID == session.VersionID {
			return session
		}
	}
	in := CreateInput{
		AgentID:            session.DefinitionID,
		AgentSourceSpaceID: session.AgentSourceSpaceID,
	}
	resolved, err := s.resolveCreateDefinition(ctx, actor, space, &in, shared, false)
	if err != nil {
		return session
	}
	if resolved.definition.VersionID == "" || resolved.definition.VersionID == session.VersionID || resolved.definition.Debug {
		return session
	}
	runDef := cloneRunDefinition(resolved.definition)
	if err := s.validateRunModelAndTools(ctx, actor, space, session.AgentSourceSpaceID, &runDef); err != nil {
		return session
	}
	updated, err := updater.UpdateSessionDefinition(ctx, actor, space, session.ID, resolved.definition, resolved.versionLabel, resolved.agentName)
	if err != nil {
		return session
	}
	return updated
}

func (s *Service) submitNewRun(ctx context.Context, actor string, session run.Session, in SubmitInput, digest string, workspaceCleanup bool) (run.View, error) {
	space, sessionID := session.SpaceID, session.ID
	if workspaceCleanup && !s.Workspaces.LocalExists(space, sessionID) {
		return run.View{}, storage.ErrWorkspace
	}
	session = s.syncCompanionDefinitionIfNeeded(ctx, actor, space, session)
	definition, err := s.Definition(ctx, actor, space, session.DefinitionRef)
	if err != nil {
		return run.View{}, err
	}
	if err := s.validateRunModelAndTools(ctx, actor, space, session.AgentSourceSpaceID, &definition); err != nil {
		return run.View{}, err
	}
	o, err := s.Content.Put(ctx, actor, space, uuid.NewString(), "user.message", "text/plain; charset=utf-8", strings.NewReader(in.Text))
	if err != nil {
		return run.View{}, err
	}
	attachments := []run.Attachment{}
	refs := []storage.Ref{Ref(o, "content")}
	imageCount := 0
	for i, id := range in.Attachments {
		a, e := s.Repo.RuntimeAttachment(ctx, actor, space, sessionID, id)
		if e != nil {
			return run.View{}, e
		}
		if run.IsImageMediaType(a.MediaType) {
			imageCount++
			if imageCount > run.MaxImagesPerTurn {
				return run.View{}, identity.ErrInvalid
			}
		}
		attachments = append(attachments, a)
		ref := a.Ref
		ref.Ordinal = i
		refs = append(refs, ref)
	}
	message := journal.New(actor, "user.message.accepted", "", journal.UserMessageData{ID: uuid.NewString(), ContentID: o.ID, Attachments: attachments}, refs...)
	definition.ToolPolicy = s.ToolPolicy
	definition.ModelAttempts = max(1, s.ModelAttempts)
	id := uuid.NewString()
	if s.Content.Inline != nil {
		id = storage.NewShortID()
	}
	stripRunDefinition(&definition)
	interactive := session.Interactive
	if in.Interactive != nil {
		interactive = *in.Interactive
	}
	if workspaceCleanup {
		interactive = false
	}
	timeoutSec := session.InteractionTimeoutSeconds
	if in.InteractionTimeoutSeconds > 0 {
		timeoutSec = in.InteractionTimeoutSeconds
	}
	if timeoutSec <= 0 {
		timeoutSec = run.DefaultInteractionTimeoutSeconds
	}
	snapshot := run.Snapshot{ID: id, SpaceID: space, SessionID: sessionID, ActorID: actor, DefinitionRef: session.DefinitionRef, UserEventID: message.EventID, BaseSnapshotID: session.LatestSnapshotID, Definition: definition, Build: s.Build, Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1, Interactive: interactive, InteractionTimeoutSeconds: timeoutSec, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	snapshot.AgentSourceSpaceID = session.AgentSourceSpaceID
	snapshot.Hide = session.Hide
	snapshot.Lane = run.RunLaneInteractive
	snapshot.SessionKind = run.NormalizeSessionKind(session.Kind)
	snapshot.ParentSessionID = session.ParentSessionID
	snapshot.WorkspaceCleanup = workspaceCleanup
	created := journal.New(actor, "run.created", id, journal.RunData{Snapshot: &snapshot})
	created.CausationID = message.EventID
	batch, err := journal.Prepare(actor, journal.Request{SpaceID: space, SessionID: sessionID, AppendKey: uuid.NewString(), Events: []journal.Proposed{message, created}})
	if err != nil {
		return run.View{}, err
	}
	_, id, err = s.Repo.AcceptRuntimeRequest(ctx, actor, space, "run", in.Key, digest, batch)
	if err != nil {
		return run.View{}, err
	}
	if s.Notify != nil {
		s.Notify()
	}
	return s.Repo.RuntimeRun(ctx, actor, space, id)
}

func (s *Service) Answer(ctx context.Context, actor, space, runID string, in run.AnswerInput) (run.View, error) {
	if !ValidRequestKey(in.Key) || !storage.ValidShortID(space) || (!storage.ValidShortID(runID) && !storage.ValidID(runID)) {
		return run.View{}, identity.ErrInvalid
	}
	if !utf8.ValidString(in.Note) {
		return run.View{}, identity.ErrInvalid
	}
	for _, a := range in.Answers {
		if !utf8.ValidString(a.QuestionID) || !utf8.ValidString(a.CustomText) || !utf8.ValidString(a.Text) {
			return run.View{}, identity.ErrInvalid
		}
		for _, sel := range a.Selected {
			if !utf8.ValidString(sel) {
				return run.View{}, identity.ErrInvalid
			}
		}
	}
	if err := s.ready(ctx); err != nil {
		return run.View{}, err
	}
	digest := journal.Digest(in)
	v, err := s.Repo.AnswerRuntimeRun(ctx, actor, space, runID, in.Key, digest, in)
	if err != nil {
		return run.View{}, err
	}
	if s.Notify != nil {
		s.Notify()
	}
	return v, nil
}

func (s *Service) Delete(ctx context.Context, actor, space, sessionID string) error {
	if !storage.ValidShortID(space) || !storage.ValidShortID(sessionID) {
		return storage.ErrInvalid
	}
	if err := s.ready(ctx); err != nil {
		return err
	}
	deleter, ok := s.Repo.(sessionDeleter)
	if !ok {
		return run.ErrUnavailable
	}
	deletedIDs, err := deleter.DeleteRuntimeSession(ctx, actor, space, sessionID)
	if err != nil {
		return err
	}
	if s.Workspaces != nil {
		for _, id := range deletedIDs {
			_ = s.Workspaces.RemoveLocal(space, id)
		}
	}
	return nil
}
