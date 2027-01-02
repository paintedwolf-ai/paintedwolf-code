package policyindex

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// forPaths delivers the policies of the folders in which paths lie. Paths are
// where a coordinator expects work, not operands: one that is in no project
// folder has no policy, and a policy that cannot be read is named as missing.
func (m *Service) forPaths(ctx context.Context, sess *api.Session, paths []string) ([]api.Message, error) {
	project, err := m.roots.Roots(ctx, sess)
	if err != nil {
		return nil, err
	}
	bound, err := m.sessionRoots(ctx, sess)
	if err != nil {
		return nil, err
	}
	var scopes []agentpolicy.Scope
	for _, path := range paths {
		if scope, ok := pathScope(project, bound, sess.WorkspaceRootID, path); ok {
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 && len(paths) > 0 {
		return nil, nil
	}
	delivery, err := m.Resolve(ctx, sess, scopes)
	if err != nil && delivery.Status == StatusUnavailable {
		var missing Delivery
		missing, err = m.unavailable(ctx, sess, err)
		delivery.Messages = append(delivery.Messages, missing.Messages...)
	}
	return delivery.Messages, err
}

// pathScope finds a path by the folders of the project, as its author wrote it,
// and returns its place in the folder that the session has instead.
func pathScope(project, bound []projectroot.RootRef, activeRootID, path string) (agentpolicy.Scope, bool) {
	// A chat's own scratch and output hold no project instructions.
	if _, _, own := projectroot.SessionAddress(path); own {
		return agentpolicy.Scope{}, false
	}
	path = fspath.LiteralPrefix(path)
	abs, root, err := projectroot.ResolveAbs(project, activeRootID, path)
	rel := projectroot.ScopeRel(root, abs)
	if err != nil {
		var found bool
		if !filepath.IsAbs(path) {
			return agentpolicy.Scope{}, false
		}
		// The same folder can have another absolute name.
		if root, rel, found = projectroot.MatchRoot(project, path); !found {
			return agentpolicy.Scope{}, false
		}
	}
	root, ok := projectroot.RootRefByID(bound, root.ID)
	return agentpolicy.Scope{RootID: root.ID, RootPath: root.Path, Path: rel}, ok
}
