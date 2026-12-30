package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type Catalog struct {
	Blobs               storage.BlobStore
	Prefix              string
	Objects             *Objects
	Content             *resource.ContentStore
	Model               func(context.Context, string, string, string) (identity.Model, error)
	Audit               func(context.Context, string, string, string, string) error
	UpdateTimes         func(context.Context, string, string, []string) (map[string]time.Time, error)
	SyncCompanionTokens func(context.Context, string, string, uint64) error
	locks               sync.Map
}

type catalogIndex map[string]*definition
type definition struct {
	catalog.Definition
	Revision int64      `json:"revision"`
	Draft    Ref        `json:"draft"`
	Versions []*version `json:"versions"`
}
type version struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Debug     bool      `json:"debug"`
	Archived  bool      `json:"archived"`
	CreatedAt time.Time `json:"created_at"`
	Object    Ref       `json:"object"`
}

func (v *version) metadata(definition string) catalog.Version {
	var obj *storage.Object
	if v.Object.Key != "" {
		o := v.Object.Metadata()
		obj = &o
	}
	return catalog.Version{ID: v.ID, DefinitionID: definition, Label: v.Label, Debug: v.Debug, Archived: v.Archived,
		ContentID: v.Object.ID, SHA256: v.Object.SHA256, CreatedAt: v.CreatedAt, Object: obj}
}

func (c *Catalog) lock(space string) func() {
	value, _ := c.locks.LoadOrStore(space, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (c *Catalog) load(ctx context.Context, space string) (catalogIndex, error) {
	index := catalogIndex{}
	err := readJSON(ctx, c.Blobs, Key(c.Prefix, space, "catalog.json"), &index)
	if errors.Is(err, storage.ErrBlobNotFound) {
		err = nil
	}
	for _, definition := range index {
		if definition != nil && definition.Kind == "agent" && definition.Visibility == "" {
			definition.Visibility = catalog.VisibilitySpace
		}
	}
	return index, err
}

func (c *Catalog) authorized(ctx context.Context, actor, space string) (catalogIndex, error) {
	if err := c.Objects.Authorize(ctx, actor, space, false); err != nil {
		return nil, err
	}
	return c.load(ctx, space)
}

func (c *Catalog) save(ctx context.Context, actor, space, action, target string, index catalogIndex) error {
	if err := c.Objects.Authorize(ctx, actor, space, false); err != nil {
		return err
	}
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	_, err = c.Blobs.Overwrite(ctx, Key(c.Prefix, space, "catalog.json"), bytes.NewReader(raw), int64(len(raw)), "application/json")
	if err != nil {
		return &catalog.IndexWriteError{Err: err}
	}
	if err := c.Audit(ctx, actor, space, action, target); err != nil {
		return &catalog.IndexWriteError{Err: err, Committed: true}
	}
	return nil
}

func findDefinition(index catalogIndex, kind, id string) (*definition, error) {
	d := index[id]
	if d == nil || d.Kind != kind {
		return nil, identity.ErrNotFound
	}
	return d, nil
}

func (c *Catalog) Lookup(ctx context.Context, space, id string) (Ref, error) {
	index, err := c.load(ctx, space)
	if err != nil {
		return Ref{}, err
	}
	for _, d := range index {
		if d.Draft.ID == id {
			return d.Draft, nil
		}
		for _, v := range d.Versions {
			if v.Object.ID == id {
				return v.Object, nil
			}
		}
	}
	return Ref{}, identity.ErrNotFound
}

func (c *Catalog) putDraft(ctx context.Context, actor, space string, d catalog.Draft) (Ref, error) {
	if d.Kind == "skill" {
		o, err := c.Objects.Object(ctx, actor, space, d.ContentID, false)
		return Reference(o), err
	}
	raw, err := json.Marshal(d.Document)
	if err != nil {
		return Ref{}, err
	}
	id := uuid.NewString()
	o, err := c.Content.PutAt(ctx, actor, space, id, "definition.draft", "application/json", Key(c.Prefix, space, "agents", d.ID, "drafts", id+".json"), bytes.NewReader(raw))
	return Reference(o), err
}

func (c *Catalog) CatalogCreate(ctx context.Context, actor, space string, input catalog.Draft) error {
	defer c.lock(space)()
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return err
	}
	if index[input.ID] != nil {
		return identity.ErrConflict
	}
	for _, d := range index {
		if d.Kind == input.Kind && d.Name == input.Name {
			return errors.Join(catalog.ErrNameConflict, identity.ErrConflict)
		}
	}
	ref, err := c.putDraft(ctx, actor, space, input)
	if err != nil {
		return err
	}
	defer c.Objects.Forget(space, ref.ID)
	index[input.ID] = &definition{Definition: input.Definition, Revision: input.Revision, Draft: ref, Versions: []*version{}}
	return c.save(ctx, actor, space, "definition.created", input.ID, index)
}

func (c *Catalog) CatalogList(ctx context.Context, actor, space, kind string, q identity.Query) ([]catalog.Definition, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	items := []catalog.Definition{}
	for id, d := range index {
		if d.Kind == kind && id > q.After {
			items = append(items, d.Definition)
		}
	}
	items = catalogPage(items, q.Limit, func(d catalog.Definition) string { return d.ID })
	if len(items) == 0 {
		return items, nil
	}
	var updates map[string]time.Time
	if c.UpdateTimes != nil {
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		updates, err = c.UpdateTimes(ctx, actor, space, ids)
		if err != nil {
			return nil, err
		}
	}
	for i := range items {
		latest, _ := latestFormal(index[items[i].ID])
		items[i].LatestVersion = latest.Label
		items[i].UpdatedAt = updates[items[i].ID]
		if latest.CreatedAt.After(items[i].UpdatedAt) {
			items[i].UpdatedAt = latest.CreatedAt
		}
	}
	return items, nil
}

func catalogPage[T any](items []T, limit int, id func(T) string) []T {
	slices.SortFunc(items, func(a, b T) int { return strings.Compare(id(a), id(b)) })
	return items[:min(limit, len(items))]
}

func (c *Catalog) draft(ctx context.Context, d *definition) (catalog.Draft, error) {
	result := catalog.Draft{Definition: d.Definition, Revision: d.Revision, ContentID: d.Draft.ID}
	if d.Kind == "agent" && d.Draft.Key != "" {
		err := readJSON(ctx, c.Blobs, d.Draft.Key, &result.Document)
		return result, err
	}
	return result, nil
}

func (c *Catalog) CatalogDraft(ctx context.Context, actor, space, kind, id string) (catalog.Draft, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return catalog.Draft{}, err
	}
	d, err := findDefinition(index, kind, id)
	if err != nil {
		return catalog.Draft{}, err
	}
	return c.draft(ctx, d)
}

