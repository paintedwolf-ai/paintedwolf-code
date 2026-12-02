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
		if errors.Is(root.err, denied) && !root.withdrawn {
			root.err, root.ready, root.full = nil, false, true
		}
		i.mu.Unlock()
	}
}

// CredentialScreeningIssue reports the last settled result for this exact
// binding without initiating another scan from a project status request.
func (c *credentialFiles) CredentialScreeningIssue(projectID, rootID, path string) string {
	if !c.indexing() {
		return ""
	}
	i := c.index
	i.mu.Lock()
	defer i.mu.Unlock()
	root := i.roots[credentialRootKey(projectID, rootID)]
	if root == nil || root.path != path || root.withdrawn {
		return ""
	}
	var denied *projectroot.CoverageDenied
	if !errors.As(root.err, &denied) {
		return ""
	}
	return credentialCoverageMessage(denied, root.label)
}

func credentialCoverageMessage(denied *projectroot.CoverageDenied, label string) string {
	return denied.Message(label, "Credential screening is incomplete. Model requests and tools that require screening are paused.")
}
