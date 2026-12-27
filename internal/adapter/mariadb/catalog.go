package mariadb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

const definitionColumns = "d.id,d.kind,d.name,d.archived"

func scanDefinition(scan func(...any) error) (v catalog.Definition, err error) {
	err = scan(&v.ID, &v.Kind, &v.Name, &v.Archived)
	return
}
func catalogDefinition(ctx context.Context, q sqlQuerier, space, kind, id string) (catalog.Definition, error) {
	return scanDefinition(q.QueryRowContext(ctx, "SELECT "+definitionColumns+" FROM definitions d WHERE d.space_id=? AND d.kind=? AND d.id=?", space, kind, id).Scan)
}
func catalogDraftRead(ctx context.Context, q sqlQuerier, space, kind, id string) (d catalog.Draft, err error) {
	return catalogDraftQuery(ctx, q, space, kind, id, "")
}
func catalogDraft(ctx context.Context, tx *sql.Tx, space, kind, id string) (d catalog.Draft, err error) {
	return catalogDraftQuery(ctx, tx, space, kind, id, " FOR UPDATE")
}
func catalogDraftQuery(ctx context.Context, q sqlQuerier, space, kind, id, lockSuffix string) (d catalog.Draft, err error) {
	d.Definition, err = catalogDefinition(ctx, q, space, kind, id)
	if err != nil {
		return
	}
	if kind == "skill" {
		err = q.QueryRowContext(ctx, "SELECT revision,content_id FROM skill_drafts WHERE space_id=? AND definition_id=?"+lockSuffix, space, id).Scan(&d.Revision, &d.ContentID)
		return
	}
	var raw []byte
	err = q.QueryRowContext(ctx, "SELECT revision,document FROM definition_drafts WHERE space_id=? AND definition_id=?"+lockSuffix, space, id).Scan(&d.Revision, &raw)
	if err == nil {
		err = json.Unmarshal(raw, &d.Document)
	}
	return
}
func (s *Store) CatalogCreate(ctx context.Context, actor, space string, d catalog.Draft) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		if _, err := catalog.ValidateDocument(d.Kind, d.Name, d.Document, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO definitions(space_id,id,kind,name) VALUES(?,?,?,?)", space, d.ID, d.Kind, d.Name); err != nil {
			return err
		}
		if d.Kind == "skill" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO skill_drafts(space_id,definition_id,content_id)
				VALUES(?,?,(SELECT id FROM content_objects WHERE space_id=? AND id=? AND state='ready' AND kind=?))`,
				space, d.ID, space, d.ContentID, resource.SkillPackageKind); err != nil {
				return err
			}
			return audit(ctx, tx, actor, space, "definition.created", d.ID)
		}
		raw, err := json.Marshal(d.Document)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO definition_drafts(space_id,definition_id,document) VALUES(?,?,?)", space, d.ID, raw); err != nil {
			return err
		}
		return audit(ctx, tx, actor, space, "definition.created", d.ID)
	})
}
func (s *Store) CatalogList(ctx context.Context, actor, space, kind string, q identity.Query) (items []catalog.Definition, err error) {
	items = []catalog.Definition{}
	latestSubquery := "COALESCE((SELECT v.label FROM definition_versions v WHERE v.space_id=d.space_id AND v.definition_id=d.id AND v.debug=FALSE AND v.archived=FALSE ORDER BY v.created_at DESC, v.id DESC LIMIT 1),'')"
	if kind == "skill" {
		latestSubquery = "COALESCE((SELECT v.label FROM skill_versions v WHERE v.space_id=d.space_id AND v.definition_id=d.id AND v.archived=FALSE ORDER BY v.created_at DESC, v.id DESC LIMIT 1),'')"
	}
	err = s.scopedRead(ctx, actor, space, false, func(qr sqlQuerier) error {
		rows, e := qr.QueryContext(ctx, "SELECT "+definitionColumns+","+latestSubquery+" FROM definitions d WHERE d.space_id=? AND d.kind=? AND d.id>? ORDER BY d.id LIMIT ?", space, kind, q.After, q.Limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v catalog.Definition
			if e := rows.Scan(&v.ID, &v.Kind, &v.Name, &v.Archived, &v.LatestVersion); e != nil {
				return e
			}
			items = append(items, v)
		}
		return rows.Err()
	})
	return
}

func (s *Store) DefinitionUpdateTimes(ctx context.Context, actor, space string, ids []string) (map[string]time.Time, error) {
	updates := make(map[string]time.Time, len(ids))
	if len(ids) == 0 {
		return updates, nil
	}
	args := make([]any, 1, len(ids)+1)
	args[0] = space
	for _, id := range ids {
		args = append(args, id)
	}
	placeholders := strings.Repeat("?,", len(ids)-1) + "?"
	err := s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		rows, err := q.QueryContext(ctx, `SELECT target_id, MAX(created_at) FROM audit_logs
			WHERE space_id=? AND target_id IN (`+placeholders+`)
			AND action IN ('definition.created','draft.saved','definition.published','definition.default',
				'definition.visibility','definition.archive','definition.version.archive') GROUP BY target_id`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var updatedAt time.Time
			if err := rows.Scan(&id, &updatedAt); err != nil {
				return err
			}
			updates[id] = updatedAt
		}
		return rows.Err()
	})
	return updates, err
}

func (s *Store) CatalogDraft(ctx context.Context, actor, space, kind, id string) (d catalog.Draft, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error { var e error; d, e = catalogDraftRead(ctx, q, space, kind, id); return e })
	return
}
func (s *Store) CatalogSave(ctx context.Context, actor, space string, d catalog.Draft) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		old, err := catalogDraft(ctx, tx, space, d.Kind, d.ID)
		if err != nil {
			return err
		}
		if old.Revision != d.Revision {
			return catalog.ErrDraft
		}
		if old.Archived {
			return catalog.ErrConfig
		}
		if _, err = catalog.ValidateDocument(d.Kind, old.Name, d.Document, false); err != nil {
			return err
		}
		var result sql.Result
		if d.Kind == "skill" {
			result, err = tx.ExecContext(ctx, `UPDATE skill_drafts SET revision=revision+1,
				content_id=(SELECT id FROM content_objects WHERE space_id=? AND id=? AND state='ready' AND kind=?)
				WHERE space_id=? AND definition_id=? AND revision=?`, space, d.ContentID, resource.SkillPackageKind, space, d.ID, d.Revision)
		} else {
			raw, e := json.Marshal(d.Document)
			if e != nil {
				return e
			}
			result, err = tx.ExecContext(ctx, "UPDATE definition_drafts SET document=?,revision=revision+1 WHERE space_id=? AND definition_id=? AND revision=?", raw, space, d.ID, d.Revision)
		}
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return catalog.ErrDraft
		}
		return audit(ctx, tx, actor, space, "draft.saved", d.ID)
	})
}
func prepareCatalog(ctx context.Context, tx *sql.Tx, space, id string, revision int64) (b catalog.Bundle, err error) {
	d, err := catalogDraft(ctx, tx, space, "agent", id)
	if err != nil {
		return b, err
	}
	if d.Revision != revision {
		return b, catalog.ErrDraft
	}
	if d.Archived {
		return b, catalog.ErrConfig
	}
	c, err := catalog.ValidateDocument(d.Kind, d.Name, d.Document, true)
	if err != nil {
		return b, err
	}
	b = catalog.Bundle{FormatVersion: 1, DefinitionID: id, Kind: d.Kind, Name: d.Name, Revision: revision, Document: d.Document, Config: c, Bindings: []catalog.Binding{}}
	m, err := scanModel(tx.QueryRowContext(ctx, "SELECT "+modelColumns+" FROM model_configs m WHERE m.space_id=? AND m.id=? AND m.enabled=TRUE", space, c.Model).Scan)
	if err != nil {
		return b, err
	}
	if c.Context.MaxInputTokens+c.Context.MaxTokens > m.ContextWindow || c.Context.MaxTokens > m.MaxOutputTokens || !identity.SupportedModelProvider(m.Provider) {
		return b, identity.ErrCapability
	}
	b.Model = &m
	for _, ref := range c.Skills {
		var binding catalog.Binding
		err = tx.QueryRowContext(ctx, `SELECT v.definition_id,v.id,v.label,o.sha256 FROM skill_versions v
			JOIN definitions d ON d.space_id=v.space_id AND d.id=v.definition_id
			JOIN content_objects o ON o.space_id=v.space_id AND o.id=v.content_id
			WHERE v.space_id=? AND v.definition_id=? AND v.label=? AND v.archived=FALSE AND d.archived=FALSE`, space, ref.ID, ref.Version).Scan(&binding.SkillID, &binding.VersionID, &binding.Version, &binding.SHA256)
		if err != nil {
			return b, err
		}
		b.Bindings = append(b.Bindings, binding)
	}
	return b, nil
}
func (s *Store) CatalogPrepare(ctx context.Context, actor, space, id string, revision int64) (b catalog.Bundle, err error) {
	err = s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		var e error
		b, e = prepareCatalog(ctx, tx, space, id, revision)
		return e
	})
	return
}
func (s *Store) CatalogPublish(ctx context.Context, actor, space string, v *catalog.Version) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		b := v.Bundle
		if b.Kind == "skill" {
			d, err := catalogDraft(ctx, tx, space, "skill", v.DefinitionID)
			if err != nil {
				return err
			}
			if d.Revision != b.Revision || d.ContentID != v.ContentID || d.Archived {
				return catalog.ErrDraft
			}
			o, err := scanObject(tx.QueryRowContext(ctx, "SELECT "+objectColumns+" FROM content_objects WHERE space_id=? AND id=? AND state='ready' AND kind=?", space, v.ContentID, resource.SkillPackageKind).Scan)
			if err != nil {
				return err
			}
			if o.SHA256 != v.SHA256 {
				return storage.ErrIntegrity
			}
			if err = assignPublishLabel(ctx, tx, space, v); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO skill_versions(space_id,id,definition_id,label,content_id,created_at) VALUES(?,?,?,?,?,?)", space, v.ID, v.DefinitionID, v.Label, v.ContentID, v.CreatedAt)
			if err = publishError(err); err != nil {
				return err
			}
			return audit(ctx, tx, actor, space, "definition.published", v.ID)
		}
		current, err := prepareCatalog(ctx, tx, space, v.DefinitionID, b.Revision)
		if err != nil {
			return err
		}
		if !catalog.Equal(current, b) {
			return catalog.ErrDraft
		}
		o, err := scanObject(tx.QueryRowContext(ctx, "SELECT "+objectColumns+" FROM content_objects WHERE space_id=? AND id=? AND state='ready' AND kind='definition.bundle'", space, v.ContentID).Scan)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(b)
		sum := sha256.Sum256(raw)
		if o.SHA256 != v.SHA256 || hex.EncodeToString(sum[:]) != o.SHA256 {
			return storage.ErrIntegrity
		}
		if err = assignPublishLabel(ctx, tx, space, v); err != nil {
			return err
		}
		var label any = v.Label
		if v.Debug {
			label = nil
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO definition_versions(space_id,id,definition_id,label,debug,content_id,sha256,bundle,created_at) VALUES(?,?,?,?,?,?,?,?,?)", space, v.ID, v.DefinitionID, label, v.Debug, v.ContentID, v.SHA256, raw, v.CreatedAt)
		if err = publishError(err); err != nil {
			return err
		}
		for i, binding := range b.Bindings {
			if _, err = tx.ExecContext(ctx, "INSERT INTO definition_dependencies(space_id,version_id,ordinal,skill_id,skill_version_id) VALUES(?,?,?,?,?)", space, v.ID, i, binding.SkillID, binding.VersionID); err != nil {
				return err
			}
		}
		action := "definition.published"
		if v.Debug {
			action = "definition.snapshot.created"
		}
		return audit(ctx, tx, actor, space, action, v.ID)
	})
}

// The publisher already holds the draft row lock, which serializes numbering
// and insertion for a definition. Use a locking read to see the previous commit.
func assignPublishLabel(ctx context.Context, tx *sql.Tx, space string, v *catalog.Version) error {
	if v.Debug || v.Label != "" {
		return nil
	}
	const number = "CAST(SUBSTRING(label, 2) AS DECIMAL(64,0))"
	err := tx.QueryRowContext(ctx, "SELECT CONCAT('v', "+number+" + 1) FROM "+versionTable(v.Bundle.Kind)+
		" WHERE space_id=? AND definition_id=? AND label REGEXP '^v[0-9]+$' ORDER BY "+number+" DESC LIMIT 1 FOR UPDATE",
		space, v.DefinitionID).Scan(&v.Label)
	if errors.Is(err, sql.ErrNoRows) {
		v.Label = "v1"
		return nil
	}
	if err == nil && !catalog.ValidLabel(v.Label) {
		return catalog.ErrConfig
	}
	return err
}

func publishError(err error) error {
	var sqlerr *mysql.MySQLError
	if errors.As(err, &sqlerr) && sqlerr.Number == 1062 {
		return catalog.ErrVersion
	}
	return err
}

const agentVersionSelect = "SELECT v.id,v.definition_id,COALESCE(v.label,''),v.debug,v.archived,v.content_id,v.sha256,v.created_at,v.bundle FROM definition_versions v"
const agentVersionMetadataSelect = "SELECT v.id,v.definition_id,COALESCE(v.label,''),v.debug,v.archived,v.content_id,v.sha256,v.created_at,NULL FROM definition_versions v"
const skillVersionSelect = "SELECT v.id,v.definition_id,v.label,FALSE,v.archived,v.content_id,o.sha256,v.created_at,NULL FROM skill_versions v JOIN content_objects o ON o.space_id=v.space_id AND o.id=v.content_id"

func versionTable(kind string) string {
	if kind == "skill" {
		return "skill_versions"
	}
	return "definition_versions"
}

func scanVersion(scan func(...any) error) (v catalog.Version, err error) {
	var raw []byte
	err = scan(&v.ID, &v.DefinitionID, &v.Label, &v.Debug, &v.Archived, &v.ContentID, &v.SHA256, &v.CreatedAt, &raw)
	if err == nil && raw != nil {
		err = json.Unmarshal(raw, &v.Bundle)
	}
	return
}
func (s *Store) CatalogVersions(ctx context.Context, actor, space, kind, id string, debug bool, q identity.Query) ([]catalog.Version, error) {
	return s.CatalogVersionsWithOptions(ctx, actor, space, kind, id, debug, q, catalog.VersionListOptions{IncludeBundle: true})
}

func (s *Store) CatalogVersionsWithOptions(ctx context.Context, actor, space, kind, id string, debug bool, q identity.Query, opt catalog.VersionListOptions) (items []catalog.Version, err error) {
	items = []catalog.Version{}
	err = s.scopedRead(ctx, actor, space, false, func(qr sqlQuerier) error {
		if _, e := catalogDefinition(ctx, qr, space, kind, id); e != nil {
			return e
		}
		var rows *sql.Rows
		var e error
		if kind == "skill" {
			if debug {
				return nil
			}
			query := skillVersionSelect + " WHERE v.space_id=? AND v.definition_id=?"
			args := []any{space, id}
			if opt.Archived != nil {
				query += " AND v.archived=?"
				args = append(args, *opt.Archived)
			}
			query += " AND v.id>? ORDER BY v.id LIMIT ?"
			args = append(args, q.After, q.Limit)
			rows, e = qr.QueryContext(ctx, query, args...)
		} else {
			selectClause := agentVersionSelect
			if !opt.IncludeBundle {
				selectClause = agentVersionMetadataSelect
			}
			query := selectClause + " WHERE v.space_id=? AND v.definition_id=? AND v.debug=?"
			args := []any{space, id, debug}
			if opt.Archived != nil {
				query += " AND v.archived=?"
				args = append(args, *opt.Archived)
			}
			query += " AND v.id>? ORDER BY v.id LIMIT ?"
			args = append(args, q.After, q.Limit)
			rows, e = qr.QueryContext(ctx, query, args...)
		}
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			v, e := scanVersion(rows.Scan)
			if e != nil {
				return e
			}
			items = append(items, v)
		}
		return rows.Err()
	})
	return
}
func (s *Store) CatalogVersion(ctx context.Context, actor, space, kind, id, version string) (v catalog.Version, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		if _, e := catalogDefinition(ctx, q, space, kind, id); e != nil {
			return e
		}
		var e error
		query := agentVersionSelect
		if kind == "skill" {
			query = skillVersionSelect
		}
		v, e = scanVersion(q.QueryRowContext(ctx, query+" WHERE v.space_id=? AND v.definition_id=? AND v.id=?", space, id, version).Scan)
		return e
	})
	return
}
func (s *Store) LatestFormalVersion(ctx context.Context, actor, space, kind, id string) (v catalog.Version, published bool, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		d, e := catalogDefinition(ctx, q, space, kind, id)
		if e != nil {
			return e
		}
		var count int
		if kind == "skill" {
			if e = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM skill_versions WHERE space_id=? AND definition_id=?", space, id).Scan(&count); e != nil {
				return e
			}
			published = count > 0
			if d.Archived || !published {
				return nil
			}
			v, e = scanVersion(q.QueryRowContext(ctx, skillVersionSelect+" WHERE v.space_id=? AND v.definition_id=? AND v.archived=FALSE ORDER BY v.created_at DESC, v.id DESC LIMIT 1", space, id).Scan)
		} else {
			if e = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM definition_versions WHERE space_id=? AND definition_id=? AND debug=FALSE", space, id).Scan(&count); e != nil {
				return e
			}
			published = count > 0
			if !published {
				return nil
			}
			v, e = scanVersion(q.QueryRowContext(ctx, agentVersionSelect+" WHERE v.space_id=? AND v.definition_id=? AND v.debug=FALSE AND v.archived=FALSE ORDER BY v.created_at DESC, v.id DESC LIMIT 1", space, id).Scan)
		}
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	})
	return
}
func (s *Store) CatalogReferences(ctx context.Context, actor, space, kind, id, version string, q identity.Query) (items []catalog.Reference, err error) {
	items = []catalog.Reference{}
	err = s.scopedRead(ctx, actor, space, false, func(qr sqlQuerier) error {
		if _, e := catalogDefinition(ctx, qr, space, kind, id); e != nil {
			return e
		}
		var found string
		if e := qr.QueryRowContext(ctx, "SELECT id FROM "+versionTable(kind)+" WHERE space_id=? AND definition_id=? AND id=?", space, id, version).Scan(&found); e != nil {
			return e
		}
		rows, e := qr.QueryContext(ctx, "SELECT v.id,d.id,d.name,COALESCE(v.label,''),v.debug FROM definition_dependencies dep JOIN definition_versions v ON v.space_id=dep.space_id AND v.id=dep.version_id JOIN definitions d ON d.space_id=v.space_id AND d.id=v.definition_id WHERE dep.space_id=? AND dep.skill_version_id=? AND v.id>? ORDER BY v.id LIMIT ?", space, version, q.After, q.Limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v catalog.Reference
			if e = rows.Scan(&v.ID, &v.DefinitionID, &v.Name, &v.Label, &v.Debug); e != nil {
				return e
			}
			items = append(items, v)
		}
		return rows.Err()
	})
	return
}

// CatalogSkillUsage resolves all referencing Agent drafts and versions under a
// single non-locking space membership check.
func (s *Store) CatalogSkillUsage(ctx context.Context, actor, space, skillID string) (result []catalog.SkillUsage, err error) {
	err = s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		if _, e := catalogDefinition(ctx, q, space, "skill", skillID); e != nil {
			return e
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

		draftRows, e := q.QueryContext(ctx,
			"SELECT d.id,d.name,dd.document FROM definitions d JOIN definition_drafts dd ON dd.space_id=d.space_id AND dd.definition_id=d.id WHERE d.space_id=? AND d.kind='agent'",
			space)
		if e != nil {
			return e
		}
		for draftRows.Next() {
			var agentID, name string
			var raw []byte
			if e = draftRows.Scan(&agentID, &name, &raw); e != nil {
				draftRows.Close()
				return e
			}
			var doc catalog.Document
			if len(raw) > 0 && json.Unmarshal(raw, &doc) == nil && catalog.DraftUsesSkill(doc.ConfigYAML, skillID) {
				ensure(agentID, name).InDraft = true
			}
		}
		if e = draftRows.Err(); e != nil {
			draftRows.Close()
			return e
		}
		draftRows.Close()

		refRows, e := q.QueryContext(ctx,
			`SELECT v.id,d.id,d.name,COALESCE(v.label,''),v.debug
			 FROM definition_dependencies dep
			 JOIN definition_versions v ON v.space_id=dep.space_id AND v.id=dep.version_id
			 JOIN definitions d ON d.space_id=v.space_id AND d.id=v.definition_id
			 WHERE dep.space_id=? AND dep.skill_id=?`,
			space, skillID)
		if e != nil {
			return e
		}
		defer refRows.Close()
		for refRows.Next() {
			var verID, agentID, name, label string
			var debug bool
			if e = refRows.Scan(&verID, &agentID, &name, &label, &debug); e != nil {
				return e
			}
			u := ensure(agentID, name)
			formatted := catalog.FormatSkillUsageLabel(verID, label, debug)
			if !seenVersion[agentID][formatted] {
				seenVersion[agentID][formatted] = true
				u.Versions = append(u.Versions, formatted)
			}
		}
		if e = refRows.Err(); e != nil {
			return e
		}

		result = make([]catalog.SkillUsage, 0, len(byAgent))
		for _, u := range byAgent {
			result = append(result, *u)
		}
		result = catalog.SortSkillUsage(result)
		return nil
	})
	return
}

// CatalogSkillDescriptionTargets resolves latest formal skill versions and
// fallback draft objects for a batch of Skill IDs under a single non-locking
// space membership check.
func (s *Store) CatalogSkillDescriptionTargets(ctx context.Context, actor, space string, ids []string) (map[string]catalog.SkillDescriptionTarget, error) {
	targets := make(map[string]catalog.SkillDescriptionTarget, len(ids))
	if len(ids) == 0 {
		return targets, nil
	}
	args := make([]any, 1, len(ids)+1)
	args[0] = space
	for _, id := range ids {
		args = append(args, id)
	}
	placeholders := strings.Repeat("?,", len(ids)-1) + "?"
	err := s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		// 1. Latest non-archived formal versions for non-archived skills.
		verRows, e := q.QueryContext(ctx,
			`SELECT v.id,v.definition_id,v.label,v.archived,v.content_id,v.created_at,`+
				`o.space_id,o.id,o.kind,o.media_type,o.size,o.sha256,o.object_key,o.tos_uri,o.etag,o.version_id,o.state `+
				`FROM skill_versions v `+
				`JOIN definitions d ON d.space_id=v.space_id AND d.id=v.definition_id `+
				`JOIN content_objects o ON o.space_id=v.space_id AND o.id=v.content_id `+
				`WHERE v.space_id=? AND v.definition_id IN (`+placeholders+`) AND d.kind='skill' AND d.archived=FALSE AND v.archived=FALSE `+
				`ORDER BY v.definition_id, v.created_at DESC, v.id DESC`,
			args...)
		if e != nil {
			return e
		}
		for verRows.Next() {
			var v catalog.Version
			var o storage.Object
			if e = verRows.Scan(
				&v.ID, &v.DefinitionID, &v.Label, &v.Archived, &v.ContentID, &v.CreatedAt,
				&o.SpaceID, &o.ID, &o.Kind, &o.MediaType, &o.Size, &o.SHA256, &o.Key, &o.URI, &o.ETag, &o.VersionID, &o.State,
			); e != nil {
				verRows.Close()
				return e
			}
			if _, exists := targets[v.DefinitionID]; exists {
				continue
			}
			v.SHA256 = o.SHA256
			objCopy := o
			v.Object = &objCopy
			verCopy := v
			targets[v.DefinitionID] = catalog.SkillDescriptionTarget{
				ID:      v.DefinitionID,
				Version: &verCopy,
			}
		}
		if e = verRows.Err(); e != nil {
			verRows.Close()
			return e
		}
		verRows.Close()

		// 2. Draft fallback objects for skills without a formal version (or archived).
		draftRows, e := q.QueryContext(ctx,
			`SELECT sd.definition_id,sd.content_id,`+
				`o.space_id,o.id,o.kind,o.media_type,o.size,o.sha256,o.object_key,o.tos_uri,o.etag,o.version_id,o.state `+
				`FROM skill_drafts sd `+
				`JOIN definitions d ON d.space_id=sd.space_id AND d.id=sd.definition_id `+
				`JOIN content_objects o ON o.space_id=sd.space_id AND o.id=sd.content_id `+
				`WHERE sd.space_id=? AND sd.definition_id IN (`+placeholders+`) AND d.kind='skill'`,
			args...)
		if e != nil {
			return e
		}
		defer draftRows.Close()
		for draftRows.Next() {
			var defID, contentID string
			var o storage.Object
			if e = draftRows.Scan(
				&defID, &contentID,
				&o.SpaceID, &o.ID, &o.Kind, &o.MediaType, &o.Size, &o.SHA256, &o.Key, &o.URI, &o.ETag, &o.VersionID, &o.State,
			); e != nil {
				return e
			}
			target := targets[defID]
			target.ID = defID
			objCopy := o
			target.DraftObj = &objCopy
			target.DraftID = contentID
			targets[defID] = target
		}
		return draftRows.Err()
	})
	return targets, err
}

func (s *Store) CatalogState(ctx context.Context, actor, space, kind, id, version, action string, archived bool) error {
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		if _, err := catalogDefinition(ctx, tx, space, kind, id); err != nil {
			return err
		}
		var err error
		if action == "archive" {
			_, err = tx.ExecContext(ctx, "UPDATE definitions SET archived=? WHERE space_id=? AND id=?", archived, space, id)
		} else {
			var found string
			table := versionTable(kind)
			if err = tx.QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE space_id=? AND definition_id=? AND id=?", space, id, version).Scan(&found); err != nil {
				return err
			}
			switch action {
			case "version.archive":
				_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET archived=? WHERE space_id=? AND id=?", archived, space, version)
			case "delete":
				// Published content is retained; referenced versions have a specific conflict.
				var n int
				if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM definition_dependencies WHERE space_id=? AND skill_version_id=?", space, version).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return catalog.ErrReferenced
				}
				return catalog.ErrConfig
			default:
				return catalog.ErrConfig
			}
		}
		if err != nil {
			return err
		}
		return audit(ctx, tx, actor, space, "definition."+action, id)
	})
}

func (s *Store) CatalogDelete(ctx context.Context, actor, space, kind, id string) error {
	if kind != "skill" && kind != "agent" {
		return catalog.ErrConfig
	}
	return s.scoped(ctx, actor, space, false, func(tx *sql.Tx) error {
		if _, err := catalogDefinition(ctx, tx, space, kind, id); err != nil {
			return err
		}
		var stmts []string
		if kind == "skill" {
			stmts = []string{
				"DELETE FROM definition_dependencies WHERE space_id=? AND skill_id=?",
				"DELETE FROM skill_versions WHERE space_id=? AND definition_id=?",
				"DELETE FROM skill_drafts WHERE space_id=? AND definition_id=?",
				"DELETE FROM definitions WHERE space_id=? AND kind='skill' AND id=?",
			}
		} else {
			stmts = []string{
				"DELETE FROM definition_dependencies WHERE space_id=? AND version_id IN (SELECT id FROM definition_versions WHERE space_id=? AND definition_id=?)",
				"DELETE FROM definition_versions WHERE space_id=? AND definition_id=?",
				"DELETE FROM definition_drafts WHERE space_id=? AND definition_id=?",
				"DELETE FROM definitions WHERE space_id=? AND kind='agent' AND id=?",
			}
		}
		for _, stmt := range stmts {
			var err error
			if strings.Count(stmt, "?") == 3 {
				_, err = tx.ExecContext(ctx, stmt, space, space, id)
			} else {
				_, err = tx.ExecContext(ctx, stmt, space, id)
			}
			if err != nil {
				return err
			}
		}
		return audit(ctx, tx, actor, space, "definition.deleted", id)
	})
}