func (c *Catalog) CatalogSave(ctx context.Context, actor, space string, input catalog.Draft) error {
	return c.saveDraft(ctx, actor, space, input, nil)
}

func (c *Catalog) CatalogSaveBasedOn(ctx context.Context, actor, space string, input catalog.Draft, base string) error {
	return c.saveDraft(ctx, actor, space, input, &base)
}

func (c *Catalog) saveDraft(ctx context.Context, actor, space string, input catalog.Draft, base *string) error {
	defer c.lock(space)()
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return err
	}
	d, err := findDefinition(index, input.Kind, input.ID)
	if err != nil {
		return err
	}
	if input.Revision != d.Revision || !matchesFormalBase(d, base) {
		return catalog.ErrDraft
	}
	if d.Archived {
		return catalog.ErrConfig
	}
	ref, err := c.putDraft(ctx, actor, space, input)
	if err != nil {
		return err
	}
	defer c.Objects.Forget(space, ref.ID)
	d.Draft, d.Revision = ref, d.Revision+1
	return c.save(ctx, actor, space, "draft.saved", input.ID, index)
}

func (c *Catalog) prepare(ctx context.Context, actor, space string, d *definition, revision int64, index catalogIndex) (catalog.Bundle, error) {
	if d.Revision != revision {
		return catalog.Bundle{}, catalog.ErrDraft
	}
	if d.Archived {
		return catalog.Bundle{}, catalog.ErrConfig
	}
	draft, err := c.draft(ctx, d)
	if err != nil {
		return catalog.Bundle{}, err
	}
	cfg, err := catalog.ValidateDocument(d.Kind, d.Name, draft.Document, true)
	if err != nil {
		return catalog.Bundle{}, err
	}
	model, err := c.Model(ctx, actor, space, cfg.Model)
	if err != nil {
		return catalog.Bundle{}, err
	}
	if !cfg.SupportsModel(model) {
		return catalog.Bundle{}, identity.ErrCapability
	}
	b := catalog.Bundle{FormatVersion: 1, Kind: d.Kind, DefinitionID: d.ID, Name: d.Name, Revision: d.Revision, Document: draft.Document,
		Config: cfg, Model: &model, Bindings: []catalog.Binding{}}
	if cfg.Companion != nil && cfg.Companion.EpisodeModel != "" {
		epModel, err := c.Model(ctx, actor, space, cfg.Companion.EpisodeModel)
		if err != nil {
			return catalog.Bundle{}, err
		}
		if !cfg.SupportsModel(epModel) {
			return catalog.Bundle{}, identity.ErrCapability
		}
		b.EpisodeModel = &epModel
	}
	for _, ref := range cfg.Skills {
		skill, err := findDefinition(index, "skill", ref.ID)
		if err != nil {
			return catalog.Bundle{}, err
		}
		i := slices.IndexFunc(skill.Versions, func(v *version) bool { return v.Label == ref.Version && !v.Archived })
		if skill.Archived || i == -1 {
			return catalog.Bundle{}, catalog.ErrConfig
		}
		v := skill.Versions[i]
		b.Bindings = append(b.Bindings, catalog.Binding{SkillID: skill.ID, VersionID: v.ID, Version: v.Label, SHA256: v.Object.SHA256})
	}
	if len(cfg.Subagents) > 0 {
		b.SubagentBindings = make([]catalog.SubagentBinding, 0, len(cfg.Subagents))
		for _, ref := range cfg.Subagents {
			if ref.AgentID == d.ID {
				return catalog.Bundle{}, catalog.ErrConfig
			}
			target, err := findDefinition(index, "agent", ref.AgentID)
			if err != nil {
				return catalog.Bundle{}, err
			}
			i := slices.IndexFunc(target.Versions, func(v *version) bool { return !v.Debug && !v.Archived && v.Label == ref.Version })
			if target.Archived || i == -1 {
				return catalog.Bundle{}, catalog.ErrConfig
			}
			v := target.Versions[i]
			if err := c.checkSubagentDAG(ctx, index, v, map[string]bool{d.ID: true}); err != nil {
				return catalog.Bundle{}, err
			}
			b.SubagentBindings = append(b.SubagentBindings, catalog.SubagentBinding{
				Alias:       ref.Alias,
				AgentID:     target.ID,
				VersionID:   v.ID,
				Version:     v.Label,
				SHA256:      v.Object.SHA256,
				Description: ref.Description,
			})
		}
	}
	return b, nil
}

