// Package recordaccess decides which host records an invocation may read.
package recordaccess

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// ErrUnavailable reports that the profile or the approval rules that
// decide record access cannot be read. Records are then withheld.
var ErrUnavailable = errors.New("host records authority unavailable")

// Profiles narrows record kinds by the invocation's effective profile.
type Profiles interface {
	RecordsReach(ctx context.Context, sessionID, profileID string, denied, asked map[recordrelations.Kind]bool, top recordrelations.Topology) (recordrelations.Reach, bool)
}

// ApprovalScope is where the approval rules on this invocation's records come
// from. A project's own rules are found by its folder.
func ApprovalScope(tc tools.ToolContext) hitl.ActionScope {
	return hitl.ActionScope{
		ProjectID:     tc.Identity.ProjectID,
		ProjectDir:    tc.ActiveRootPath(),
		SessionID:     tc.Identity.SessionID,
		RootSessionID: tc.ChatSessionID(),
	}
}

// Reach is the one decision on which host records this invocation may read.
// SQL, Python and version files all take it from here.
func Reach(ctx context.Context, tc tools.ToolContext, profiles Profiles) (recordrelations.Reach, error) {
	if profiles == nil || tc.Host.RecordsApprovalGate == nil {
		return recordrelations.Reach{}, ErrUnavailable
	}
	denied, asked := map[recordrelations.Kind]bool{}, map[recordrelations.Kind]bool{}
	for _, kind := range recordrelations.Kinds() {
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "sqlite3"},
			Scope:      ApprovalScope(tc),
			Resources: hitl.ActionResources{
				ApprovalCategory: recordrelations.ApprovalCategory,
				ApprovalSubject:  string(kind),
			},
		}
		res, err := tc.Host.RecordsApprovalGate.Evaluate(ctx, action)
		switch {
		case err != nil:
			return recordrelations.Reach{}, err
		case res == nil:
		case res.Denied:
			denied[kind] = true
		case res.Required():
			asked[kind] = true
		}
	}
	top := Topology(tc)
	reach, ok := profiles.RecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), denied, asked, top)
	if !ok {
		return recordrelations.Reach{}, ErrUnavailable
	}
	// Open coordination only ever adds the reading of its own kind, and the fact
	// costs a reading of all workers. It is read where something withholds the kind.
	if reach.Readable(recordrelations.CoordinationKind) || tc.Host.CoordinationOpen == nil {
		return reach, nil
	}
	open, err := tc.Host.CoordinationOpen(ctx)
	if err != nil {
		return recordrelations.Reach{}, err
	}
	if !open {
		return reach, nil
	}
	top.CoordinationOpen = true
	if reach, ok = profiles.RecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), denied, asked, top); !ok {
		return recordrelations.Reach{}, ErrUnavailable
	}
	return reach, nil
}
