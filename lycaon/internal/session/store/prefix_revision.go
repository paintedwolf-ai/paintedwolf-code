package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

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
// SQLite read transaction using indexed LIMIT 1 seeks (never scanning O(N) rows
// or relying on post-commit in-memory maps).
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
	prefixMutSeqSQL = `SELECT ord FROM messages WHERE session_id = ? AND seq > ? AND ord <= ? ORDER BY seq ASC LIMIT 1`
	prefixMaxScgSQL = `SELECT secret_screen_generation FROM messages WHERE session_id = ? ORDER BY secret_screen_generation DESC LIMIT 1`
	prefixMutScgSQL = `SELECT ord FROM messages WHERE session_id = ? AND secret_screen_generation > ? AND ord <= ? ORDER BY secret_screen_generation ASC LIMIT 1`
)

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

	// 4. Capture or verify seq / secret_screen_generation via indexed O(log N) seeks.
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
		var mutatedOrd int64
		if err := tx.QueryRowContext(ctx, prefixMutSeqSQL, id, q.SinceSeq, boundOrd).Scan(&mutatedOrd); err == nil {
			out.OriginMutated = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return PrefixRevisionProof{}, err
		}
		if !out.OriginMutated {
			if err := tx.QueryRowContext(ctx, prefixMutScgSQL, id, q.SinceScreenGen, boundOrd).Scan(&mutatedOrd); err == nil {
				out.OriginMutated = true
			} else if !errors.Is(err, sql.ErrNoRows) {
				return PrefixRevisionProof{}, err
			}
		}
	}
	return out, nil
}
