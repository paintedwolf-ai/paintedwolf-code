package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// PendingCompactionEnrichment is one bounded durable staged enrichment
// candidate per session, keyed by source generation, episode, watermark
// ID/ordinal, and source revision. The stage owns its referenced spills
// until atomic promotion or transactional discard.
type PendingCompactionEnrichment struct {
	SourceGeneration  int
	EpisodeID         string
	ChunkRevision     int64
	CoveredThroughOrd int64
	CoveredThroughID  string
	SourceSeq         int64
	Messages          []api.Message
	Continuation      *messageview.Continuation
	TokensBefore      int
	TokensAfter       int
	CreatedAt         time.Time
	// Corrupt reports that a durable staged row exists but its stored
	// projection payload is malformed, incompatible, or damaged and must be
	// discarded transactionally by CAS before reuse.
	Corrupt bool
}

var (
	errPendingStageChanged = errors.New("pending compaction enrichment changed")
	errPendingStageInvalid = errors.New("pending compaction enrichment invalidated")
	errPendingStageCorrupt = errors.New("pending compaction enrichment corrupt")
)

func decodePendingProjection(viewJSON string) (compactionProjection, bool) {
	var projection compactionProjection
	if err := json.Unmarshal([]byte(viewJSON), &projection); err != nil {
		return compactionProjection{}, false
	}
	if projection.Format != 1 ||
		(projection.Continuation != nil && projection.Continuation.Format != messageview.ContinuationFormat) ||
		hasDamagedContinuationProjection(projection) ||
		len(projection.Messages) > messageview.MaxCompactionRows {
		return compactionProjection{}, false
	}
	return projection, true
}

// StagePendingCompactionEnrichment durably stages a completed unadopted
// enrichment candidate and takes ownership of its referenced spills.
// Updates apply only for a current source generation and either a matching
// episode with a strictly monotonic chunk revision or a newer episode that
// advances coverage; older or superseded producers never replace a newer stage.
func (s *sqlCompaction) StagePendingCompactionEnrichment(ctx context.Context, sessionID string, candidate PendingCompactionEnrichment) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(candidate.Messages) > messageview.MaxCompactionRows {
		return false, fmt.Errorf("pending compaction enrichment exceeds its row budget")
	}
	if strings.TrimSpace(candidate.EpisodeID) == "" {
		return false, fmt.Errorf("pending compaction enrichment requires an episode id")
	}
	if candidate.SourceGeneration < 0 || candidate.ChunkRevision < 0 {
		return false, fmt.Errorf("pending compaction enrichment requires non-negative generation and revision")
	}
	viewJSON, err := json.Marshal(compactionProjection{Format: 1, Messages: candidate.Messages, Continuation: candidate.Continuation})
	if err != nil {
		return false, err
	}
	core := s.core
	unlock := core.lockMutation(sessionID)
	defer unlock()

	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)

	sessRow, err := qtx.GetSession(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if int(sessRow.CompactionGeneration) != candidate.SourceGeneration {
		return false, nil
	}
	if err := validateCompactionSource(ctx, qtx, sessionID, CompactionView{
		CoveredThroughOrd: candidate.CoveredThroughOrd,
		CoveredThroughID:  candidate.CoveredThroughID,
		SourceSeq:         candidate.SourceSeq,
	}); err != nil {
		if errors.Is(err, errCompactionSourceChanged) {
			return false, nil
		}
		return false, err
	}

	existing, err := qtx.GetPendingCompactionEnrichment(ctx, sessionID)
	if err != nil && !db.IsNoRows(err) {
		return false, err
	}
	if err == nil {
		replace, replaceErr := shouldReplacePendingStage(ctx, qtx, sessionID, existing, candidate)
		if replaceErr != nil {
			return false, replaceErr
		}
		if !replace {
			return false, nil
		}
	}

	oldRows, err := qtx.ListSessionPendingCompactionSpillRefs(ctx, sessionID)
	if err != nil {
		return false, err
	}
	oldRefs := spillRefsFromPendingCompactionRows(oldRows)

	if err := qtx.UpsertPendingCompactionEnrichment(ctx, db.UpsertPendingCompactionEnrichmentParams{
		SessionID:               sessionID,
		SourceGeneration:        int64(candidate.SourceGeneration),
		EpisodeID:               candidate.EpisodeID,
		ChunkRevision:           candidate.ChunkRevision,
		CoveredThroughOrd:       candidate.CoveredThroughOrd,
		CoveredThroughMessageID: db.NullString(candidate.CoveredThroughID),
		SourceSeq:               candidate.SourceSeq,
		ViewJson:                string(viewJSON),
		TokensBefore:            int64(candidate.TokensBefore),
		TokensAfter:             int64(candidate.TokensAfter),
		CreatedAt:               timelayout.Format(time.Now().UTC()),
	}); err != nil {
		return false, err
	}
	if err := qtx.DeletePendingCompactionSpillRefs(ctx, sessionID); err != nil {
		return false, err
	}
	if err := writePendingCompactionSpillRefs(ctx, qtx, sessionID, sessRow.ProjectID, candidate.Messages); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	reclaimUnreferencedSpills(ctx, core, oldRefs)
	return true, nil
}

