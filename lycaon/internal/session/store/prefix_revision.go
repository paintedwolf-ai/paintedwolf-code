package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// maxBoundedSuffixRows caps how many rows with seq > SinceSeq PrefixRevision
// will inspect. A parked host-wait only expects a small number of authorized
// suffix appends (e.g., the assistant tool-call row); exceeding this cap fails
// closed instead of doing O(N) work over unbounded later appends.
const maxBoundedSuffixRows = 16

// PrefixRevisionQuery specifies the origin prefix boundary and baseline
// transcript mutation clock captured at foreground completion.
type PrefixRevisionQuery struct {
	BoundOrd int64
	SinceSeq int64
	// VerifySince enables post-capture content-mutation checks against SinceSeq.
	VerifySince bool
}

// PrefixRevisionProof is a durable, transactional O(log N) transcript-content
// lineage proof for persisted rows up through BoundOrd. All reads execute in a
// single SQLite read transaction using indexed LIMIT seeks (never scanning O(N)
// rows, never triggering TEMP B-TREE sorts, and keeping screening-policy
// revisions distinct from transcript content mutations).
type PrefixRevisionProof struct {
	BoundOrd       int64
	MinOrd         int64
	CaptureSeq     int64
	BoundRowDigest string
	PrefixPresent  bool
	OriginMutated  bool
}

func originMutatedSince(ctx context.Context, queries *db.Queries, sessionID string, since, boundOrd int64) (bool, error) {
	ords, err := queries.ListMessageOrdsChangedSince(ctx, db.ListMessageOrdsChangedSinceParams{
		SessionID: sessionID, SinceSeq: since, MaxRows: maxBoundedSuffixRows,
	})
	if err != nil {
		return false, err
	}
	for _, ord := range ords {
		if ord <= boundOrd {
			return true, nil
		}
	}
	// Later rows beyond the cap were never read, so they count as a change.
	return len(ords) >= maxBoundedSuffixRows, nil
}

// PrefixRevision verifies persisted origin-prefix content integrity in one
// SQLite read transaction using indexed boundary and mutation-clock seeks.
func (s *sqlTranscript) PrefixRevision(ctx context.Context, sessionID string, q PrefixRevisionQuery) (PrefixRevisionProof, error) {
	if err := ctx.Err(); err != nil {
		return PrefixRevisionProof{}, err
	}
	id := strings.TrimSpace(sessionID)
	if s == nil || s.core == nil || s.core.db == nil || id == "" {
		return PrefixRevisionProof{}, fmt.Errorf("transcript store unavailable for prefix revision")
	}
	tx, err := s.core.db.BeginReadTx(ctx)
	if err != nil {
		return PrefixRevisionProof{}, err
	}
	defer func() { _ = tx.Rollback() }()

	queries := s.core.queries.WithTx(tx)
	var out PrefixRevisionProof

	// 1. Indexed O(log N) minOrd seek via idx_messages_session_ord.
	if out.MinOrd, err = queries.GetFirstMessageOrd(ctx, id); err != nil && !db.IsNoRows(err) {
		return PrefixRevisionProof{}, err
	}

	// 2. Resolve boundOrd via indexed O(log N) maxOrd seek when not explicitly supplied.
	boundOrd := q.BoundOrd
	if boundOrd <= 0 {
		if boundOrd, err = queries.GetSessionTailMessageOrd(ctx, id); err != nil && !db.IsNoRows(err) {
			return PrefixRevisionProof{}, err
		}
	}
	out.BoundOrd = boundOrd

	// 3. Exact indexed seek for boundOrd row (verifies existence even with gapped ordinals
	//    and digests content/tool_calls to detect live tail PatchLiveProjection).
	if boundOrd == 0 {
		out.PrefixPresent = true
	} else {
		row, err := queries.GetMessageRevisionAtOrd(ctx, db.GetMessageRevisionAtOrdParams{SessionID: id, Ord: boundOrd})
		switch {
		case db.IsNoRows(err):
			out.PrefixPresent = false
		case err != nil:
			return PrefixRevisionProof{}, err
		default:
			out.PrefixPresent = true
			h := sha256.New()
			fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s", row.ID, row.Seq, row.Content, row.ToolCallsJson)
			out.BoundRowDigest = fmt.Sprintf("%x", h.Sum(nil)[:12])
		}
	}

	// 4. Capture or verify transcript content mutation clock (seq) via bounded indexed seek.
	if !q.VerifySince {
		if out.CaptureSeq, err = queries.GetLatestMessageSeq(ctx, id); err != nil && !db.IsNoRows(err) {
			return PrefixRevisionProof{}, err
		}
		return out, nil
	}

	out.CaptureSeq = q.SinceSeq
	if boundOrd > 0 {
		mutated, err := originMutatedSince(ctx, queries, id, q.SinceSeq, boundOrd)
		if err != nil {
			return PrefixRevisionProof{}, err
		}
		out.OriginMutated = mutated
	}
	return out, nil
}
