package verification

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

type SourceMatch string

const (
	SourceCurrent SourceMatch = "current"
	SourceChanged SourceMatch = "different_source"
	SourceUnknown SourceMatch = "unknown"
)

// CheckMatchesCurrentSource reports whether a recorded source check matches
// the session's current source revision and observation freshness.
func (m *Service) CheckMatchesCurrentSource(ctx context.Context, sess *api.Session, checkID, sourceRevision, sourceRootDigest string) bool {
	if m == nil || sess == nil {
		return false
	}
	revision, root := m.Revision(ctx, m.SourceEvidenceRoot(ctx, sess))
	if sourceMatch(sourceRevision, sourceRootDigest, revision, root) != SourceCurrent {
		return false
	}
	return !checkStaleByObservation(m, ctx, sess, checkID)
}

func sourceMatch(recordedRevision, recordedRoot, currentRevision, currentRoot string) SourceMatch {
	if recordedRevision == "" || recordedRoot == "" || currentRevision == "" || currentRoot == "" {
		return SourceUnknown
	}
	if recordedRevision == currentRevision && recordedRoot == currentRoot {
		return SourceCurrent
	}
	return SourceChanged
}
