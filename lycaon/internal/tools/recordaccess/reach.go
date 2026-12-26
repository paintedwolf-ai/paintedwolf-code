// Package recordaccess decides which host records an invocation may read.
package recordaccess

import (
	"context"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// ErrUnavailable reports that the profile or the approval rules that
// decide record access cannot be read. Records are then withheld.
var ErrUnavailable = recordrelations.ErrUnavailable

// Profiles narrows record kinds by the invocation's effective profile.
type Profiles interface {
	RecordsReach(ctx context.Context, sessionID, profileID string, scope recordrelations.CommandScope, denied, asked map[recordrelations.Kind]bool, top recordrelations.Topology) (recordrelations.Reach, bool)
}

// KindRules is what the approval rules in scope say about each record kind.
// Every reader of host records, and every text that names one, asks here.
func KindRules(ctx context.Context, gate hitl.ApprovalGate, scope hitl.ActionScope) (denied, asked map[recordrelations.Kind]bool, err error) {
	if gate == nil {
		return nil, nil, ErrUnavailable
	}
	denied, asked = map[recordrelations.Kind]bool{}, map[recordrelations.Kind]bool{}
	for _, kind := range recordrelations.Kinds() {
		res, err := gate.Evaluate(ctx, hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "sqlite3"},
			Scope:      scope,
			Resources: hitl.ActionResources{
				ApprovalCategory: recordrelations.ApprovalCategory,
				ApprovalSubject:  string(kind),
			},
		})
		switch {
		case err != nil:
			return nil, nil, err
		case res == nil:
		case res.Denied:
			denied[kind] = true
		case res.Required():
			asked[kind] = true
		}
	}
	return denied, asked, nil
}

// Reach is the one decision on which host records this invocation may read.
// SQL, Python and version files all take it from here.
func Reach(ctx context.Context, tc tools.ToolContext, profiles Profiles) (recordrelations.Reach, error) {
	if profiles == nil {
		return recordrelations.Reach{}, ErrUnavailable
	}
	denied, asked, err := KindRules(ctx, tc.Host.RecordsApprovalGate, hitl.ActionScope{
		ProjectID:     tc.Identity.ProjectID,
		ProjectDir:    tc.ActiveRootPath(),
		SessionID:     tc.Identity.SessionID,
		RootSessionID: tc.ChatSessionID(),
	})
	if err != nil {
		return recordrelations.Reach{}, err
	}
	reach, ok := profiles.RecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), tc.Source.CommandScope, denied, asked, Topology(tc))
	if !ok {
		return recordrelations.Reach{}, ErrUnavailable
	}
	return reach, nil
}

// OutsideRecords refuses request, a part of a program whose reader reaches only
// host records and skill files.
func OutsideRecords(tc tools.ToolContext, request string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: policycode.CommandRecordsNotAvailable,
		Data: map[string]any{
			"records_outside": request,
			"records_reader":  recordrelations.Reach{Topology: Topology(tc)}.ReaderRole(),
		},
		NoFallback: true,
	}
}
