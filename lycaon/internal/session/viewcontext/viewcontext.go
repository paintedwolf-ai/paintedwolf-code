// Package viewcontext records what a prompt's sender had in view.
package viewcontext

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/viewstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// MaxItems bounds each list a view context carries.
const MaxItems = 8

// Views lists a person's live window reports, most recently focused first.
type Views interface {
	Visible(projectID, personID string) []viewstate.Report
}

// ShownEditor is a document a window's visible editor shows.
type ShownEditor struct {
	ClientID, DocumentID string
}

// Editors resolves shown documents of a project branch, in order, with each
// window's own selection; documents outside the branch are left out.
type Editors interface {
	VisibleEditors(ctx context.Context, projectID string, branch sourcebranch.ID, personID string, shown []ShownEditor) ([]api.ViewEditor, error)
}

type Store interface {
	PatchMessageViewContext(ctx context.Context, sessionID, messageID string, view api.ViewContext) (api.Message, error)
}

// WorkerDescriptor summarizes one private worker working lane of the session
// family for view-context membership and path display (D16).
type WorkerDescriptor struct {
	WorkspaceKey string
	WorkerName   string
	Ready        bool
	Incarnation  string
	Roots        []projectroot.RootRef
}

// WorkerWorkspaces lists the session family's private worker working lanes
// without taking a lease or reading bytes (D16).
type WorkerWorkspaces interface {
	Descriptors(ctx context.Context, personID, projectID, sessionID string) ([]WorkerDescriptor, error)
}

// Scope is where the session works: its roots, session folder, project branch,
// and the session family's private worker workspace descriptors.
type Scope struct {
	Roots []projectroot.RootRef
	// Outside is the project's namespace for files beyond every root, which tabs
	// can show; its ID is empty when the project has none.
	Outside          projectroot.RootRef
	ActiveRootID     string
	Branch           sourcebranch.ID
	WorkerWorkspaces []WorkerDescriptor
}

type Service struct {
	store            Store
	views            Views
	editors          Editors
	workerWorkspaces WorkerWorkspaces
}

func New(store Store) *Service { return &Service{store: store} }

func (m *Service) SetSources(views Views, editors Editors) { m.views, m.editors = views, editors }

func (m *Service) SetWorkerWorkspaces(workspaces WorkerWorkspaces) { m.workerWorkspaces = workspaces }

// Record stores the sender's view on the prompt that opened a coordinator turn
// and returns history carrying it. An empty view is stored only to end a view
// still in history.
func (m *Service) Record(ctx context.Context, sess *api.Session, scope Scope, openingMessageID string, history []api.Message) []api.Message {
	if m == nil || m.views == nil || m.editors == nil || sess == nil || !surface.IsCoordinatorSession(sess) || sess.IsWorkerChild() {
		return history
	}
	opening := promptIndex(history, openingMessageID)
	if opening < 0 || viewOf(history[opening]) != nil {
		return history
	}
	person := strings.TrimSpace(history[opening].AuthorPersonID)
	if person == "" {
		return history
	}
	if len(scope.WorkerWorkspaces) == 0 && m.workerWorkspaces != nil {
		descs, err := m.workerWorkspaces.Descriptors(ctx, person, sess.ProjectID, sess.ID)
		if err != nil {
			slog.WarnContext(ctx, "worker workspace descriptors not read for view context", "session_id", sess.ID, "err", err)
		} else {
			scope.WorkerWorkspaces = descs
		}
	}
	current, err := m.build(ctx, sess.ProjectID, person, scope)
	if err != nil {
		slog.WarnContext(ctx, "view context not read", "session_id", sess.ID, "err", err)
		return history
	}
	if previous := latestView(history[:opening]); empty(current) && (previous == nil || empty(*previous)) {
		return history
	}
	stored, err := m.store.PatchMessageViewContext(ctx, sess.ID, openingMessageID, current)
	if err != nil {
		slog.WarnContext(ctx, "view context not recorded", "session_id", sess.ID, "err", err)
		return history
	}
	out := append([]api.Message(nil), history...)
	out[opening].SourceContext, out[opening].Seq = stored.SourceContext, stored.Seq
	return out
}

