package verification

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/progress"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// CurrentFailedVerificationRowIDs requires a matching failed settlement on the current source.
func (m *Service) CurrentFailedVerificationRowIDs(ctx context.Context, sess *api.Session, snap progress.Snapshot) (map[string]struct{}, error) {
	if m == nil || sess == nil || m.settlements == nil || len(snap.Rows) == 0 {
		return nil, nil
	}
	var candidates []progress.Row
	for _, row := range snap.Rows {
		if row.State != progress.ProgressStatePending || row.Verification == nil {
			continue
		}
		id := strings.TrimSpace(row.ID)
		obj := row.Verification.Objective
		if id == "" ||
			strings.TrimSpace(obj.ItemID) != id ||
			strings.TrimSpace(obj.SessionID) == "" ||
			strings.TrimSpace(obj.TurnID) == "" ||
			obj.Artifact.Kind != "source_tree" ||
			row.Verification.Decision.Status != api.VerificationDecisionFailed ||
			strings.TrimSpace(row.Verification.Decision.ReceiptID) == "" {
			continue
		}
		candidates = append(candidates, row)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	currentRev, currentRoot := m.SettledRevision(ctx, m.SourceEvidenceRoot(ctx, sess))
	if strings.TrimSpace(currentRev) == "" || strings.TrimSpace(currentRoot) == "" {
		return nil, nil
	}
	rootID := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
	if strings.TrimSpace(rootID) == "" {
		rootID = sess.ID
	}
	settlements, err := m.settlements.ListVerificationSettlements(ctx, rootID)
	if err != nil {
		return nil, &noticeerr.UnreadError{Fact: "verification results", Cause: err}
	}
	var out map[string]struct{}
	for _, row := range candidates {
		id := strings.TrimSpace(row.ID)
		obj := row.Verification.Objective
		if strings.TrimSpace(obj.SessionID) != rootID {
			continue
		}
		receiptID := strings.TrimSpace(row.Verification.Decision.ReceiptID)
		if sourceMatch(obj.Artifact.Version, obj.Artifact.Identity, currentRev, currentRoot) != api.VerificationSourceMatchCurrent {
			continue
		}
		if !hasCurrentFailedSettlement(settlements, rootID, obj, receiptID, currentRev, currentRoot) {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[id] = struct{}{}
	}
	return out, nil
}

func hasCurrentFailedSettlement(
	settlements []invocation.VerificationSettlement,
	rootID string,
	obj progress.VerificationObjective,
	receiptID, currentRev, currentRoot string,
) bool {
	wantItem := strings.TrimSpace(obj.ItemID)
	wantSession := strings.TrimSpace(obj.SessionID)
	wantTurn := strings.TrimSpace(obj.TurnID)
	for _, s := range settlements {
		if strings.TrimSpace(s.RootSessionID) != rootID ||
			strings.TrimSpace(s.SessionID) != wantSession ||
			strings.TrimSpace(s.TurnID) != wantTurn ||
			strings.TrimSpace(s.ObjectiveID) != wantItem {
			continue
		}
		if s.RunDisposition != api.VerificationRunDispositionExact ||
			s.ExecutionState != api.VerificationExecutionStateExecuted ||
			s.ObjectiveDecision != api.VerificationDecisionFailed {
			continue
		}
		if strings.TrimSpace(s.ChildReceiptID) != receiptID {
			continue
		}
		if sourceMatch(s.SourceRevision, s.SourceRootDigest, currentRev, currentRoot) == api.VerificationSourceMatchCurrent {
			return true
		}
	}
	return false
}