func (c *Catalog) checkSubagentDAG(ctx context.Context, index catalogIndex, targetVersion *version, visiting map[string]bool) error {
	if targetVersion == nil || targetVersion.Object.Key == "" {
		return nil
	}
	var b struct {
		DefinitionID     string                    `json:"definition_id"`
		SubagentBindings []catalog.SubagentBinding `json:"subagent_bindings"`
	}
	if err := readJSON(ctx, c.Blobs, targetVersion.Object.Key, &b); err != nil {
		return err
	}
	if b.DefinitionID != "" {
		if visiting[b.DefinitionID] {
			return catalog.ErrConfig
		}
		visiting[b.DefinitionID] = true
		defer delete(visiting, b.DefinitionID)
	}
	for _, sub := range b.SubagentBindings {
		if visiting[sub.AgentID] {
			return catalog.ErrConfig
		}
		childDef, err := findDefinition(index, "agent", sub.AgentID)
		if err != nil {
			continue
		}
		childVer, err := findVersion(childDef, sub.VersionID)
		if err != nil {
			continue
		}
		if err := c.checkSubagentDAG(ctx, index, childVer, visiting); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) CatalogPrepare(ctx context.Context, actor, space, id string, revision int64) (catalog.Bundle, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return catalog.Bundle{}, err
	}
	d, err := findDefinition(index, "agent", id)
	if err != nil {
		return catalog.Bundle{}, err
	}
	return c.prepare(ctx, actor, space, d, revision, index)
}