func shouldReplacePendingStage(ctx context.Context, qtx *db.Queries, sessionID string, existing db.GetPendingCompactionEnrichmentRow, candidate PendingCompactionEnrichment) (bool, error) {
	if _, valid := decodePendingProjection(existing.ViewJson); !valid {
		return true, nil
	}
	if int(existing.SourceGeneration) > candidate.SourceGeneration {
		return false, nil
	}
	if int(existing.SourceGeneration) < candidate.SourceGeneration {
		return true, nil
	}
	if existing.EpisodeID == candidate.EpisodeID {
		return candidate.ChunkRevision > existing.ChunkRevision, nil
	}
	// Overlapping episode on the same generation: replace only if existing is
	// no longer current or the incoming episode strictly advances coverage.
	if err := validateCompactionSource(ctx, qtx, sessionID, CompactionView{
		CoveredThroughOrd: existing.CoveredThroughOrd,
		CoveredThroughID:  db.StringFromNull(existing.CoveredThroughMessageID),
		SourceSeq:         existing.SourceSeq,
	}); err != nil {
		if errors.Is(err, errCompactionSourceChanged) {
			return true, nil
		}
		return false, err
	}
	if candidate.CoveredThroughOrd != existing.CoveredThroughOrd {
		return candidate.CoveredThroughOrd > existing.CoveredThroughOrd, nil
	}
	return candidate.SourceSeq > existing.SourceSeq, nil
}

