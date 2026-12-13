package store

import (
	"context"
	"fmt"
	"strings"
)

// PrefixRevisionProof is an O(1) bounded lineage proof for persisted transcript
// rows up through BoundOrd. It avoids scanning or materializing message bodies
// while detecting any non-append mutation (PatchLiveProjection, UpdateMessage,
// ReplaceScreenedMessage, StampMessageScreenGeneration, CommitRewind) and any
// truncation that drops rows at or below BoundOrd.
type PrefixRevisionProof struct {
	BoundOrd      int64
	MinOrd        int64
	PrefixPresent bool
	MutationRev   uint64
}

func (s *sqlCore) bumpPrefixMutation(sessionID string) {
	if s == nil {
		return
	}
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return
	}
	s.prefixMutationMu.Lock()
	if s.prefixMutationRev == nil {
		s.prefixMutationRev = make(map[string]uint64)
	}
	s.prefixMutationRev[id]++
	s.prefixMutationMu.Unlock()
}

func (s *sqlCore) prefixMutation(sessionID string) uint64 {
	if s == nil {
		return 0
	}
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return 0
	}
	s.prefixMutationMu.Lock()
	rev := s.prefixMutationRev[id]
	s.prefixMutationMu.Unlock()
	return rev
}

// PrefixRevision returns an O(1) revision proof for sessionID bounded to
// boundOrd (or the current max ordinal when boundOrd <= 0).
func (s *sqlTranscript) PrefixRevision(ctx context.Context, sessionID string, boundOrd int64) (PrefixRevisionProof, error) {
	if err := ctx.Err(); err != nil {
		return PrefixRevisionProof{}, err
	}
	id := strings.TrimSpace(sessionID)
	if s == nil || s.core == nil || s.core.queries == nil || id == "" {
		return PrefixRevisionProof{}, fmt.Errorf("transcript store unavailable for prefix revision")
	}
	bounds, err := s.core.queries.GetSessionMessageOrdBounds(ctx, id)
	if err != nil {
		return PrefixRevisionProof{}, err
	}
	if boundOrd <= 0 {
		boundOrd = bounds.MaxOrd
	}
	present := boundOrd == 0 || (bounds.MinOrd > 0 && bounds.MaxOrd >= boundOrd)
	return PrefixRevisionProof{
		BoundOrd:      boundOrd,
		MinOrd:        bounds.MinOrd,
		PrefixPresent: present,
		MutationRev:   s.core.prefixMutation(id),
	}, nil
}
