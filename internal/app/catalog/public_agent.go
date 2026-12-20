package catalog

import (
	"context"
	"errors"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

var ErrAgentNotPublic = errors.New("agent_not_public")

type publicAgentRepository interface {
	SetAgentVisibility(context.Context, string, string, string, Visibility) (Definition, error)
	PublicAgentVersion(context.Context, string, string, string) (Definition, Version, storage.Object, error)
	WithPublicAgent(context.Context, string, string, string, func() error) error
	PublishedSkillObject(context.Context, string, string, string) (storage.Object, error)
	PublishedAgentObject(context.Context, string, string, string) (storage.Object, error)
}

type PublicSubagent struct {
	Binding SubagentBinding
	Version Version
	Skills  []Bundle
}

type PublicAgent struct {
	Name      string
	Version   Version
	Skills    []Bundle
	Subagents []PublicSubagent
}

func (s *Service) SetAgentVisibility(ctx context.Context, actor, space, id string, visibility Visibility) (Definition, error) {
	if visibility != VisibilitySpace && visibility != VisibilityPublic {
		return Definition{}, identity.ErrInvalid
	}
	repo, ok := s.Repo.(publicAgentRepository)
	if !ok {
		return Definition{}, identity.ErrNotFound
	}
	return repo.SetAgentVisibility(ctx, actor, space, id, visibility)
}

func (s *Service) PublicAgentAvailable(ctx context.Context, space, agent string) (bool, error) {
	repo, ok := s.Repo.(publicAgentRepository)
	if !ok {
		return false, nil
	}
	_, _, _, err := repo.PublicAgentVersion(ctx, space, agent, "")
	if errors.Is(err, ErrAgentNotPublic) {
		return false, nil
	}
	return err == nil, err
}

// AgentVersionLabel resolves the display label and debug flag for a fixed Agent
// version on a local or cross-space session. Missing or inaccessible versions
// return empty metadata so session reads stay resilient.
func (s *Service) AgentVersionLabel(ctx context.Context, actor, space, sourceSpace, agentID, versionID string) (string, bool) {
	if s == nil || s.Repo == nil || agentID == "" || versionID == "" {
		return "", false
	}
	if sourceSpace != "" && sourceSpace != space {
		repo, ok := s.Repo.(publicAgentRepository)
		if !ok {
			return "", false
		}
		_, ver, _, err := repo.PublicAgentVersion(ctx, sourceSpace, agentID, versionID)
		if err != nil {
			return "", false
		}
		return ver.Label, ver.Debug
	}
	ver, err := s.Repo.CatalogVersion(ctx, actor, space, "agent", agentID, versionID)
	if err != nil {
		return "", false
	}
	return ver.Label, ver.Debug
}

func (s *Service) LoadPublicAgent(ctx context.Context, space, agent string) (PublicAgent, error) {
	repo, ok := s.Repo.(publicAgentRepository)
	if !ok {
		return PublicAgent{}, ErrAgentNotPublic
	}
	definition, version, object, err := repo.PublicAgentVersion(ctx, space, agent, "")
	if err != nil {
		return PublicAgent{}, err
	}
	if err := s.loadAgentFromObject(ctx, space, object, &version); err != nil {
		return PublicAgent{}, err
	}
	if version.Bundle.DefinitionID != agent || version.Bundle.Kind != "agent" || version.Bundle.Model == nil || version.Bundle.Config == nil || version.Bundle.Model.ID != version.Bundle.Config.Model {
		return PublicAgent{}, storage.ErrIntegrity
	}
	result := PublicAgent{Name: definition.Name, Version: version, Skills: make([]Bundle, 0, len(version.Bundle.Bindings))}
	for _, binding := range version.Bundle.Bindings {
		object, err := repo.PublishedSkillObject(ctx, space, binding.SkillID, binding.VersionID)
		if err != nil {
			return PublicAgent{}, err
		}
		if object.SHA256 != binding.SHA256 {
			return PublicAgent{}, storage.ErrIntegrity
		}
		bundle, err := s.readPublishedSkill(ctx, object)
		if err != nil {
			return PublicAgent{}, err
		}
		if bundle.DefinitionID != binding.SkillID {
			return PublicAgent{}, storage.ErrIntegrity
		}
		result.Skills = append(result.Skills, bundle)
	}
	for _, sub := range version.Bundle.SubagentBindings {
		subObj, err := repo.PublishedAgentObject(ctx, space, sub.AgentID, sub.VersionID)
		if err != nil {
			return PublicAgent{}, err
		}
		if subObj.SHA256 != sub.SHA256 {
			return PublicAgent{}, storage.ErrIntegrity
		}
		subVer := Version{ID: sub.VersionID, DefinitionID: sub.AgentID, Label: sub.Version, ContentID: subObj.ID, SHA256: subObj.SHA256}
		if err := s.loadAgentFromObject(ctx, space, subObj, &subVer); err != nil {
			return PublicAgent{}, err
		}
		if subVer.Bundle.DefinitionID != sub.AgentID || subVer.Bundle.Kind != "agent" || subVer.Bundle.Config == nil {
			return PublicAgent{}, storage.ErrIntegrity
		}
		subSkills := make([]Bundle, 0, len(subVer.Bundle.Bindings))
		for _, sb := range subVer.Bundle.Bindings {
			skObj, err := repo.PublishedSkillObject(ctx, space, sb.SkillID, sb.VersionID)
			if err != nil {
				return PublicAgent{}, err
			}
			if skObj.SHA256 != sb.SHA256 {
				return PublicAgent{}, storage.ErrIntegrity
			}
			skBundle, err := s.readPublishedSkill(ctx, skObj)
			if err != nil {
				return PublicAgent{}, err
			}
			subSkills = append(subSkills, skBundle)
		}
		result.Subagents = append(result.Subagents, PublicSubagent{Binding: sub, Version: subVer, Skills: subSkills})
	}
	return result, nil
}

func (s *Service) loadAgentFromObject(ctx context.Context, space string, object storage.Object, v *Version) error {
	if raw, ok := s.cache().getAgent(space, object.ID, object.SHA256); ok {
		return decodeAgentBundleBytes(raw, v)
	}
	if v.SHA256 != "" && object.SHA256 != v.SHA256 {
		return storage.ErrIntegrity
	}
	raw, err := s.Content.ReadVerifiedBytes(ctx, object, 1<<20)
	if err != nil {
		return err
	}
	if err := decodeAgentBundleBytes(raw, v); err != nil {
		return err
	}
	s.cache().putAgent(space, object.ID, object.SHA256, raw)
	return nil
}

func (s *Service) readPublishedSkill(ctx context.Context, object storage.Object) (Bundle, error) {
	if manifest, markdown, objectID, ok := s.cache().getSkill(object.SpaceID, object.ID, object.SHA256); ok {
		return decodeSkillBundleParts(manifest, markdown, objectID)
	}
	file, err := s.Content.ReadVerified(ctx, object)
	if err != nil {
		return Bundle{}, err
	}
	defer file.Close()
	b, manifest, markdown, err := decodeSkillBundleWithParts(object, file, object.SHA256)
	if err != nil {
		return Bundle{}, err
	}
	s.cache().putSkill(object.SpaceID, object.ID, object.SHA256, manifest, markdown, object.ID)
	return b, nil
}

func (s *Service) WithPublicAgent(ctx context.Context, space, agent, version string, fn func() error) error {
	repo, ok := s.Repo.(publicAgentRepository)
	if !ok {
		return ErrAgentNotPublic
	}
	return repo.WithPublicAgent(ctx, space, agent, version, fn)
}

func (s *Service) OpenPublicAgentSkillPackage(ctx context.Context, space string, skill run.Skill) (storage.Object, *resource.File, error) {
	repo, ok := s.Repo.(publicAgentRepository)
	if !ok {
		return storage.Object{}, nil, storage.ErrIntegrity
	}
	object, err := repo.PublishedSkillObject(ctx, space, skill.ID, skill.VersionID)
	if err != nil {
		return object, nil, err
	}
	if object.SHA256 != skill.SHA256 {
		return object, nil, storage.ErrIntegrity
	}
	file, err := s.Content.ReadVerified(ctx, object)
	if err != nil {
		return object, nil, err
	}
	return object, file, nil
}
