package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type Service struct {
	Repo              Repository
	Content           *resource.ContentStore
	ToolCredentials   ToolCredentialStore
	BundleCache       *BundleCache
	BuiltinRegistry   *BuiltinRegistry
	BuiltinStateStore BuiltinSkillStateStore

	cacheOnce    sync.Once
	defaultCache *BundleCache
}

const versionHydrationConcurrency = 8

type versionQueryRepository interface {
	CatalogVersionsWithOptions(context.Context, string, string, string, string, bool, identity.Query, VersionListOptions) ([]Version, error)
}

type skillUsageRepository interface {
	CatalogSkillUsage(ctx context.Context, actor, space, skillID string) ([]SkillUsage, error)
}

// DraftUsesSkill reports whether an agent draft's config JSON references skillID.
func DraftUsesSkill(configYAML, skillID string) bool {
	if strings.TrimSpace(configYAML) == "" {
		return false
	}
	var cfg struct {
		Skills []SkillRef `json:"skills"`
	}
	if json.Unmarshal([]byte(configYAML), &cfg) != nil {
		return false
	}
	for _, ref := range cfg.Skills {
		if ref.ID == skillID {
			return true
		}
	}
	return false
}

// FormatSkillUsageLabel formats an agent version label consistently for SkillUsage views.
func FormatSkillUsageLabel(versionID, label string, debug bool) string {
	if debug || label == "" {
		short := versionID
		if len(short) > 8 {
			short = short[:8]
		}
		return "调试快照 " + short
	}
	return label
}

// SortSkillUsage sorts SkillUsage entries and their version lists deterministically.
func SortSkillUsage(items []SkillUsage) []SkillUsage {
	for i := range items {
		slices.Sort(items[i].Versions)
	}
	slices.SortFunc(items, func(a, b SkillUsage) int {
		if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.AgentID, b.AgentID)
	})
	return items
}

func (s *Service) cache() *BundleCache {
	if s.BundleCache != nil {
		return s.BundleCache
	}
	s.cacheOnce.Do(func() {
		s.defaultCache = NewBundleCache(DefaultBundleCacheMaxEntries, DefaultBundleCacheMaxBytes)
	})
	return s.defaultCache
}

func configHasTool(cfg *Config, name string) bool {
	if cfg == nil {
		return false
	}
	return slices.Contains(cfg.Tools, name)
}

func (s *Service) attachToolCredentials(ctx context.Context, actor, space string, d *Draft) error {
	if d == nil || d.Kind != "agent" || s.ToolCredentials == nil {
		return nil
	}
	creds, err := s.ToolCredentials.ListAgentToolCredentials(ctx, actor, space, d.ID)
	if err != nil {
		return err
	}
	if len(creds) > 0 {
		d.ToolCredentials = creds
	} else {
		d.ToolCredentials = nil
	}
	return nil
}

func (s *Service) Draft(ctx context.Context, actor, space, kind, id string) (Draft, error) {
	if kind == "skill" && s.IsBuiltinSkill(id) {
		return s.BuiltinSkillDraft(ctx, actor, space, id)
	}
	d, err := s.Repo.CatalogDraft(ctx, actor, space, kind, id)
	if err != nil {
		return d, err
	}
	if kind == "agent" {
		if err := s.attachToolCredentials(ctx, actor, space, &d); err != nil {
			return d, err
		}
		return d, nil
	}
	if kind != "skill" {
		return d, nil
	}
	b, err := s.readSkillBundle(ctx, actor, space, d.ContentID, "")
	if err != nil {
		return d, err
	}
	if b.DefinitionID != d.ID || b.Revision != d.Revision {
		return d, storage.ErrIntegrity
	}
	d.Document = b.Document
	return d, nil
}

func (s *Service) createDraft(ctx context.Context, actor, space string, d Draft) (Draft, error) {
	if _, err := ValidateDocument(d.Kind, d.Name, d.Document, false); err != nil {
		return d, err
	}
	if d.Kind == "skill" {
		var err error
		d, err = s.packSkill(ctx, actor, space, d, d.Revision, nil, nil)
		if err != nil {
			return d, err
		}
	}
	return d, s.Repo.CatalogCreate(ctx, actor, space, d)
}

