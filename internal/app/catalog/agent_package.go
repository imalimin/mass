package catalog

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type AgentPackageExport struct {
	AgentID  string
	Name     string
	Revision int64
	Size     int64
	File     *os.File
}

func (e *AgentPackageExport) Close() error {
	if e == nil || e.File == nil {
		return nil
	}
	name := e.File.Name()
	err := e.File.Close()
	_ = os.Remove(name)
	return err
}

// ExportAgentPackage builds a portable ZIP containing the Agent's AGENTS.md
// together with all bound Skills (each under skills/<skill_name>/ with SKILL.md,
// explicit directories, and verified resource files).
func (s *Service) ExportAgentPackage(ctx context.Context, actor, space, id string) (*AgentPackageExport, error) {
	draft, err := s.Draft(ctx, actor, space, "agent", id)
	if err != nil {
		return nil, err
	}
	skills, err := parseAgentSkillRefs(draft.Document.ConfigYAML)
	if err != nil {
		return nil, err
	}

	tmp, err := os.CreateTemp("", "mass-agent-export-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
	}

	zw := zip.NewWriter(tmp)
	writeEntry := func(entryPath string, data []byte) error {
		w, err := zw.Create(entryPath)
		if err == nil {
			_, err = w.Write(data)
		}
		return err
	}

	if err := writeEntry("AGENTS.md", []byte(draft.Document.Markdown)); err != nil {
		cleanup()
		return nil, err
	}

	usedFolders := map[string]int{}
	for _, ref := range skills {
		if err := s.writeExportedSkill(ctx, actor, space, ref, usedFolders, zw, writeEntry); err != nil {
			cleanup()
			return nil, err
		}
	}

	if err := zw.Close(); err != nil {
		cleanup()
		return nil, err
	}
	info, err := tmp.Stat()
	if err != nil {
		cleanup()
		return nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, err
	}

	// Recheck current membership after remote reads.
	current, err := s.Repo.CatalogDraft(ctx, actor, space, "agent", id)
	if err != nil {
		cleanup()
		return nil, err
	}

	return &AgentPackageExport{
		AgentID:  id,
		Name:     draft.Name,
		Revision: current.Revision,
		Size:     info.Size(),
		File:     tmp,
	}, nil
}

func parseAgentSkillRefs(configYAML string) ([]SkillRef, error) {
	if strings.TrimSpace(configYAML) == "" {
		return nil, nil
	}
	var raw struct {
		Skills []SkillRef `json:"skills"`
	}
	if err := json.Unmarshal([]byte(configYAML), &raw); err != nil {
		return nil, ErrConfig
	}
	seen := map[string]bool{}
	out := make([]SkillRef, 0, len(raw.Skills))
	for _, ref := range raw.Skills {
		if !storage.ValidID(ref.ID) || seen[ref.ID] {
			continue
		}
		seen[ref.ID] = true
		out = append(out, ref)
	}
	return out, nil
}

func (s *Service) resolveSkillPackageForExport(ctx context.Context, actor, space string, ref SkillRef) (contentID, expectedSHA string, err error) {
	if ref.Version == "" || ref.Version == Latest {
		if repo, ok := s.Repo.(formalVersions); ok {
			v, _, err := repo.LatestFormalVersion(ctx, actor, space, "skill", ref.ID)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return "", "", err
			}
			if v.ID != "" {
				return v.ContentID, v.SHA256, nil
			}
		} else {
			best, found, err := s.findSkillVersion(ctx, actor, space, ref.ID, "")
			if err != nil {
				return "", "", err
			}
			if found {
				return best.ContentID, best.SHA256, nil
			}
		}
		draft, err := s.Repo.CatalogDraft(ctx, actor, space, "skill", ref.ID)
		if err != nil {
			return "", "", err
		}
		if draft.ContentID == "" {
			return "", "", identity.ErrNotFound
		}
		return draft.ContentID, "", nil
	}

	v, found, err := s.findSkillVersion(ctx, actor, space, ref.ID, ref.Version)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", identity.ErrNotFound
	}
	return v.ContentID, v.SHA256, nil
}

func (s *Service) findSkillVersion(ctx context.Context, actor, space, skillID, label string) (Version, bool, error) {
	var best Version
	found := false
	for after := ""; ; {
		items, err := s.Repo.CatalogVersions(ctx, actor, space, "skill", skillID, false, identity.Query{After: after, Limit: 100})
		if err != nil {
			return Version{}, false, err
		}
		for _, v := range items {
			if v.Debug {
				continue
			}
			if label != "" {
				if v.Label == label {
					return v, true, nil
				}
				continue
			}
			if v.Archived {
				continue
			}
			if !found || v.CreatedAt.After(best.CreatedAt) || (v.CreatedAt.Equal(best.CreatedAt) && v.ID > best.ID) {
				best = v
				found = true
			}
		}
		if len(items) < 100 {
			break
		}
		after = items[len(items)-1].ID
	}
	return best, found, nil
}

func (s *Service) writeExportedSkill(
	ctx context.Context,
	actor, space string,
	ref SkillRef,
	usedFolders map[string]int,
	zw *zip.Writer,
	writeEntry func(string, []byte) error,
) error {
	contentID, expectedSHA, err := s.resolveSkillPackageForExport(ctx, actor, space, ref)
	if err != nil {
		return err
	}
	object, file, err := s.Content.Read(ctx, actor, space, contentID)
	if err != nil {
		return err
	}
	defer file.Close()

	bundle, err := decodeSkillBundle(object, file, expectedSHA)
	if err != nil {
		return err
	}
	if bundle.DefinitionID != ref.ID || !ValidName(bundle.Name) {
		return storage.ErrIntegrity
	}
	if _, err := ValidateDocument("skill", bundle.Name, bundle.Document, true); err != nil {
		return err
	}

	source, err := resource.OpenSkillPackage(file, object)
	if err != nil {
		return err
	}

	baseName := bundle.Name
	usedFolders[baseName]++
	folderName := baseName
	if usedFolders[baseName] > 1 {
		folderName = fmt.Sprintf("%s-%d", baseName, usedFolders[baseName])
	}
	root := path.Join("skills", folderName)

	if err := writeEntry(path.Join(root, resource.SkillDocumentPath), []byte(bundle.Document.Markdown)); err != nil {
		return err
	}
	for _, dir := range bundle.Document.Directories {
		if _, err := zw.Create(path.Join(root, dir) + "/"); err != nil {
			return err
		}
	}
	for _, asset := range bundle.Document.Assets {
		data, err := resource.ReadSkillEntry(source, asset.Path, MaxResource)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != asset.Size || hex.EncodeToString(sum[:]) != asset.SHA256 {
			return storage.ErrIntegrity
		}
		if err := writeEntry(path.Join(root, asset.Path), data); err != nil {
			return err
		}
	}
	return nil
}
