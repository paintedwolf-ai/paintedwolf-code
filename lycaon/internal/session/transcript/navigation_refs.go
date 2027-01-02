package transcript

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	var lookup func(string) projectroot.SessionAreas
	if m.scratch != nil {
		lookup = func(id string) projectroot.SessionAreas {
			areas, _ := m.scratch.SessionAreasFor(ctx, id)
			return areas
		}
	}
	areasFor := projectroot.MemoizeSessionAreas(lookup)
	for i := range msgs {
		if messageNeedsNavigationRefs(msgs[i]) {
			contextProject := *p
			contextProject.Roots = navigationRootAliases(aliases)
			ownerSessionID := sess.ID
			if msgs[i].WorkerSummary != nil && strings.TrimSpace(msgs[i].WorkerSummary.ChildSessionID) != "" {
				ownerSessionID = strings.TrimSpace(msgs[i].WorkerSummary.ChildSessionID)
			}
			if m.workerQueue != nil && msgs[i].WorkerID != "" {
				task, ok, err := m.workerQueue.ReadTask(ctx, msgs[i].WorkerID)
				if err != nil {
					continue
				}
				if ok && task != nil && task.ProjectID == p.ID {
					if ownerSessionID == sess.ID && strings.TrimSpace(task.ChildSessionID) != "" {
						ownerSessionID = strings.TrimSpace(task.ChildSessionID)
					}
					if workerrecords.WorkspaceKindOf(task) == api.WorkerWorkspaceKindOwnFolder {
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

// referencesOutdated reports whether a change leaves a message whose stored
// references no longer cover what a reader sees.
func referencesOutdated(stored, changed api.Message) bool {
	return stored.Content != changed.Content ||
		(stored.Visibility != api.MessageVisibilityTranscript && changed.Visibility == api.MessageVisibilityTranscript)
}

// changedReferences resolves the references of a message's changed text. It reads
// projects and folders, so it runs before the write transaction, and it resolves
// a hidden message as well, because another change may show it first.
func (m *Service) changedReferences(ctx context.Context, sessionID string, stored, changed api.Message) []api.NavigationReference {
	if !referencesOutdated(stored, changed) && stored.NavigationRefs != nil {
		return stored.NavigationRefs
	}
	changed.Visibility = api.MessageVisibilityTranscript
	changed.NavigationRefs = nil
	rows := []api.Message{changed}
	m.NavigationRefs(ctx, sessionID, rows)
	return rows[0].NavigationRefs
}

func navigationRootAliases(refs []projectroot.RootRef) []project.Root {
	roots := make([]project.Root, 0, len(refs))
	for _, ref := range refs {
		roots = append(roots, project.Root{ID: ref.ID, Label: ref.Label, Variable: ref.Variable, Path: ref.Path, IsPrimary: ref.IsPrimary})
	}
	return roots
}

func messageNeedsNavigationRefs(msg api.Message) bool {
	switch msg.Visibility {
	case api.MessageVisibilityTranscript, "":
	case api.MessageVisibilityInternal:
		return false
	default:
		return false
	}
	return msg.NavigationRefs == nil &&
		msg.Role == api.MessageRoleAssistant &&
		strings.TrimSpace(msg.Content) != ""
}
