package blueprints

import (
	"context"
	"fmt"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// BlueprintSeeder creates and reloads draft blueprint files for launch seeding.
type BlueprintSeeder interface {
	Create(ctx context.Context, projectID, title, path, sourceWorkflowID, content string) (*api.Blueprint, error)
	Get(ctx context.Context, projectID, path string) (*api.Blueprint, error)
}

// LaunchSourceCompatible checks the blueprint path convention.
func LaunchSourceCompatible(sourcePath string) bool {
	return blueprint.ValidateConventionPath(filepath.ToSlash(strings.TrimSpace(sourcePath))) == nil
}

// Compatibility describes the workflows that can start from a blueprint.
type Compatibility struct {
	IDs   []string
	Label string
}

// CompatibleWorkflows returns distinct eligible IDs in launch order and their display label.
func CompatibleWorkflows(sourcePath string, manifests []workflowdef.Manifest) Compatibility {
	result := Compatibility{Label: "Blueprint"}
	sourcePath = strings.TrimSpace(sourcePath)
	if sourcePath == "" || !LaunchSourceCompatible(sourcePath) {
		return result
	}
	labels := map[string]string{}
	featured := map[string]bool{}
	var ids []string
	for _, m := range manifests {
		if !workflowdef.SupportsBlueprints(m) {
			continue
		}
		if m.Blueprint != nil {
			if p := strings.TrimSpace(m.Blueprint.Path); p != "" {
				if err := blueprint.ValidateConventionPath(p); err != nil {
					continue
				}
			}
		}
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if _, ok := labels[id]; ok {
			continue
		}
		labels[id] = m.BlueprintLabel
		featured[id] = m.Featured != nil && *m.Featured
		ids = append(ids, id)
	}
	// Featured workflows come first; the first entry is the default target.
	sort.SliceStable(ids, func(i, j int) bool {
		if featured[ids[i]] != featured[ids[j]] {
			return featured[ids[i]]
		}
		return ids[i] < ids[j]
	})
	result.IDs = ids
	if len(ids) == 1 && labels[ids[0]] != "" {
		result.Label = labels[ids[0]]
	}
	return result
}

// ResolveLaunchTarget picks the manifest for a blueprint launch. An empty
// targetWorkflowID takes the first compatible entry.
func ResolveLaunchTarget(sourcePath, targetWorkflowID string, manifests []workflowdef.Manifest) (workflowdef.Manifest, error) {
	sourcePath = strings.TrimSpace(sourcePath)
	targetWorkflowID = strings.TrimSpace(targetWorkflowID)
	compat := CompatibleWorkflows(sourcePath, manifests).IDs
	if len(compat) == 0 {
		return workflowdef.Manifest{}, runstate.ErrBlueprintLaunchIncompatible
	}
	if targetWorkflowID == "" {
		// CompatibleWorkflowIDs already orders the default first.
		targetWorkflowID = compat[0]
	}
	allowed := false
	for _, id := range compat {
		if id == targetWorkflowID {
			allowed = true
			break
		}
	}
	if !allowed {
		return workflowdef.Manifest{}, runstate.ErrBlueprintLaunchIncompatible
	}
	for _, m := range manifests {
		if strings.TrimSpace(m.ID) == targetWorkflowID && workflowdef.SupportsBlueprints(m) {
			return m, nil
		}
	}
	return workflowdef.Manifest{}, runstate.ErrBlueprintLaunchUnsupported
}

// LaunchFromBlueprint seeds a draft and optionally starts its workflow.
func (m *Service) LaunchFromBlueprint(
	ctx context.Context,
	sessionID string,
	source *api.Blueprint,
	target workflowdef.Manifest,
	seeders BlueprintSeeder,
	projectDir string,
	deferStart bool,
) (*api.WorkflowRun, *api.Blueprint, error) {
	if m == nil || seeders == nil || source == nil {
		return nil, nil, fmt.Errorf("launch deps required")
	}
	if !workflowdef.SupportsBlueprints(target) {
		return nil, nil, runstate.ErrBlueprintLaunchUnsupported
	}
	if !LaunchSourceCompatible(source.Path) {
		return nil, nil, runstate.ErrBlueprintLaunchIncompatible
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil, fmt.Errorf("session_id required")
	}
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return nil, nil, fmt.Errorf("project_dir required")
	}

	title := strings.TrimSpace(source.Title)
	if blueprintfile.IsPlaceholderTitle(title) {
		title = blueprintfile.PlaceholderTitle
	}
	content := blueprint.ResetToDraftFrontmatter(source.Content)
	seed, err := seeders.Create(ctx, source.ProjectID, title, "", target.ID, content)
	if err != nil {
		return nil, nil, err
	}

	// Materialize into the session workspace when it differs from the blueprint store root.
	if err := workflowblueprintfiles.WriteBlueprintFile(ctx, m, source.ProjectID, projectDir, seed.Path, seed.Content); err != nil {
		return nil, nil, fmt.Errorf("materialize blueprint file: %w", err)
	}

	seed, err = seeders.Get(ctx, source.ProjectID, seed.Path)
	if err != nil {
		return nil, seed, err
	}

	if deferStart {
		if err := m.Scaffold.SetPendingBlueprintLaunchPath(ctx, sessionID, seed.Path); err != nil {
			return nil, seed, err
		}
		return nil, seed, nil
	}

	run, err := m.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID:      target.ID,
		WorkflowVersion: target.Version,
		BlueprintPath:   seed.Path,
		BlueprintTitle:  title,
	})
	if err != nil {
		return nil, nil, err
	}

	seed, err = seeders.Get(ctx, source.ProjectID, seed.Path)
	if err != nil {
		return run, seed, err
	}
	return run, seed, nil
}
