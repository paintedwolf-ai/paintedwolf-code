package transcript

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) NavigationRefs(ctx context.Context, sessionID string, msgs []api.Message) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) || m.projects == nil || len(msgs) == 0 {
		return
	}
	needsProject := false
	for i := range msgs {
		if messageNeedsNavigationRefs(msgs[i]) {
			needsProject = true
			break
		}
	}
	if !needsProject {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil || strings.TrimSpace(sess.ProjectID) == "" {
		return
	}
	p, err := m.projects.Get(ctx, sess.ProjectID)
	if err != nil || p == nil {
		return
	}
	aliases := project.RootRefsFrom(p)
	if binding, bound, bindErr := m.Workspace.Binding(ctx, sess); bindErr == nil && bound {
		aliases = append(aliases, project.SubstituteWorktreeRoots(aliases, binding)...)
	}
	var visibleLocations []navigationref.VisibleLocation
	enforceVisible := m.visibleLocations != nil && p.Outside.ID != ""
	if enforceVisible {
		if locs, err := m.visibleLocations(ctx, sessionID); err == nil {
			visibleLocations = locs
		}
		// Keep enforceVisible true on lookup error so unadmitted outside refs fail closed.
	}
	areasCache := map[string]projectroot.SessionAreas{}
	areasFor := func(id string) projectroot.SessionAreas {
		id = strings.TrimSpace(id)
		if m.scratch == nil || id == "" {
			return projectroot.SessionAreas{}
		}
		if cached, ok := areasCache[id]; ok {
			return cached
		}
		areas, err := m.scratch.SessionAreasFor(ctx, id)
		if err != nil {
			areas = projectroot.SessionAreas{}
		}
		areasCache[id] = areas
		return areas
	}
	for i := range msgs {
		if messageNeedsNavigationRefs(msgs[i]) {
			contextProject := *p
			contextProject.Roots = navigationRootAliases(aliases)
			ownerSessionID := sess.ID
			if msgs[i].WorkerSummary != nil && strings.TrimSpace(msgs[i].WorkerSummary.ChildSessionID) != "" {
				ownerSessionID = strings.TrimSpace(msgs[i].WorkerSummary.ChildSessionID)
			}
			if m.workerQueue != nil && msgs[i].WorkerID != "" {
				if task, ok := m.workerQueue.Get(msgs[i].WorkerID); ok && task != nil && task.ProjectID == p.ID {
					if ownerSessionID == sess.ID && strings.TrimSpace(task.ChildSessionID) != "" {
						ownerSessionID = strings.TrimSpace(task.ChildSessionID)
					}
					if task.EffectiveScope().IsWrite() {
						if branchRoots, err := workspace.BranchRootAddresses(task.WorkspaceRoot); err == nil {
							contextProject.Roots = append(contextProject.Roots, navigationRootAliases(branchRoots)...)
						}
					}
				}
			}
			msgs[i].NavigationRefs = navigationref.BuildProjectPathReferences(
				&contextProject,
				msgs[i].Content,
				msgs[i].SourceContext,
				sess.WorkspaceRootID,
				navigationref.BuildOptions{
					SessionAreas:            areasFor(ownerSessionID),
					VisibleLocations:        visibleLocations,
					EnforceVisibleLocations: enforceVisible,
				},
			)
		}
	}
}

func navigationRootAliases(refs []projectroot.RootRef) []project.Root {
	roots := make([]project.Root, 0, len(refs))
	for _, ref := range refs {
		roots = append(roots, project.Root{ID: ref.ID, Label: ref.Label, Variable: ref.Variable, Path: ref.Path, IsPrimary: ref.IsPrimary})
	}
	return roots
}

func messageNeedsNavigationRefs(msg api.Message) bool {
	visibility := msg.Visibility
	if visibility == "" {
		visibility = api.MessageVisibilityTranscript
	}
	return msg.NavigationRefs == nil &&
		msg.Role == api.MessageRoleAssistant &&
		visibility == api.MessageVisibilityTranscript &&
		strings.TrimSpace(msg.Content) != ""
}
