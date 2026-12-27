package catalog

import (
	"context"
	"strings"
	"sync"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"go.yaml.in/yaml/v4"
)

// SkillDescriptionTarget identifies the skill package (latest formal version or
// fallback draft) used to extract SKILL.md frontmatter description without
// issuing per-skill authorization or catalog index lookups.
type SkillDescriptionTarget struct {
	ID       string
	Version  *Version
	DraftObj *storage.Object
	DraftID  string
}

type skillDescriptionBatchRepository interface {
	CatalogSkillDescriptionTargets(ctx context.Context, actor, space string, ids []string) (map[string]SkillDescriptionTarget, error)
}

func extractSkillFrontmatter(markdown string) (string, bool) {
	text := strings.TrimPrefix(markdown, "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	firstLine, rest, ok := strings.Cut(text, "\n")
	if !ok || strings.TrimRight(firstLine, " \t") != "---" {
		return "", false
	}
	var block strings.Builder
	closed := false
	for len(rest) > 0 {
		line, next, hasNewline := strings.Cut(rest, "\n")
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "---" || trimmed == "..." {
			closed = true
			break
		}
		block.WriteString(line)
		block.WriteByte('\n')
		if !hasNewline {
			break
		}
		rest = next
	}
	if !closed {
		return "", false
	}
	return block.String(), true
}

// ExtractSkillDescription parses the description field from leading YAML
// frontmatter in SKILL.md. Missing or invalid frontmatter returns "".
func ExtractSkillDescription(markdown string) string {
	block, ok := extractSkillFrontmatter(markdown)
	if !ok {
		return ""
	}
	var frontmatter struct {
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(block), &frontmatter); err != nil {
		return ""
	}
	return strings.TrimSpace(frontmatter.Description)
}

// ExtractSkillName parses the name field from leading YAML frontmatter in
// SKILL.md. Missing or invalid frontmatter returns "".
func ExtractSkillName(markdown string) string {
	block, ok := extractSkillFrontmatter(markdown)
	if !ok {
		return ""
	}
	var frontmatter struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal([]byte(block), &frontmatter); err != nil {
		return ""
	}
	return strings.TrimSpace(frontmatter.Name)
}

// SkillDescription extracts a Skill's description from its latest non-archived
// formal version's SKILL.md, falling back to the current draft when unpublished.
func (s *Service) SkillDescription(ctx context.Context, actor, space, id string) string {
	if skill, ok := s.BuiltinRegistry.Get(id); ok {
		return skill.Description
	}
	if finder, ok := s.Repo.(interface {
		LatestFormalVersion(context.Context, string, string, string, string) (Version, bool, error)
	}); ok {
		if latest, _, err := finder.LatestFormalVersion(ctx, actor, space, "skill", id); err == nil && latest.ID != "" {
			if full, err := s.Version(ctx, actor, space, "skill", id, latest.ID); err == nil {
				return ExtractSkillDescription(full.Bundle.Document.Markdown)
			}
		}
	} else {
		var latest Version
		after := ""
		for {
			versions, err := s.Repo.CatalogVersions(ctx, actor, space, "skill", id, false, identity.Query{After: after, Limit: 100})
			if err != nil || len(versions) == 0 {
				break
			}
			for _, v := range versions {
				if v.Archived || v.Debug {
					continue
				}
				if latest.ID == "" || v.CreatedAt.After(latest.CreatedAt) || (v.CreatedAt.Equal(latest.CreatedAt) && v.ID > latest.ID) {
					latest = v
				}
			}
			if len(versions) < 100 {
				break
			}
			after = versions[len(versions)-1].ID
		}
		if latest.ID != "" {
			if full, err := s.Version(ctx, actor, space, "skill", id, latest.ID); err == nil {
				return ExtractSkillDescription(full.Bundle.Document.Markdown)
			}
		}
	}
	if draft, err := s.Draft(ctx, actor, space, "skill", id); err == nil {
		return ExtractSkillDescription(draft.Document.Markdown)
	}
	return ""
}

// SkillDescriptions resolves SKILL.md descriptions for a page of Skills in one
// authorized batch lookup instead of per-skill N+1 repository calls.
func (s *Service) SkillDescriptions(ctx context.Context, actor, space string, ids []string) map[string]string {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out
	}
	customIDs := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if skill, ok := s.BuiltinRegistry.Get(id); ok {
			out[id] = skill.Description
			continue
		}
		customIDs = append(customIDs, id)
	}
	if len(customIDs) == 0 {
		return out
	}
	batchRepo, ok := s.Repo.(skillDescriptionBatchRepository)
	if !ok {
		for _, id := range customIDs {
			out[id] = s.SkillDescription(ctx, actor, space, id)
		}
		return out
	}
	targets, err := batchRepo.CatalogSkillDescriptionTargets(ctx, actor, space, customIDs)
	if err != nil {
		return out
	}
	if len(targets) == 0 {
		return out
	}
	if len(customIDs) == 1 {
		id := customIDs[0]
		if target, exists := targets[id]; exists {
			out[id] = s.skillDescriptionFromTarget(ctx, actor, space, target)
		}
		return out
	}
	workers := min(versionHydrationConcurrency, len(customIDs))
	jobs := make(chan string, len(customIDs))
	for _, id := range customIDs {
		if _, exists := targets[id]; exists {
			jobs <- id
		}
	}
	close(jobs)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				desc := s.skillDescriptionFromTarget(ctx, actor, space, targets[id])
				mu.Lock()
				out[id] = desc
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return out
}

func (s *Service) skillDescriptionFromTarget(ctx context.Context, actor, space string, target SkillDescriptionTarget) string {
	if target.Version != nil && target.Version.ID != "" {
		v := *target.Version
		if b, _, err := s.readSkillBundleVersion(ctx, actor, space, &v); err == nil {
			return ExtractSkillDescription(b.Document.Markdown)
		}
	}
	if target.DraftObj != nil && target.DraftObj.Key != "" {
		obj := *target.DraftObj
		if manifest, markdown, objectID, ok := s.cache().getSkill(space, obj.ID, obj.SHA256); ok {
			if b, err := decodeSkillBundleParts(manifest, markdown, objectID); err == nil {
				return ExtractSkillDescription(b.Document.Markdown)
			}
		}
		if f, err := s.Content.ReadVerified(ctx, obj); err == nil {
			defer f.Close()
			if b, manifest, markdown, err := decodeSkillBundleWithParts(obj, f, obj.SHA256); err == nil {
				s.cache().putSkill(space, obj.ID, obj.SHA256, manifest, markdown, obj.ID)
				return ExtractSkillDescription(b.Document.Markdown)
			}
		}
	}
	if target.DraftID != "" {
		if b, err := s.readSkillBundle(ctx, actor, space, target.DraftID, ""); err == nil {
			return ExtractSkillDescription(b.Document.Markdown)
		}
	}
	return ""
}
