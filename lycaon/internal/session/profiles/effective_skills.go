package profiles

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
)

// SetSkillsGate controls project skill directories.
// A nil gate excludes project skills.
func (m *Service) SetSkillsGate(gate *settings.ProjectSurfaceGate) {
	if m == nil {
		return
	}
	m.skillsGate = gate
}

// EffectiveSkills returns the skills available to a project: the device-resolved
// catalog, plus the project's own for ids the device does not already provide.
func (m *Service) EffectiveSkills(ctx context.Context, projectID string, roots []string) ([]skills.Skill, []extpacks.Diagnostic) {
	projectDir := ""
	if len(roots) > 0 {
		projectDir = roots[0]
	}
	snapshot := m.hostResourceSnapshot(ctx, hostresources.ProjectContext{ID: projectID, Dir: projectDir}, nil)
	return m.effectiveSkillsForReach(ctx, projectID, roots, hostresources.Reach{}, snapshot)
}

func (m *Service) effectiveSkillsForReach(
	ctx context.Context,
	projectID string,
	roots []string,
	reach hostresources.Reach,
	snapshot hostresources.Snapshot,
) ([]skills.Skill, []extpacks.Diagnostic) {
	if m == nil {
		device, diags := extpacks.LoadEffectiveSkills(extpacks.Active())
		return device, diags
	}
	projectID = strings.TrimSpace(projectID)
	eff, err := m.catalog.EffectiveCatalogForProject(ctx, projectID)
	if err != nil || eff == nil {
		if eff, err = m.catalog.DeviceCatalog(ctx); err != nil {
			slog.WarnContext(ctx, "device catalog could not be resolved", "error", err)
		}
	}
	device, diags := extpacks.LoadEffectiveSkills(eff)
	// Project skills only add to the device's, so an unread project offers none.
	if applies, err := m.skillsGate.Applies(ctx, projectID); err != nil || !applies {
		return applySkillHostResources(ctx, device, diags, snapshot, reach)
	}
	if len(roots) == 0 && m.projects != nil && projectID != "" {
		if p, err := m.projects.Get(ctx, projectID); err == nil {
			roots = project.RootPaths(p)
		}
	}
	projectSkills, notes := m.skillsCache.Discover(roots)
	loaded, combinedDiags := extpacks.CombineSkills(device, diags, projectSkills, notes)
	return applySkillHostResources(ctx, loaded, combinedDiags, snapshot, reach)
}
