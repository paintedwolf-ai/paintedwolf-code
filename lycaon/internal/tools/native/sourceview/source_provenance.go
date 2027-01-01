package sourceview

import (
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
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

func ChangeOf(effect sourceledger.Effect, viewerSessionID string) *surveyreceipt.SourceChange {
	change := &surveyreceipt.SourceChange{
		Actor:  string(effect.ActorClassFor(viewerSessionID)),
		Detail: effect.ActorDisplay(viewerSessionID),
		Op:     string(effect.Op),
		At:     effect.TS.UTC().Format(StampTimeLayout),
	}
	change.Turn = effect.AuthoredTurn()
	return change
}

func ShortSHA(sha string) string {
	if len(sha) <= sourceStampSHAShortLen {
		return sha
	}
	return sha[:sourceStampSHAShortLen]
}
