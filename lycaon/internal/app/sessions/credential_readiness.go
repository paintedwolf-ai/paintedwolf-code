package sessions

import (
	"errors"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// Equivalent admissions share the settled negative result. Probe outside the
// index lock so a slow filesystem cannot block a healthy project's admission.
func (i *credentialIndex) revalidateDenied(rows []db.ProjectRoots) {
	for _, row := range rows {
		i.mu.Lock()
		root := i.roots[credentialRootKey(row.ProjectID, row.ID)]
		var denied *projectroot.CoverageDenied
		if root != nil && root.path == row.Path {
			errors.As(root.err, &denied)
		}
		i.mu.Unlock()
		if denied == nil || !denied.AccessChanged() {
			continue
		}
		i.mu.Lock()
		if root.err == denied && !root.withdrawn {
			root.err, root.ready, root.full = nil, false, true
		}
		i.mu.Unlock()
	}
}