func nextLabel(versions []*version) string {
	largest := new(big.Int)
	for _, v := range versions {
		suffix, ok := strings.CutPrefix(v.Label, "v")
		if !ok || suffix == "" || strings.Trim(suffix, "0123456789") != "" {
			continue
		}
		n, _ := new(big.Int).SetString(suffix, 10)
		if n.Cmp(largest) > 0 {
			largest = n
		}
	}
	return "v" + largest.Add(largest, big.NewInt(1)).String()
}

func (c *Catalog) CatalogPublish(ctx context.Context, actor, space string, input *catalog.Version) error {
	return c.publish(ctx, actor, space, input, nil)
}

func (c *Catalog) CatalogPublishBasedOn(ctx context.Context, actor, space string, input *catalog.Version, base string) error {
	return c.publish(ctx, actor, space, input, &base)
}

func (c *Catalog) publish(ctx context.Context, actor, space string, input *catalog.Version, base *string) error {
	defer c.lock(space)()
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return err
	}
	b := input.Bundle
	d, err := findDefinition(index, b.Kind, input.DefinitionID)
	if err != nil {
		return err
	}
	if d.Revision != b.Revision || d.Archived || !matchesFormalBase(d, base) {
		return catalog.ErrDraft
	}
	ref := d.Draft
	if d.Kind == "skill" {
		if input.ContentID != ref.ID {
			return catalog.ErrDraft
		}
	} else {
		defer c.Objects.Forget(space, input.ContentID)
		current, err := c.prepare(ctx, actor, space, d, b.Revision, index)
		if err != nil {
			return err
		}
		if !catalog.Equal(current, b) {
			return catalog.ErrDraft
		}
		o, err := c.Objects.Object(ctx, actor, space, input.ContentID, false)
		if err != nil {
			return err
		}
		ref = Reference(o)
	}
	if input.SHA256 != ref.SHA256 {
		return storage.ErrIntegrity
	}
	if !input.Debug {
		if input.Label == "" {
			input.Label = nextLabel(d.Versions)
		}
		if !catalog.ValidLabel(input.Label) {
			return catalog.ErrConfig
		}
		if slices.ContainsFunc(d.Versions, func(v *version) bool { return v.Label == input.Label }) {
			return catalog.ErrVersion
		}
	}
	d.Versions = append(d.Versions, &version{ID: input.ID, Label: input.Label, Debug: input.Debug, CreatedAt: input.CreatedAt, Object: ref})
	action := "definition.published"
	if input.Debug {
		action = "definition.snapshot.created"
	}
	if err := c.save(ctx, actor, space, action, input.ID, index); err != nil {
		return err
	}
	if !input.Debug && b.Kind == "agent" && b.Config != nil && b.Config.Companion != nil && b.Config.Companion.MaxDailyAmbientTokens != nil && c.SyncCompanionTokens != nil {
		_ = c.SyncCompanionTokens(ctx, space, input.DefinitionID, *b.Config.Companion.MaxDailyAmbientTokens)
	}
	return nil
}

func findVersion(d *definition, id string) (*version, error) {
	i := slices.IndexFunc(d.Versions, func(v *version) bool { return v.ID == id })
	if i == -1 {
		return nil, identity.ErrNotFound
	}
	return d.Versions[i], nil
}

func (c *Catalog) CatalogVersion(ctx context.Context, actor, space, kind, id, versionID string) (catalog.Version, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return catalog.Version{}, err
	}
	d, err := findDefinition(index, kind, id)
	if err != nil {
		return catalog.Version{}, err
	}
	v, err := findVersion(d, versionID)
	if err != nil {
		return catalog.Version{}, err
	}
	return v.metadata(d.ID), nil
}

func (c *Catalog) CatalogVersions(ctx context.Context, actor, space, kind, id string, debug bool, q identity.Query) ([]catalog.Version, error) {
	return c.CatalogVersionsWithOptions(ctx, actor, space, kind, id, debug, q, catalog.VersionListOptions{IncludeBundle: true})
}