type allowedWorker struct {
	descriptor   WorkerDescriptor
	activeRootID string
}

func (m *Service) build(ctx context.Context, projectID, person string, scope Scope) (api.ViewContext, error) {
	roots := scope.Roots
	if scope.Outside.ID != "" {
		roots = append(slices.Clone(roots), scope.Outside)
	}
	in := func(rootID string) bool {
		return slices.ContainsFunc(roots, func(root projectroot.RootRef) bool { return root.ID == rootID })
	}
	workers := make(map[string]allowedWorker, len(scope.WorkerWorkspaces))
	for _, desc := range scope.WorkerWorkspaces {
		if desc.WorkspaceKey == "" || !desc.Ready || desc.Incarnation == "" || strings.TrimSpace(desc.WorkerName) == "" {
			continue
		}
		activeID := ""
		for _, r := range desc.Roots {
			if r.IsPrimary && activeID == "" {
				activeID = r.ID
			}
		}
		workers[desc.WorkspaceKey] = allowedWorker{
			descriptor:   desc,
			activeRootID: activeID,
		}
	}
	resolveWorkerPath := func(surface, workspaceKey, incarnation, rootID, relPath string) (workerName, displayPath string, ok bool) {
		w, exists := workers[workspaceKey]
		if !exists {
			slog.DebugContext(ctx, "view context dropped unknown or non-ready worker place", "surface", surface, "workspace_key", workspaceKey)
			return "", "", false
		}
		if w.descriptor.Incarnation != incarnation {
			slog.DebugContext(ctx, "view context dropped stale-incarnation worker place", "surface", surface, "workspace_key", workspaceKey)
			return "", "", false
		}
		if !slices.ContainsFunc(w.descriptor.Roots, func(r projectroot.RootRef) bool { return r.ID == rootID }) {
			slog.DebugContext(ctx, "view context dropped unowned-root worker place", "surface", surface, "workspace_key", workspaceKey, "root_id", rootID)
			return "", "", false
		}
		return strings.TrimSpace(w.descriptor.WorkerName), projectroot.DisplayPath(w.descriptor.Roots, w.activeRootID, rootID, relPath), true
	}
	pathOf := func(p api.ViewReportPath) api.ViewPath {
		return api.ViewPath{RootID: p.RootID, Path: p.Path, DisplayPath: projectroot.DisplayPath(roots, scope.ActiveRootID, p.RootID, p.Path)}
	}
	locationOf := func(l *api.ViewReportLocation) *api.ViewLocation {
		if l == nil || !in(l.RootID) {
			return nil
		}
		return &api.ViewLocation{RootID: l.RootID, Path: l.Path, DisplayPath: projectroot.DisplayPath(roots, scope.ActiveRootID, l.RootID, l.Path), Line: l.Line}
	}
	out := api.ViewContext{Editors: []api.ViewEditor{}, Diffs: []api.ViewPath{}, Findings: []api.ViewFinding{}}
	var shown []ShownEditor
	for _, report := range m.views.Visible(projectID, person) {
		v := report.View
		if v.Editor != nil {
			shown = append(shown, ShownEditor{ClientID: report.ClientID, DocumentID: v.Editor.DocumentID})
		}
		if v.Preview != nil && len(out.WorkerFiles) < MaxItems {
			if workerName, displayPath, ok := resolveWorkerPath("preview", v.Preview.WorkspaceKey, v.Preview.Incarnation, v.Preview.RootID, v.Preview.Path); ok {
				seen := slices.ContainsFunc(out.WorkerFiles, func(w api.ViewWorkerFile) bool {
					return w.WorkspaceKey == v.Preview.WorkspaceKey && w.RootID == v.Preview.RootID && w.Path == v.Preview.Path
				})
				if !seen {
					var sel *api.ViewSelection
					if v.Preview.Selection != nil {
						copied := *v.Preview.Selection
						sel = &copied
					}
					out.WorkerFiles = append(out.WorkerFiles, api.ViewWorkerFile{
						WorkspaceKey: v.Preview.WorkspaceKey,
						WorkerName:   workerName,
						RootID:       v.Preview.RootID,
						Path:         v.Preview.Path,
						DisplayPath:  displayPath,
						Selection:    sel,
					})
				}
			}
		}
		if v.Diff != nil && len(out.Diffs) < MaxItems {
			if v.Diff.WorkspaceKey != "" {
				slog.DebugContext(ctx, "view context dropped worker diff facet", "workspace_key", v.Diff.WorkspaceKey)
			} else if in(v.Diff.RootID) {
				if diff := pathOf(*v.Diff); !slices.Contains(out.Diffs, diff) {
					out.Diffs = append(out.Diffs, diff)
				}
			}
		}
		if v.Folder != nil && out.Folder == nil {
			if v.Folder.WorkspaceKey != "" {
				if workerName, displayPath, ok := resolveWorkerPath("folder", v.Folder.WorkspaceKey, v.Folder.Incarnation, v.Folder.RootID, v.Folder.Path); ok {
					out.Folder = &api.ViewPath{
						RootID:       v.Folder.RootID,
						Path:         v.Folder.Path,
						DisplayPath:  displayPath,
						WorkspaceKey: v.Folder.WorkspaceKey,
						WorkerName:   workerName,
					}
				}
			} else if in(v.Folder.RootID) {
				folder := pathOf(*v.Folder)
				out.Folder = &folder
			}
		}
		if v.Search != nil && out.Search == nil {
			out.Search = &api.ViewSearch{Query: v.Search.Query, Hit: locationOf(v.Search.Hit)}
		}
		for _, f := range v.Findings {
			seen := slices.ContainsFunc(out.Findings, func(g api.ViewFinding) bool { return g.Fingerprint == f.Fingerprint })
			if !seen && len(out.Findings) < MaxItems {
				out.Findings = append(out.Findings, api.ViewFinding{Fingerprint: f.Fingerprint, RuleID: f.RuleID, Level: f.Level, Location: locationOf(f.Location)})
			}
		}
	}
	editors, err := m.editors.VisibleEditors(ctx, projectID, scope.Branch, person, shown)
	if err != nil {
		return api.ViewContext{}, err
	}
	for _, e := range editors {
		if !in(e.RootID) || len(out.Editors) == MaxItems {
			continue
		}
		// Attached files open by path; only outside files need their identity.
		if e.RootID != scope.Outside.ID {
			e.FileID = ""
		}
		e.DisplayPath = projectroot.DisplayPath(roots, scope.ActiveRootID, e.RootID, e.Path)
		if !slices.ContainsFunc(out.Editors, func(f api.ViewEditor) bool { return f.RootID == e.RootID && f.Path == e.Path }) {
			out.Editors = append(out.Editors, e)
		}
	}
	return out, nil
}

func viewOf(m api.Message) *api.ViewContext {
	if m.SourceContext == nil {
		return nil
	}
	return m.SourceContext.View
}

func empty(v api.ViewContext) bool {
	return len(v.Editors) == 0 && len(v.WorkerFiles) == 0 && len(v.Diffs) == 0 && v.Folder == nil && v.Search == nil && len(v.Findings) == 0
}

func promptIndex(history []api.Message, id string) int {
	if strings.TrimSpace(id) == "" {
		return -1
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].ID == id && history[i].Role == api.MessageRoleUser {
			return i
		}
	}
	return -1
}

func latestView(history []api.Message) *api.ViewContext {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == api.MessageRoleUser && viewOf(history[i]) != nil {
			return viewOf(history[i])
		}
	}
	return nil
}
