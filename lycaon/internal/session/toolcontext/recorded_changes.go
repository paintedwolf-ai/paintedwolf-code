package toolcontext

import (
	"context"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// CallChangeReader lists the files the named calls of a session changed.
type CallChangeReader func(ctx context.Context, projectID, sessionID string, toolCallIDs []string) ([]sourceledger.CallChangedFile, error)

// SetCallChanges supplies the changes source history holds for a call.
func (m *Service) SetCallChanges(read CallChangeReader) { m.callChanges = read }

// CallsChangingPaths returns, for each path as a call of the session named it,
// the calls source history records as changing that file.
func (m *Service) CallsChangingPaths(ctx context.Context, sess *api.Session, toolCallIDs, paths []string) (map[string]map[string]bool, error) {
	if m == nil || m.callChanges == nil || sess == nil || len(toolCallIDs) == 0 || len(paths) == 0 {
		return nil, nil
	}
	changed, err := m.callChanges(ctx, sess.ProjectID, sess.ID, toolCallIDs)
	if len(changed) == 0 {
		return nil, err
	}
	view, viewErr := m.recordingView(ctx, sess)
	if viewErr != nil {
		return nil, viewErr
	}
	out := map[string]map[string]bool{}
	for _, path := range paths {
		root, rel, ok := projectpaths.RecordedLocation(view, path)
		if !ok {
			continue
		}
		for _, file := range changed {
			if file.RootID != root.ID || file.Path != rel {
				continue
			}
			if out[path] == nil {
				out[path] = map[string]bool{}
			}
			out[path][file.ToolCallID] = true
		}
	}
	return out, err
}

// recordingView holds what maps a path a call named to where source history
// records it.
func (m *Service) recordingView(ctx context.Context, sess *api.Session) (tools.ToolContext, error) {
	var view tools.ToolContext
	roots, err := m.workspace.Roots(ctx, sess)
	if err != nil {
		return view, err
	}
	view.Source.Roots, view.Source.ActiveRootID = roots, sess.WorkspaceRootID
	if view.Source.ActiveRootID == "" {
		if primary, err := projectroot.PrimaryRoot(roots); err == nil {
			view.Source.ActiveRootID = primary.ID
		}
	}
	base, err := m.Project(ctx, sess.ProjectID)
	if err != nil {
		return view, err
	}
	if base != nil {
		view.Source.OutsideRoot, _ = base.OutsideRef()
	}
	directories, err := m.execution.SessionDirectories(ctx, sess)
	if err != nil {
		return view, err
	}
	view.Host.SessionScratchDir, view.Host.SessionOutputDir = directories.Scratch, directories.Output
	view.Host.HostDataDir = project.HostDataDir(m.dataDir, sess.ProjectID)
	return view, nil
}
