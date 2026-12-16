package toolcontext

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// DatabasePythonReady rejects a route changed since the root rows were
// captured. Building source context has no execution-directory side effects.
func (m *Service) DatabasePythonReady(ctx context.Context, sess *api.Session, refs []projectroot.RootRef, profile string, b *sandbox.Boundary) bool {
	if m == nil || sess == nil || m.workspace == nil {
		return false
	}
	tc, err := m.buildSourceContext(ctx, sess, profile)
	return err == nil && slices.Equal(tc.Source.Roots, refs) && projectpaths.WorkspaceImportAvailable(ctx, tc, b)
}
