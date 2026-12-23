package verification

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// CheckMatchesCurrentSource reports whether a recorded source check matches
// the session's current source revision and observation freshness.
func (m *Service) CheckMatchesCurrentSource(ctx context.Context, sess *api.Session, checkID, sourceRevision, sourceRootDigest string) bool {
	if m == nil || sess == nil {
		return false
	}
	revision, root := m.Revision(ctx, m.SourceEvidenceRoot(ctx, sess))
	if sourceMatch(sourceRevision, sourceRootDigest, revision, root) != api.VerificationSourceMatchCurrent {
		return false
	}
	return !checkStaleByObservation(m, ctx, sess, checkID)
}

func sourceMatch(recordedRevision, recordedRoot, currentRevision, currentRoot string) api.VerificationSourceMatch {
	if recordedRevision == "" || recordedRoot == "" || currentRevision == "" || currentRoot == "" {
		return api.VerificationSourceMatchUnknown
	}
	if recordedRevision == currentRevision && recordedRoot == currentRoot {
		return api.VerificationSourceMatchCurrent
	}
	return api.VerificationSourceMatchDifferentSource
}