func (s *Service) Create(ctx context.Context, actor, space, kind, name string) (Draft, error) {
	d := Draft{Definition: newDefinition(kind, name), Revision: 1}
	if kind == "skill" {
		d.Document.Assets = []Asset{}
	}
	return s.createDraft(ctx, actor, space, d)
}

func (s *Service) Save(ctx context.Context, actor, space, kind, id string, revision int64, doc Document) (Draft, error) {
	return s.SaveWithCredentials(ctx, actor, space, kind, id, revision, doc, nil)
}

func (s *Service) SaveWithCredentials(ctx context.Context, actor, space, kind, id string, revision int64, doc Document, creds map[string]ToolCredentialInput) (Draft, error) {
	if kind == "skill" && s.IsBuiltinSkill(id) {
		return Draft{}, ErrBuiltinReadOnly
	}
	if len(creds) > 0 && kind != "agent" {
		return Draft{}, ErrConfig
	}
	for toolName, input := range creds {
		if toolName != run.WebTool {
			return Draft{}, ErrConfig
		}
		hasKey := input.APIKey != ""
		if hasKey == input.Clear {
			return Draft{}, ErrConfig
		}
	}
	d, err := s.Repo.CatalogDraft(ctx, actor, space, kind, id)
	if err != nil {
		return d, err
	}
	if d.Revision != revision {
		return d, ErrDraft
	}
	if d.Archived {
		return d, ErrConfig
	}
	d.Document = doc
	if d.Kind == "skill" && d.Document.Assets == nil {
		d.Document.Assets = []Asset{}
	}
	cfg, err := ValidateDocument(d.Kind, d.Name, d.Document, false)
	if err != nil {
		return d, err
	}
	if d.Kind == "agent" {
		webInput, hasWebInput := creds[run.WebTool]
		hasWebTool := configHasTool(cfg, run.WebTool)
		if hasWebTool {
			if hasWebInput && webInput.Clear {
				return d, ErrToolCredentialRequired
			}
			if s.ToolCredentials == nil {
				return d, ErrToolCredentialRequired
			}
			if !hasWebInput || webInput.APIKey == "" {
				ok, credErr := s.ToolCredentials.HasAgentToolCredential(ctx, actor, space, id, run.WebTool)
				if credErr != nil {
					return d, credErr
				}
				if !ok {
					return d, ErrToolCredentialRequired
				}
			}
		}
		if hasWebInput {
			if s.ToolCredentials == nil {
				return d, ErrToolCredentialRequired
			}
			if webInput.APIKey != "" {
				if _, credErr := s.ToolCredentials.SaveAgentToolCredential(ctx, actor, space, id, run.WebTool, webInput.APIKey); credErr != nil {
					return d, credErr
				}
			} else if webInput.Clear {
				if credErr := s.ToolCredentials.DeleteAgentToolCredential(ctx, actor, space, id, run.WebTool); credErr != nil {
					return d, credErr
				}
			}
		}
	}
	saved, err := s.saveDraft(ctx, actor, space, d, nil, nil)
	if err != nil {
		return saved, err
	}
	if saved.Kind == "agent" {
		if err := s.attachToolCredentials(ctx, actor, space, &saved); err != nil {
			return saved, err
		}
	}
	return saved, nil
}

func (s *Service) saveDraft(ctx context.Context, actor, space string, d Draft, replacement *Asset, data []byte) (Draft, error) {
	if d.Archived {
		return d, ErrConfig
	}
	if d.Kind == "skill" && d.Document.Assets == nil {
		d.Document.Assets = []Asset{}
	}
	if _, err := ValidateDocument(d.Kind, d.Name, d.Document, false); err != nil {
		return d, err
	}
	if d.Kind == "skill" {
		var err error
		d, err = s.packSkill(ctx, actor, space, d, d.Revision+1, replacement, data)
		if err != nil {
			return d, err
		}
	}
	if err := s.Repo.CatalogSave(ctx, actor, space, d); err != nil {
		return d, err
	}
	d.Revision++
	return d, nil
}

