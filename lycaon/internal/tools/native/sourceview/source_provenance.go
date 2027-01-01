package sourceview

import (
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/tools"
)

const (
	sourceStampSHAShortLen = 12
	StampTimeLayout        = "2006-01-02 15:04 UTC"
)

// LedgerLocation resolves a path to its branch, root, and relative path.
func LedgerLocation(tctx tools.ToolContext, absPath string) (branch sourcebranch.ID, rootID, rel string, ok bool) {
	root, path, located := tctx.RecordedLocation(absPath)
	if tctx.Identity.ProjectID == "" || !located {
		return sourcebranch.Trunk, "", "", false
	}
	branch, branchErr := tctx.SourceBranch(root.ID)
	if branchErr != nil {
		return sourcebranch.Trunk, "", "", false
	}
	return branch, root.ID, path, true
}

func ShortSHA(sha string) string {
	if len(sha) <= sourceStampSHAShortLen {
		return sha
	}
	return sha[:sourceStampSHAShortLen]
}