func (c *Catalog) CatalogVersionsWithOptions(ctx context.Context, actor, space, kind, id string, debug bool, q identity.Query, opt catalog.VersionListOptions) ([]catalog.Version, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	d, err := findDefinition(index, kind, id)
	if err != nil {
		return nil, err
	}
	items := []catalog.Version{}
	for _, v := range d.Versions {
		if v.Debug != debug || v.ID <= q.After {
			continue
		}
		if opt.Archived != nil && v.Archived != *opt.Archived {
			continue
		}
		items = append(items, v.metadata(d.ID))
	}
	return catalogPage(items, q.Limit, func(v catalog.Version) string { return v.ID }), nil
}

func (c *Catalog) LatestFormalVersion(ctx context.Context, actor, space, kind, id string) (catalog.Version, bool, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return catalog.Version{}, false, err
	}
	d, err := findDefinition(index, kind, id)
	if err != nil {
		return catalog.Version{}, false, err
	}
	latest, published := latestFormal(d)
	if d.Kind == "skill" && d.Archived {
		return catalog.Version{}, published, nil
	}
	return latest, published, nil
}

func matchesFormalBase(d *definition, base *string) bool {
	if base == nil {
		return true
	}
	latest, published := latestFormal(d)
	return latest.ID == *base && (*base != "" || !published)
}

func latestFormal(d *definition) (catalog.Version, bool) {
	var latest catalog.Version
	var published bool
	for _, candidate := range d.Versions {
		if candidate.Debug {
			continue
		}
		published = true
		if !candidate.Archived && (latest.ID == "" || !candidate.CreatedAt.Before(latest.CreatedAt)) {
			latest = candidate.metadata(d.ID)
		}
	}
	return latest, published
}

func (c *Catalog) references(ctx context.Context, index catalogIndex, skillVersion string) ([]catalog.Reference, error) {
	result := []catalog.Reference{}
	for _, d := range index {
		if d.Kind != "agent" {
			continue
		}
		for _, v := range d.Versions {
			if v.Object.Key == "" {
				continue
			}
			// Decode only bindings so historical Agent bundles with retired
			// config fields (such as reserved_output_tokens) never fail scans.
			var b struct {
				Bindings         []catalog.Binding         `json:"bindings"`
				SubagentBindings []catalog.SubagentBinding `json:"subagent_bindings"`
			}
			if err := readJSON(ctx, c.Blobs, v.Object.Key, &b); err != nil {
				return nil, err
			}
			if slices.ContainsFunc(b.Bindings, func(binding catalog.Binding) bool { return binding.VersionID == skillVersion }) ||
				slices.ContainsFunc(b.SubagentBindings, func(binding catalog.SubagentBinding) bool { return binding.VersionID == skillVersion }) {
				result = append(result, catalog.Reference{ID: v.ID, DefinitionID: d.ID, Name: d.Name, Label: v.Label, Debug: v.Debug})
			}
		}
	}
	return result, nil
}

func (c *Catalog) CatalogReferences(ctx context.Context, actor, space, kind, id, versionID string, q identity.Query) ([]catalog.Reference, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	d, err := findDefinition(index, kind, id)
	if err != nil {
		return nil, err
	}
	if _, err = findVersion(d, versionID); err != nil {
		return nil, err
	}
	refs, err := c.references(ctx, index, versionID)
	if err != nil {
		return nil, err
	}
	items := slices.DeleteFunc(refs, func(r catalog.Reference) bool { return r.ID <= q.After })
	return catalogPage(items, q.Limit, func(r catalog.Reference) string { return r.ID }), nil
}