func (s *Service) Upload(ctx context.Context, actor, space, kind, id, path, media string, revision int64, r io.Reader) (Draft, error) {
	if kind != "skill" {
		return Draft{}, ErrConfig
	}
	if s.IsBuiltinSkill(id) {
		return Draft{}, ErrBuiltinReadOnly
	}
	d, err := s.Draft(ctx, actor, space, kind, id)
	if err != nil {
		return d, err
	}
	if d.Revision != revision {
		return d, ErrDraft
	}
	if !resource.ValidSkillPath(path) {
		return d, ErrConfig
	}
	raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: r}, MaxResource+1))
	if err != nil {
		return d, err
	}
	if len(raw) > MaxResource {
		return d, ErrConfig
	}
	if _, _, err = mime.ParseMediaType(media); err != nil || len(media) > 128 {
		return d, ErrConfig
	}
	sum := sha256.Sum256(raw)
	// Reserve the id of the immutable package containing the new file.
	a := Asset{Path: path, ObjectID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), Size: int64(len(raw)), MediaType: media}
	replaced := false
	for i, old := range d.Document.Assets {
		if old.Path == path {
			d.Document.Assets[i] = a
			replaced = true
		}
	}
	if !replaced {
		d.Document.Assets = append(d.Document.Assets, a)
	}
	return s.saveDraft(ctx, actor, space, d, &a, raw)
}
func (s *Service) Publish(ctx context.Context, actor, space, kind, id, label string, revision int64, debug bool) (Version, error) {
	return s.publish(ctx, actor, space, kind, id, label, revision, debug, nil, "")
}

func (s *Service) publish(ctx context.Context, actor, space, kind, id, label string, revision int64, debug bool, base *string, versionID string) (Version, error) {
	if kind == "skill" && s.IsBuiltinSkill(id) {
		return Version{}, ErrBuiltinReadOnly
	}
	if (!debug && label != "" && !ValidLabel(label)) || (debug && kind != "agent") {
		return Version{}, ErrConfig
	}
	commit := func(v *Version) error {
		if base != nil {
			return s.Repo.(projectCatalog).CatalogPublishBasedOn(ctx, actor, space, v, *base)
		}
		return s.Repo.CatalogPublish(ctx, actor, space, v)
	}
	if versionID == "" {
		versionID = uuid.NewString()
	}
	if kind == "skill" {
		d, err := s.Draft(ctx, actor, space, kind, id)
		if err != nil {
			return Version{}, err
		}
		if d.Revision != revision {
			return Version{}, ErrDraft
		}
		if d.Archived {
			return Version{}, ErrConfig
		}
		if _, err = ValidateDocument(kind, d.Name, d.Document, true); err != nil {
			return Version{}, err
		}
		o, err := s.Content.Repo.Object(ctx, actor, space, d.ContentID, true)
		if err != nil {
			return Version{}, err
		}
		v := Version{ID: versionID, DefinitionID: id, Label: label, ContentID: o.ID, SHA256: o.SHA256, CreatedAt: time.Now().UTC().Truncate(time.Microsecond), Bundle: skillBundle(d)}
		err = commit(&v)
		return v, err
	}
	b, err := s.Repo.CatalogPrepare(ctx, actor, space, id, revision)
	if err != nil {
		return Version{}, err
	}
	if configHasTool(b.Config, run.WebTool) {
		if s.ToolCredentials == nil {
			return Version{}, ErrToolCredentialRequired
		}
		ok, credErr := s.ToolCredentials.HasAgentToolCredential(ctx, actor, space, id, run.WebTool)
		if credErr != nil {
			return Version{}, credErr
		}
		if !ok {
			return Version{}, ErrToolCredentialRequired
		}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return Version{}, err
	}
	o, err := s.Content.PutAt(ctx, actor, space, versionID, "definition.bundle", "application/json",
		s.Content.CatalogObjectKey(space, kind, id, "versions/"+versionID+".json"), bytes.NewReader(raw))
	if err != nil {
		return Version{}, err
	}
	if debug {
		label = ""
	}
	v := Version{ID: versionID, DefinitionID: id, Label: label, Debug: debug, ContentID: o.ID, SHA256: o.SHA256, CreatedAt: time.Now().UTC().Truncate(time.Microsecond), Bundle: b}
	err = commit(&v)
	if err == nil {
		s.cache().putAgent(space, v.ContentID, v.SHA256, raw)
	}
	return v, err
}
func (s *Service) Version(ctx context.Context, actor, space, kind, id, version string) (Version, error) {
	v, err := s.Repo.CatalogVersion(ctx, actor, space, kind, id, version)
	if err != nil {
		return v, err
	}
	fromCache, err := s.loadVersionCached(ctx, actor, space, kind, &v)
	if err != nil {
		return v, err
	}
	if fromCache {
		return v, nil
	}
	// Recheck current membership after remote reads and refresh mutable archive state.
	current, err := s.Repo.CatalogVersion(ctx, actor, space, kind, id, version)
	if err != nil {
		return v, err
	}
	current.Bundle = v.Bundle
	return current, nil
}

