package sessions

import (
	"errors"

	"github.com/lycaon/lycaon/internal/projectroot"
)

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
	if root == nil || root.path != path || root.withdrawn || root.err == nil {
		return ""
	}
	var denied *projectroot.CoverageDenied
	if errors.As(root.err, &denied) {
		return credentialCoverageMessage(denied, root.label)
	}
	if issue := safeCoverageIssueForRoot(root); issue != nil {
		return issue.Error()
	}
	return ""
}

func credentialCoverageMessage(denied *projectroot.CoverageDenied, label string) string {
	return denied.Message(label, "Credential screening is incomplete. Model requests and tools that require screening are paused.")
}
