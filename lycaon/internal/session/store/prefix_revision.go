package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// maxBoundedSuffixRows caps how many rows with seq > SinceSeq (or
// secret_screen_generation > SinceScreenGen) PrefixRevision will inspect.
// A parked host-wait only expects a small number of authorized suffix appends
// (e.g., the assistant tool-call row); exceeding this cap fails closed instead
// of doing O(N) work over unbounded later appends.
const maxBoundedSuffixRows = 16

// PrefixRevisionQuery specifies the origin prefix boundary and baseline
// mutation watermarks captured at foreground completion.
type PrefixRevisionQuery struct {
	BoundOrd       int64
	SinceSeq       int64
	SinceScreenGen int64
	// VerifySince enables post-capture mutation checks against SinceSeq and SinceScreenGen.
	VerifySince bool
}

// PrefixRevisionProof is a durable, transactional O(log N) lineage proof for
// persisted transcript rows up through BoundOrd. All reads execute in a single
// SQLite read transaction using indexed LIMIT seeks (never scanning O(N) rows,
// never triggering TEMP B-TREE sorts, and never relying on post-commit
// in-memory maps).
type PrefixRevisionProof struct {
	BoundOrd       int64
	MinOrd         int64
	CaptureSeq     int64
	CaptureScreenG int64
	BoundRowDigest string
	PrefixPresent  bool
	OriginMutated  bool
}

const (
	prefixMinOrdSQL   = `SELECT ord FROM messages WHERE session_id = ? ORDER BY ord ASC LIMIT 1`
	prefixMaxOrdSQL   = `SELECT ord FROM messages WHERE session_id = ? ORDER BY ord DESC LIMIT 1`
	prefixBoundRowSQL = `SELECT id, seq, secret_screen_generation, content, COALESCE(tool_calls_json, '')
FROM messages WHERE session_id = ? AND ord = ? LIMIT 1`
	prefixMaxSeqSQL = `SELECT seq FROM messages WHERE session_id = ? AND seq > 0 ORDER BY seq DESC LIMIT 1`
	// Explicit "seq > 0" matches partial index idx_messages_session_seq
	// (messages(session_id, seq) WHERE seq > 0) so SQLite uses an indexed range
	// seek in ORDER BY seq ASC order without TEMP B-TREE sorting.
	// Omitting "ord <= ?" from SQL and capping at LIMIT 16 bounds work strictly
	// to at most 16 index entries even when thousands of later appends exist.
	prefixSinceSeqRowsSQL = `SELECT ord FROM messages WHERE session_id = ? AND seq > 0 AND seq > ? ORDER BY seq ASC LIMIT 16`
	prefixMaxScgSQL       = `SELECT secret_screen_generation FROM messages WHERE session_id = ? ORDER BY secret_screen_generation DESC LIMIT 1`
	prefixSinceScgRowsSQL = `SELECT ord FROM messages WHERE session_id = ? AND secret_screen_generation > ? ORDER BY secret_screen_generation ASC LIMIT 16`
)

func hasOriginMutationInBoundedIndexScan(ctx context.Context, tx *sql.Tx, query string, sessionID string, since, boundOrd int64) (bool, error) {
	rows, err := tx.QueryContext(ctx, query, sessionID, since)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var ord int64
		if err := rows.Scan(&ord); err != nil {
			return false, err
		}
		count++
		if ord <= boundOrd {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	// Fail closed if the bounded cap was reached (many later writes since capture)
	// so we never scan O(N) suffix rows.
	return count >= maxBoundedSuffixRows, nil
}

// PrefixRevision verifies persisted origin-prefix integrity in one SQLite read
// transaction using indexed boundary and mutation-clock seeks.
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

	var out PrefixRevisionProof

	// 1. Indexed O(log N) minOrd seek via idx_messages_session_ord.
	if err := tx.QueryRowContext(ctx, prefixMinOrdSQL, id).Scan(&out.MinOrd); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return PrefixRevisionProof{}, err
	}

	// 2. Resolve boundOrd via indexed O(log N) maxOrd seek when not explicitly supplied.
	boundOrd := q.BoundOrd
	if boundOrd <= 0 {
		if err := tx.QueryRowContext(ctx, prefixMaxOrdSQL, id).Scan(&boundOrd); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PrefixRevisionProof{}, err
		}
	}
	out.BoundOrd = boundOrd

	// 3. Exact indexed seek for boundOrd row (verifies existence even with gapped ordinals
	//    and digests content/tool_calls to detect live tail PatchLiveProjection).
	if boundOrd == 0 {
		out.PrefixPresent = true
	} else {
		var rowID, content, toolCallsJSON string
		var rowSeq, rowScg int64
		err := tx.QueryRowContext(ctx, prefixBoundRowSQL, id, boundOrd).Scan(&rowID, &rowSeq, &rowScg, &content, &toolCallsJSON)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			out.PrefixPresent = false
		case err != nil:
			return PrefixRevisionProof{}, err
		default:
			out.PrefixPresent = true
			h := sha256.New()
			fmt.Fprintf(h, "%s\x00%d\x00%d\x00%s\x00%s", rowID, rowSeq, rowScg, content, toolCallsJSON)
			out.BoundRowDigest = fmt.Sprintf("%x", h.Sum(nil)[:12])
		}
	}

	// 4. Capture or verify seq / secret_screen_generation via bounded indexed seeks.
	if !q.VerifySince {
		if err := tx.QueryRowContext(ctx, prefixMaxSeqSQL, id).Scan(&out.CaptureSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PrefixRevisionProof{}, err
		}
		if err := tx.QueryRowContext(ctx, prefixMaxScgSQL, id).Scan(&out.CaptureScreenG); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PrefixRevisionProof{}, err
		}
		return out, nil
	}

	out.CaptureSeq = q.SinceSeq
	out.CaptureScreenG = q.SinceScreenGen
	if boundOrd > 0 {
		mutated, err := hasOriginMutationInBoundedIndexScan(ctx, tx, prefixSinceSeqRowsSQL, id, q.SinceSeq, boundOrd)
		if err != nil {
			return PrefixRevisionProof{}, err
		}
		out.OriginMutated = mutated
		if !out.OriginMutated {
			mutatedScg, err := hasOriginMutationInBoundedIndexScan(ctx, tx, prefixSinceScgRowsSQL, id, q.SinceScreenGen, boundOrd)
			if err != nil {
				return PrefixRevisionProof{}, err
			}
			out.OriginMutated = mutatedScg
		}
	}
	return out, nil
}