func (s *Service) Versions(ctx context.Context, actor, space, kind, id string, debug bool, q identity.Query) ([]Version, error) {
	return s.VersionsWithOptions(ctx, actor, space, kind, id, debug, q, VersionListOptions{IncludeBundle: true})
}

func (s *Service) VersionsWithOptions(ctx context.Context, actor, space, kind, id string, debug bool, q identity.Query, opt VersionListOptions) ([]Version, error) {
	var items []Version
	var err error
	if repo, ok := s.Repo.(versionQueryRepository); ok {
		items, err = repo.CatalogVersionsWithOptions(ctx, actor, space, kind, id, debug, q, opt)
	} else {
		items, err = s.Repo.CatalogVersions(ctx, actor, space, kind, id, debug, q)
		if err == nil && opt.Archived != nil {
			filtered := make([]Version, 0, len(items))
			for _, item := range items {
				if item.Archived == *opt.Archived {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}
	}
	if err != nil {
		return items, err
	}
	if !opt.IncludeBundle {
		for i := range items {
			items[i].Bundle = Bundle{}
		}
		return items, nil
	}
	return s.hydrateVersions(ctx, actor, space, kind, items)
}

func (s *Service) hydrateVersions(ctx context.Context, actor, space, kind string, items []Version) ([]Version, error) {
	pending := make([]int, 0, len(items))
	for i := range items {
		if items[i].Bundle.FormatVersion == 0 {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return items, nil
	}
	if len(pending) == 1 {
		if err := s.loadVersion(ctx, actor, space, kind, &items[pending[0]]); err != nil {
			return nil, err
		}
		return items, nil
	}
	hydrateCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers := min(versionHydrationConcurrency, len(pending))
	jobs := make(chan int, len(pending))
	for _, idx := range pending {
		jobs <- idx
	}
	close(jobs)
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if hydrateCtx.Err() != nil {
					return
				}
				if err := s.loadVersion(hydrateCtx, actor, space, kind, &items[idx]); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return items, nil
}

func (s *Service) loadVersion(ctx context.Context, actor, space, kind string, v *Version) error {
	_, err := s.loadVersionCached(ctx, actor, space, kind, v)
	return err
}

func (s *Service) loadVersionCached(ctx context.Context, actor, space, kind string, v *Version) (bool, error) {
	if kind == "skill" {
		b, fromCache, err := s.readSkillBundleVersion(ctx, actor, space, v)
		if err != nil {
			return false, err
		}
		if b.DefinitionID != v.DefinitionID {
			return false, storage.ErrIntegrity
		}
		v.Bundle = b
		return fromCache, nil
	}
	if raw, ok := s.cache().getAgent(space, v.ContentID, v.SHA256); ok {
		if err := decodeAgentBundleBytes(raw, v); err != nil {
			return false, err
		}
		return true, nil
	}
	if v.Object != nil && v.Object.Key != "" {
		if v.SHA256 != "" && v.Object.SHA256 != v.SHA256 {
			return false, storage.ErrIntegrity
		}
		raw, err := s.Content.ReadVerifiedBytes(ctx, *v.Object, 1<<20)
		if err != nil {
			return false, err
		}
		if v.SHA256 == "" {
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != v.SHA256 {
				return false, storage.ErrIntegrity
			}
		}
		if err := decodeAgentBundleBytes(raw, v); err != nil {
			return false, err
		}
		s.cache().putAgent(space, v.ContentID, v.SHA256, raw)
		return false, nil
	}
	_, f, err := s.Content.Read(ctx, actor, space, v.ContentID)
	if err != nil {
		return false, err
	}
	defer f.Close()
	raw, err := readAndVerifyAgentBundle(f, v)
	if err != nil {
		return false, err
	}
	if err := decodeAgentBundleBytes(raw, v); err != nil {
		return false, err
	}
	s.cache().putAgent(space, v.ContentID, v.SHA256, raw)
	return false, nil
}

func readAndVerifyAgentBundle(f io.Reader, v *Version) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != v.SHA256 {
		return nil, storage.ErrIntegrity
	}
	return raw, nil
}

func decodeAgentBundleBytes(raw []byte, v *Version) error {
	if json.Unmarshal(raw, &v.Bundle) != nil {
		return storage.ErrIntegrity
	}
	// Historical Agent bundles keep their original bytes and digest in TOS.
	v.Bundle.Document.Assets = nil
	return nil
}

func decodeAgentVersion(f io.Reader, v *Version) error {
	raw, err := readAndVerifyAgentBundle(f, v)
	if err != nil {
		return err
	}
	return decodeAgentBundleBytes(raw, v)
}
func (s *Service) Copy(ctx context.Context, actor, space, kind, id, name string) (Draft, error) {
	if kind == "skill" && s.IsBuiltinSkill(id) {
		return Draft{}, ErrBuiltinReadOnly
	}
	d, err := s.Draft(ctx, actor, space, kind, id)
	if err != nil {
		return d, err
	}
	if !ValidName(name) {
		return d, ErrConfig
	}
	if kind == "agent" && d.Document.ConfigYAML != "" {
		c, err := ValidateDocument(kind, d.Name, d.Document, false)
		if err != nil {
			return d, err
		}
		if c != nil {
			c.Name = name
			// Never copy agent-scoped tool credentials; require re-enabling credential-gated tools explicitly.
			filtered := make([]string, 0, len(c.Tools))
			for _, t := range c.Tools {
				if t != run.WebTool {
					filtered = append(filtered, t)
				}
			}
			c.Tools = filtered
			raw, _ := json.Marshal(c)
			d.Document.ConfigYAML = string(raw)
		}
	}
	d.Definition = newDefinition(kind, name)
	d.Revision = 1
	d.ToolCredentials = nil
	return s.createDraft(ctx, actor, space, d)
}

func newDefinition(kind, name string) Definition {
	if kind == "agent" {
		return Definition{ID: storage.NewShortID(), Kind: kind, Name: name, Visibility: VisibilitySpace}
	}
	return Definition{ID: uuid.NewString(), Kind: kind, Name: name}
}

// SkillUsage reports every Agent in the space whose draft or published/snapshot
// versions currently reference the given Skill.
func (s *Service) SkillUsage(ctx context.Context, actor, space, skillID string) ([]SkillUsage, error) {
	if repo, ok := s.Repo.(skillUsageRepository); ok {
		return repo.CatalogSkillUsage(ctx, actor, space, skillID)
	}
	if _, err := s.Repo.CatalogDraft(ctx, actor, space, "skill", skillID); err != nil {
		return nil, err
	}
	byAgent := map[string]*SkillUsage{}
	seenVersion := map[string]map[string]bool{}
	ensure := func(agentID, name string) *SkillUsage {
		u := byAgent[agentID]
		if u == nil {
			u = &SkillUsage{AgentID: agentID, Name: name, Versions: []string{}}
			byAgent[agentID] = u
			seenVersion[agentID] = map[string]bool{}
		}
		if u.Name == "" && name != "" {
			u.Name = name
		}
		return u
	}

	// 1. Check every Agent draft in the space.
	for after := ""; ; {
		agents, err := s.Repo.CatalogList(ctx, actor, space, "agent", identity.Query{After: after, Limit: 200})
		if err != nil {
			return nil, err
		}
		for _, agent := range agents {
			draft, err := s.Repo.CatalogDraft(ctx, actor, space, "agent", agent.ID)
			if err != nil {
				return nil, err
			}
			if DraftUsesSkill(draft.Document.ConfigYAML, skillID) {
				ensure(agent.ID, agent.Name).InDraft = true
			}
		}
		if len(agents) < 200 {
			break
		}
		after = agents[len(agents)-1].ID
	}

	// 2. Check every published Skill version's referencing Agent versions/snapshots.
	for afterVer := ""; ; {
		versions, err := s.Repo.CatalogVersions(ctx, actor, space, "skill", skillID, false, identity.Query{After: afterVer, Limit: 200})
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			for afterRef := ""; ; {
				refs, err := s.Repo.CatalogReferences(ctx, actor, space, "skill", skillID, v.ID, identity.Query{After: afterRef, Limit: 200})
				if err != nil {
					return nil, err
				}
				for _, ref := range refs {
					u := ensure(ref.DefinitionID, ref.Name)
					label := FormatSkillUsageLabel(ref.ID, ref.Label, ref.Debug)
					if !seenVersion[ref.DefinitionID][label] {
						seenVersion[ref.DefinitionID][label] = true
						u.Versions = append(u.Versions, label)
					}
				}
				if len(refs) < 200 {
					break
				}
				afterRef = refs[len(refs)-1].ID
			}
		}
		if len(versions) < 200 {
			break
		}
		afterVer = versions[len(versions)-1].ID
	}

	result := make([]SkillUsage, 0, len(byAgent))
	for _, u := range byAgent {
		result = append(result, *u)
	}
	return SortSkillUsage(result), nil
}

// Delete permanently removes an Agent or Skill definition from the space catalog.
func (s *Service) Delete(ctx context.Context, actor, space, kind, id string) error {
	if kind == "skill" && s.IsBuiltinSkill(id) {
		return ErrBuiltinReadOnly
	}
	if err := s.Repo.CatalogDelete(ctx, actor, space, kind, id); err != nil {
		return err
	}
	if kind == "agent" && s.ToolCredentials != nil {
		_ = s.ToolCredentials.DeleteAgentEncryptedRecords(ctx, actor, space, id)
	}
	return nil
}

// DeleteSkill permanently removes a Skill definition from the space catalog.
func (s *Service) DeleteSkill(ctx context.Context, actor, space, skillID string) error {
	return s.Delete(ctx, actor, space, "skill", skillID)
}

// DeleteAgent permanently removes an Agent definition from the space catalog.
func (s *Service) DeleteAgent(ctx context.Context, actor, space, agentID string) error {
	return s.Delete(ctx, actor, space, "agent", agentID)
}

// IsBuiltinSkill reports whether id matches a configured built-in Skill.
func (s *Service) IsBuiltinSkill(id string) bool {
	return s != nil && s.BuiltinRegistry != nil && s.BuiltinRegistry.Has(id)
}

// BuiltinSkillFiles returns the validated files of a built-in Skill for SkillCache unpacking.
func (s *Service) BuiltinSkillFiles(skillID, digest string) (map[string][]byte, bool) {
	if s == nil || s.BuiltinRegistry == nil {
		return nil, false
	}
	return s.BuiltinRegistry.Files(skillID, digest)
}

// LatestBuiltinSkillFiles returns the latest configured digest and files for a built-in Skill.
func (s *Service) LatestBuiltinSkillFiles(skillID string) (string, map[string][]byte, bool) {
	if s == nil || s.BuiltinRegistry == nil {
		return "", nil, false
	}
	return s.BuiltinRegistry.LatestFiles(skillID)
}

// LatestBuiltinSkill returns the latest configured run.Skill metadata for a built-in Skill.
func (s *Service) LatestBuiltinSkill(skillID string) (run.Skill, bool) {
	if s == nil || s.BuiltinRegistry == nil {
		return run.Skill{}, false
	}
	return s.BuiltinRegistry.LatestRunSkill(skillID)
}

func (s *Service) builtinStates(ctx context.Context, actor, space string) (map[string]BuiltinSkillState, error) {
	if s.BuiltinStateStore == nil {
		return nil, nil
	}
	return s.BuiltinStateStore.ListBuiltinSkillStates(ctx, actor, space)
}

// ListBuiltinSkills lists configured built-in Skills merged with the space's enable/disable state.
func (s *Service) ListBuiltinSkills(ctx context.Context, actor, space string, includeDescription bool) ([]Definition, error) {
	skills := s.BuiltinRegistry.Skills()
	states, err := s.builtinStates(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	items := make([]Definition, 0, len(skills))
	for _, skill := range skills {
		enabled := skill.DefaultEnabled
		var updatedAt time.Time
		if st, ok := states[skill.ID]; ok {
			enabled = st.Enabled
			updatedAt = st.UpdatedAt
		}
		items = append(items, skill.definition(enabled, updatedAt, includeDescription))
	}
	return items, nil
}

// EnabledBuiltinSkills returns run.Skill definitions for all built-in Skills enabled in space.
func (s *Service) EnabledBuiltinSkills(ctx context.Context, actor, space string) ([]run.Skill, error) {
	skills := s.BuiltinRegistry.Skills()
	if len(skills) == 0 {
		return nil, nil
	}
	states, err := s.builtinStates(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	enabledSkills := make([]run.Skill, 0, len(skills))
	for _, skill := range skills {
		enabled := skill.DefaultEnabled
		if st, ok := states[skill.ID]; ok {
			enabled = st.Enabled
		}
		if enabled {
			enabledSkills = append(enabledSkills, skill.ToRunSkill())
		}
	}
	return enabledSkills, nil
}

// BuiltinSkillDraft returns a read-only Draft view of a built-in Skill.
func (s *Service) BuiltinSkillDraft(ctx context.Context, actor, space, id string) (Draft, error) {
	skill, ok := s.BuiltinRegistry.Get(id)
	if !ok {
		return Draft{}, identity.ErrNotFound
	}
	states, err := s.builtinStates(ctx, actor, space)
	if err != nil {
		return Draft{}, err
	}
	enabled := skill.DefaultEnabled
	var updatedAt time.Time
	if st, ok := states[skill.ID]; ok {
		enabled = st.Enabled
		updatedAt = st.UpdatedAt
	}
	return skill.draft(enabled, updatedAt), nil
}

// SetBuiltinSkillEnabled toggles a built-in Skill's enabled state for the space.
func (s *Service) SetBuiltinSkillEnabled(ctx context.Context, actor, space, id string, enabled bool) (Definition, error) {
	skill, ok := s.BuiltinRegistry.Get(id)
	if !ok {
		return Definition{}, identity.ErrNotFound
	}
	if s.BuiltinStateStore == nil {
		return Definition{}, ErrConfig
	}
	st, err := s.BuiltinStateStore.SetBuiltinSkillEnabled(ctx, actor, space, id, enabled)
	if err != nil {
		return Definition{}, err
	}
	return skill.definition(st.Enabled, st.UpdatedAt, true), nil
}