// GetPendingCompactionEnrichment returns the session's staged candidate,
// ok=false only when no row exists. Malformed, incompatible, or damaged rows
// are surfaced with Corrupt=true so callers can discard them transactionally
// by CAS without hiding their existence or spill ownership.
func (s *sqlCompaction) GetPendingCompactionEnrichment(ctx context.Context, sessionID string) (*PendingCompactionEnrichment, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	row, err := s.core.queries.GetPendingCompactionEnrichment(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := PendingCompactionEnrichment{
		SourceGeneration:  int(row.SourceGeneration),
		EpisodeID:         row.EpisodeID,
		ChunkRevision:     row.ChunkRevision,
		CoveredThroughOrd: row.CoveredThroughOrd,
		CoveredThroughID:  db.StringFromNull(row.CoveredThroughMessageID),
		SourceSeq:         row.SourceSeq,
		TokensBefore:      int(row.TokensBefore),
		TokensAfter:       int(row.TokensAfter),
	}
	if t, perr := db.ParseTime(row.CreatedAt); perr == nil {
		out.CreatedAt = t
	}
	projection, valid := decodePendingProjection(row.ViewJson)
	if !valid {
		out.Corrupt = true
		return &out, true, nil
	}
	out.Messages, out.Continuation = projection.Messages, projection.Continuation
	return &out, true, nil
}

// PromotePendingCompactionEnrichment validates the staged candidate again and
// atomically publishes the stored staged payload as the active view, advances
// the session generation, transfers spill references, and clears the stage by
// compare-and-swap. Invalid/superseded candidates are discarded transactionally;
// any failed transaction leaves prior state and references intact.
func (s *sqlCompaction) PromotePendingCompactionEnrichment(ctx context.Context, sessionID string, expected PendingCompactionEnrichment) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	core := s.core
	var reclaimRefs []messageSpillRef
	previousGeneration := 0

	err := updateSession(ctx, core, sessionID, func(sess *api.Session) {
		previousGeneration = sess.CompactionGeneration
		sess.CompactionGeneration = expected.SourceGeneration + 1
	}, nil, func(tx *sql.Tx) error {
		qtx := core.queries.WithTx(tx)
		cur, getErr := qtx.GetPendingCompactionEnrichment(ctx, sessionID)
		if db.IsNoRows(getErr) {
			return errPendingStageChanged
		}
		if getErr != nil {
			return getErr
		}
		if !pendingStageMatches(cur, expected) {
			return errPendingStageChanged
		}
		storedProjection, valid := decodePendingProjection(cur.ViewJson)
		if !valid {
			return errPendingStageCorrupt
		}
		if previousGeneration != int(cur.SourceGeneration) {
			return errPendingStageInvalid
		}
		view := CompactionView{
			Generation:        int(cur.SourceGeneration) + 1,
			Messages:          storedProjection.Messages,
			Continuation:      storedProjection.Continuation,
			CoveredThroughOrd: cur.CoveredThroughOrd,
			CoveredThroughID:  db.StringFromNull(cur.CoveredThroughMessageID),
			SourceSeq:         cur.SourceSeq,
			TokensBefore:      int(cur.TokensBefore),
			TokensAfter:       int(cur.TokensAfter),
		}
		if valErr := validateCompactionSource(ctx, qtx, sessionID, view); valErr != nil {
			if errors.Is(valErr, errCompactionSourceChanged) {
				return errPendingStageInvalid
			}
			return valErr
		}
		projectID, projErr := qtx.GetSessionProjectID(ctx, sessionID)
		if projErr != nil {
			return projErr
		}
		oldActiveRows, activeErr := qtx.ListSessionCompactionSpillRefs(ctx, sessionID)
		if activeErr != nil {
			return activeErr
		}
		oldPendingRows, pendErr := qtx.ListSessionPendingCompactionSpillRefs(ctx, sessionID)
		if pendErr != nil {
			return pendErr
		}
		reclaimRefs = append(spillRefsFromCompactionRows(oldActiveRows), spillRefsFromPendingCompactionRows(oldPendingRows)...)

		if upsertErr := qtx.UpsertCompactionView(ctx, db.UpsertCompactionViewParams{
			SessionID:               sessionID,
			Generation:              int64(view.Generation),
			ViewJson:                cur.ViewJson,
			CoveredThroughOrd:       cur.CoveredThroughOrd,
			CoveredThroughMessageID: cur.CoveredThroughMessageID,
			SourceSeq:               cur.SourceSeq,
			TokensBefore:            cur.TokensBefore,
			TokensAfter:             cur.TokensAfter,
			CreatedAt:               timelayout.Format(time.Now().UTC()),
		}); upsertErr != nil {
			return upsertErr
		}
		if delErr := qtx.DeleteCompactionSpillRefs(ctx, sessionID); delErr != nil {
			return delErr
		}
		if writeErr := writeCompactionSpillRefs(ctx, qtx, sessionID, projectID, storedProjection.Messages); writeErr != nil {
			return writeErr
		}
		if delPendErr := qtx.DeletePendingCompactionSpillRefs(ctx, sessionID); delPendErr != nil {
			return delPendErr
		}
		deleted, casErr := qtx.DeletePendingCompactionEnrichmentCAS(ctx, pendingCASParams(sessionID, expected))
		if casErr != nil {
			return casErr
		}
		if deleted != 1 {
			return errPendingStageChanged
		}
		return nil
	})
	if errors.Is(err, errPendingStageChanged) {
		return false, nil
	}
	if errors.Is(err, errPendingStageCorrupt) {
		if discardErr := s.discardPendingEnrichmentCAS(ctx, sessionID, expected, true); discardErr != nil {
			return false, discardErr
		}
		return false, nil
	}
	if errors.Is(err, errPendingStageInvalid) {
		if discardErr := s.discardPendingEnrichmentCAS(ctx, sessionID, expected, false); discardErr != nil {
			return false, discardErr
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reclaimUnreferencedSpills(ctx, core, reclaimRefs)
	return true, nil
}

// DiscardPendingCompactionEnrichment transactionally discards any staged
// enrichment for the session and reclaims its unreferenced spills.
func (s *sqlCompaction) DiscardPendingCompactionEnrichment(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	core := s.core
	unlock := core.lockMutation(sessionID)
	defer unlock()

	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)

	oldRows, err := qtx.ListSessionPendingCompactionSpillRefs(ctx, sessionID)
	if err != nil {
		return err
	}
	oldRefs := spillRefsFromPendingCompactionRows(oldRows)
	if err := qtx.DeletePendingCompactionSpillRefs(ctx, sessionID); err != nil {
		return err
	}
	if err := qtx.DeletePendingCompactionEnrichment(ctx, sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	reclaimUnreferencedSpills(ctx, core, oldRefs)
	return nil
}

func (s *sqlCompaction) discardPendingEnrichmentCAS(ctx context.Context, sessionID string, expected PendingCompactionEnrichment, onlyIfCorrupt bool) error {
	core := s.core
	unlock := core.lockMutation(sessionID)
	defer unlock()

	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)

	cur, err := qtx.GetPendingCompactionEnrichment(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !pendingStageMatches(cur, expected) {
		return nil
	}
	if onlyIfCorrupt {
		if _, valid := decodePendingProjection(cur.ViewJson); valid {
			return nil
		}
	}
	oldRows, err := qtx.ListSessionPendingCompactionSpillRefs(ctx, sessionID)
	if err != nil {
		return err
	}
	deleted, err := qtx.DeletePendingCompactionEnrichmentCAS(ctx, pendingCASParams(sessionID, expected))
	if err != nil {
		return err
	}
	if deleted != 1 {
		return nil
	}
	if err := qtx.DeletePendingCompactionSpillRefs(ctx, sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	reclaimUnreferencedSpills(ctx, core, spillRefsFromPendingCompactionRows(oldRows))
	return nil
}

func clearSupersededPendingEnrichmentTx(ctx context.Context, qtx *db.Queries, sessionID string, newGeneration int) ([]messageSpillRef, error) {
	cur, err := qtx.GetPendingCompactionEnrichment(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if int(cur.SourceGeneration) >= newGeneration {
		return nil, nil
	}
	oldRows, err := qtx.ListSessionPendingCompactionSpillRefs(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := qtx.DeletePendingCompactionSpillRefs(ctx, sessionID); err != nil {
		return nil, err
	}
	if err := qtx.DeletePendingCompactionEnrichment(ctx, sessionID); err != nil {
		return nil, err
	}
	return spillRefsFromPendingCompactionRows(oldRows), nil
}

func pendingStageMatches(cur db.GetPendingCompactionEnrichmentRow, expected PendingCompactionEnrichment) bool {
	return int(cur.SourceGeneration) == expected.SourceGeneration &&
		cur.EpisodeID == expected.EpisodeID &&
		cur.ChunkRevision == expected.ChunkRevision &&
		cur.CoveredThroughOrd == expected.CoveredThroughOrd &&
		db.StringFromNull(cur.CoveredThroughMessageID) == expected.CoveredThroughID &&
		cur.SourceSeq == expected.SourceSeq
}

func pendingCASParams(sessionID string, expected PendingCompactionEnrichment) db.DeletePendingCompactionEnrichmentCASParams {
	return db.DeletePendingCompactionEnrichmentCASParams{
		SessionID:               sessionID,
		SourceGeneration:        int64(expected.SourceGeneration),
		EpisodeID:               expected.EpisodeID,
		ChunkRevision:           expected.ChunkRevision,
		CoveredThroughOrd:       expected.CoveredThroughOrd,
		CoveredThroughMessageID: db.NullString(expected.CoveredThroughID),
		SourceSeq:               expected.SourceSeq,
	}
}