// CatalogSkillUsage scans all Agent drafts and versions once under a single
// space-membership authorization and single catalog.json load.
func (c *Catalog) CatalogSkillUsage(ctx context.Context, actor, space, skillID string) ([]catalog.SkillUsage, error) {
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	skillDef, err := findDefinition(index, "skill", skillID)
	if err != nil {
		return nil, err
	}
	skillVersions := make(map[string]bool, len(skillDef.Versions))
	for _, v := range skillDef.Versions {
		if !v.Debug {
			skillVersions[v.ID] = true
		}
	}

	byAgent := map[string]*catalog.SkillUsage{}
	seenVersion := map[string]map[string]bool{}
	ensure := func(agentID, name string) *catalog.SkillUsage {
		u := byAgent[agentID]
		if u == nil {
			u = &catalog.SkillUsage{AgentID: agentID, Name: name, Versions: []string{}}
			byAgent[agentID] = u
			seenVersion[agentID] = map[string]bool{}
		}
		if u.Name == "" && name != "" {
			u.Name = name
		}
		return u
	}

	for _, d := range index {
		if d == nil || d.Kind != "agent" {
			continue
		}
		draft, err := c.draft(ctx, d)
		if err != nil {
			return nil, err
		}
		if catalog.DraftUsesSkill(draft.Document.ConfigYAML, skillID) {
			ensure(d.ID, d.Name).InDraft = true
		}
		if len(skillVersions) == 0 {
			continue
		}
		for _, v := range d.Versions {
			if v.Object.Key == "" {
				continue
			}
			var b struct {
				Bindings         []catalog.Binding         `json:"bindings"`
				SubagentBindings []catalog.SubagentBinding `json:"subagent_bindings"`
			}
			if err := readJSON(ctx, c.Blobs, v.Object.Key, &b); err != nil {
				return nil, err
			}
			matched := slices.ContainsFunc(b.Bindings, func(binding catalog.Binding) bool {
				return skillVersions[binding.VersionID]
			}) || slices.ContainsFunc(b.SubagentBindings, func(binding catalog.SubagentBinding) bool {
				return skillVersions[binding.VersionID]
			})
			if !matched {
				continue
			}
			u := ensure(d.ID, d.Name)
			label := catalog.FormatSkillUsageLabel(v.ID, v.Label, v.Debug)
			if !seenVersion[d.ID][label] {
				seenVersion[d.ID][label] = true
				u.Versions = append(u.Versions, label)
			}
		}
	}

	result := make([]catalog.SkillUsage, 0, len(byAgent))
	for _, u := range byAgent {
		result = append(result, *u)
	}
	return catalog.SortSkillUsage(result), nil
}

// CatalogSkillDescriptionTargets resolves the latest formal version or draft
// package object for a batch of Skills under a single authorization and single
// catalog.json load.
func (c *Catalog) CatalogSkillDescriptionTargets(ctx context.Context, actor, space string, ids []string) (map[string]catalog.SkillDescriptionTarget, error) {
	targets := make(map[string]catalog.SkillDescriptionTarget, len(ids))
	if len(ids) == 0 {
		return targets, nil
	}
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		d, err := findDefinition(index, "skill", id)
		if err != nil {
			continue
		}
		target := catalog.SkillDescriptionTarget{ID: id}
		if !d.Archived {
			if latest, _ := latestFormal(d); latest.ID != "" {
				v := latest
				target.Version = &v
			}
		}
		if d.Draft.Key != "" {
			obj := d.Draft.Metadata()
			target.DraftObj = &obj
		} else if d.Draft.ID != "" {
			target.DraftID = d.Draft.ID
		}
		targets[id] = target
	}
	return targets, nil
}

func (c *Catalog) CatalogState(ctx context.Context, actor, space, kind, id, versionID, action string, archived bool) error {
	defer c.lock(space)()
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return err
	}
	d, err := findDefinition(index, kind, id)
	if err != nil {
		return err
	}
	if action == "archive" {
		d.Archived = archived
	} else {
		v, err := findVersion(d, versionID)
		if err != nil {
			return err
		}
		switch action {
		case "version.archive":
			v.Archived = archived
		case "delete":
			if kind == "skill" || kind == "agent" {
				refs, err := c.references(ctx, index, v.ID)
				if err != nil {
					return err
				}
				if len(refs) > 0 {
					return catalog.ErrReferenced
				}
			}
			return catalog.ErrConfig
		default:
			return catalog.ErrConfig
		}
	}
	return c.save(ctx, actor, space, "definition."+action, id, index)
}

func (c *Catalog) CatalogDelete(ctx context.Context, actor, space, kind, id string) error {
	if kind != "skill" && kind != "agent" {
		return catalog.ErrConfig
	}
	defer c.lock(space)()
	index, err := c.authorized(ctx, actor, space)
	if err != nil {
		return err
	}
	if _, err := findDefinition(index, kind, id); err != nil {
		return err
	}
	delete(index, id)
	return c.save(ctx, actor, space, "definition.deleted", id, index)
}
