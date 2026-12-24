package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/storedtext"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

type compactionProjection struct {
	Format       int                       `json:"format"`
	Messages     []api.Message             `json:"messages"`
	Continuation *messageview.Continuation `json:"continuation,omitempty"`
}

// PutCompactionView atomically publishes a fresh view and its next generation.
// A view without a continuation keeps the stored one.
func (s *sqlCompaction) PutCompactionView(ctx context.Context, sessionID string, view CompactionView) error {
	if len(view.Messages) > messageview.MaxCompactionRows {
		return fmt.Errorf("compaction projection exceeds its row budget")
	}
	core := s.core
	var oldRefs []messageSpillRef
	previousGeneration := 0
	err := updateSession(ctx, core, sessionID, func(sess *api.Session) {
		previousGeneration = sess.CompactionGeneration
		sess.CompactionGeneration = view.Generation
	}, nil, func(tx *sql.Tx) error {
		if view.Generation != previousGeneration+1 {
			return fmt.Errorf("compaction generation changed")
		}
		qtx := core.queries.WithTx(tx)
		if err := validateCompactionSource(ctx, qtx, sessionID, view); err != nil {
			return err
		}
		if view.Continuation == nil {
			stored, err := storedContinuation(ctx, qtx, sessionID)
			if err != nil {
				return err
			}
			view.Continuation = stored
		}
		viewJSON, err := json.Marshal(compactionProjection{Format: 1, Messages: view.Messages, Continuation: view.Continuation})
		if err != nil {
			return err
		}
		projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
		if err != nil {
			return err
		}
		oldRows, err := qtx.ListSessionCompactionSpillRefs(ctx, sessionID)
		if err != nil {
			return err
		}
		oldRefs = spillRefsFromCompactionRows(oldRows)
		if err := qtx.UpsertCompactionView(ctx, db.UpsertCompactionViewParams{
			SessionID:               sessionID,
			Generation:              int64(view.Generation),
			ViewJson:                string(viewJSON),
			CoveredThroughOrd:       view.CoveredThroughOrd,
			CoveredThroughMessageID: db.NullString(view.CoveredThroughID),
			SourceSeq:               view.SourceSeq,
			TokensBefore:            int64(view.TokensBefore),
			TokensAfter:             int64(view.TokensAfter),
			CreatedAt:               timelayout.Format(time.Now().UTC()),
		}); err != nil {
			return err
		}
		if err := qtx.DeleteCompactionSpillRefs(ctx, sessionID); err != nil {
			return err
		}
		if err := writeCompactionSpillRefs(ctx, qtx, sessionID, projectID, view.Messages); err != nil {
			return err
		}
		supersededRefs, err := clearSupersededPendingEnrichmentTx(ctx, qtx, sessionID, view.Generation)
		if err != nil {
			return err
		}
		oldRefs = append(oldRefs, supersededRefs...)
		return nil
	})
	if err != nil {
		return err
	}
	reclaimUnreferencedSpills(ctx, core, oldRefs)
	return nil
}

func validateCompactionSource(ctx context.Context, queries *db.Queries, sessionID string, view CompactionView) error {
	clock, err := queries.GetSessionTranscriptSeq(ctx, sessionID)
	if err != nil {
		return err
	}
	if clock < view.SourceSeq || clock-view.SourceSeq > messageview.MaxCompactionRevisionLag {
		return errCompactionSourceChanged
	}
	if view.CoveredThroughOrd > 0 {
		boundary, err := queries.GetMessageOrd(ctx, db.GetMessageOrdParams{SessionID: sessionID, ID: view.CoveredThroughID})
		if db.IsNoRows(err) {
			return errCompactionSourceChanged
		}
		if err != nil {
			return err
		}
		if boundary != view.CoveredThroughOrd {
			return errCompactionSourceChanged
		}
	}
	mutations, err := queries.CountCompactionSourceMutations(ctx, db.CountCompactionSourceMutationsParams{SessionID: sessionID, Ord: view.CoveredThroughOrd, Seq: view.SourceSeq})
	if err != nil {
		return err
	}
	if mutations != 0 {
		return errCompactionSourceChanged
	}
	return nil
}

// GetCompactionView returns the session's compacted view, ok=false when none exists.
func (s *sqlCompaction) GetCompactionView(ctx context.Context, sessionID string) (*CompactionView, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return readCompactionView(ctx, s.core.queries, sessionID)
}

// storedContinuation returns the continuation of the stored view. A damaged view
// has none, so that a fresh one can replace it.
func storedContinuation(ctx context.Context, queries *db.Queries, sessionID string) (*messageview.Continuation, error) {
	row, err := queries.GetCompactionView(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	view, ok, err := decodeCompactionView(row)
	if err != nil {
		slog.WarnContext(ctx, "stored compaction view is damaged; its continuation is dropped", "session_id", sessionID, "error", err)
		return nil, nil
	}
	if !ok {
		return nil, nil
	}
	return view.Continuation, nil
}

func readCompactionView(ctx context.Context, queries *db.Queries, sessionID string) (*CompactionView, bool, error) {
	row, err := queries.GetCompactionView(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return decodeCompactionView(row)
}

func decodeCompactionView(row db.GetCompactionViewRow) (*CompactionView, bool, error) {
	view := CompactionView{
		Generation:        int(row.Generation),
		CoveredThroughOrd: row.CoveredThroughOrd,
		CoveredThroughID:  db.StringFromNull(row.CoveredThroughMessageID),
		SourceSeq:         row.SourceSeq,
		TokensBefore:      int(row.TokensBefore),
		TokensAfter:       int(row.TokensAfter),
	}
	var projection compactionProjection
	if len(row.ViewJson) > 0 && row.ViewJson[0] == '[' {
		// Canonical history rebuilds projections without a continuation contract.
		return nil, false, nil
	}
	var header struct {
		Format       int `json:"format"`
		Continuation *struct {
			Format int `json:"format"`
		} `json:"continuation,omitempty"`
	}
	if err := json.Unmarshal([]byte(row.ViewJson), &header); err != nil {
		return nil, false, err
	}
	if header.Format != 1 || (header.Continuation != nil && header.Continuation.Format != messageview.ContinuationFormat) {
		return nil, false, nil
	}
	if err := json.Unmarshal([]byte(row.ViewJson), &projection); err != nil {
		return nil, false, err
	}
	if hasDamagedContinuationProjection(projection) {
		return nil, false, nil
	}
	view.Messages, view.Continuation = projection.Messages, projection.Continuation
	if t, perr := db.ParseTime(row.CreatedAt); perr == nil {
		view.CreatedAt = t
	}
	return &view, true, nil
}

// ReadHistorySnapshot reads the transcript sequence clock, active compaction
// view, covered-watermark validity, and a bounded canonical tail in one read
// transaction so projection never splices two store revisions or scans an
// unbounded transcript.
func (s *sqlCompaction) ReadHistorySnapshot(ctx context.Context, sessionID string, maxRows int) (HistorySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return HistorySnapshot{}, err
	}
	if maxRows <= 0 {
		maxRows = messageview.MaxCompactionRows
	}
	tx, err := s.core.db.BeginReadTx(ctx)
	if err != nil {
		return HistorySnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.core.queries.WithTx(tx)
	seq, err := qtx.GetSessionTranscriptSeq(ctx, sessionID)
	if err != nil {
		if db.IsNoRows(err) {
			return HistorySnapshot{}, ErrSessionNotFound
		}
		return HistorySnapshot{}, err
	}
	view, ok, err := readCompactionView(ctx, qtx, sessionID)
	if err != nil {
		return HistorySnapshot{}, err
	}
	var viewCurrent bool
	if ok && view != nil {
		vErr := validateCompactionSource(ctx, qtx, sessionID, *view)
		if vErr != nil && !errors.Is(vErr, errCompactionSourceChanged) {
			return HistorySnapshot{}, vErr
		}
		viewCurrent = vErr == nil
	} else {
		view = nil
	}
	tailRows, err := qtx.ListSessionMessagesTail(ctx, db.ListSessionMessagesTailParams{
		SessionID: sessionID,
		Limit:     int64(maxRows) + 1,
	})
	if err != nil {
		return HistorySnapshot{}, err
	}
	truncated := len(tailRows) > maxRows
	if truncated {
		tailRows = tailRows[:maxRows]
	}
	canonical := make([]api.Message, 0, len(tailRows))
	for _, r := range tailRows {
		msg, mapErr := messageFromRow(db.ListSessionMessagesRow(r))
		if mapErr != nil {
			return HistorySnapshot{}, mapErr
		}
		canonical = append(canonical, msg)
	}
	reverseMessages(canonical)
	if truncated && len(canonical) > 0 && (canonical[0].Role == api.MessageRoleTool || api.DraftRecoveryTarget(canonical[0]) != "") {
		canonical, truncated, err = completeLeadingExchangeTx(ctx, qtx, sessionID, canonical)
		if err != nil {
			return HistorySnapshot{}, err
		}
	}
	byID := make(map[string]api.Message, len(canonical))
	for _, msg := range canonical {
		if msg.ID != "" {
			byID[msg.ID] = msg
		}
	}
	var boundaryRow *api.Message
	if view != nil && viewCurrent && view.CoveredThroughOrd > 0 &&
		(len(canonical) == 0 || canonical[0].Ord > view.CoveredThroughOrd) {
		bRows, bErr := qtx.ListSessionMessagesAfterOrd(ctx, db.ListSessionMessagesAfterOrdParams{
			SessionID: sessionID,
			Ord:       view.CoveredThroughOrd - 1,
			Limit:     1,
		})
		if bErr != nil {
			return HistorySnapshot{}, bErr
		}
		if len(bRows) == 1 && bRows[0].Ord == view.CoveredThroughOrd {
			bMsg, mapErr := messageFromRow(db.ListSessionMessagesRow(bRows[0]))
			if mapErr != nil {
				return HistorySnapshot{}, mapErr
			}
			boundaryRow = &bMsg
		}
	}
	currentIntentRow, err := readCurrentIntentRowTx(ctx, qtx, sessionID, byID)
	if err != nil {
		return HistorySnapshot{}, err
	}
	viewSurvivors, err := readViewSurvivorRowsTx(ctx, qtx, sessionID, view, viewCurrent, byID)
	if err != nil {
		return HistorySnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return HistorySnapshot{}, err
	}
	return HistorySnapshot{
		TranscriptSeq:    seq,
		View:             view,
		ViewCurrent:      viewCurrent,
		Canonical:        canonical,
		Truncated:        truncated,
		BoundaryRow:      boundaryRow,
		CurrentIntentRow: currentIntentRow,
		ViewSurvivorRows: viewSurvivors,
	}, nil
}

func completeLeadingExchangeTx(ctx context.Context, qtx *db.Queries, sessionID string, canonical []api.Message) ([]api.Message, bool, error) {
	const pageSize = 64
	const maxLeadingExchangeRows = messageview.MaxCompactionRows
	var prefix []api.Message
	needExchange := true
	beforeOrd := canonical[0].Ord
	for needExchange && len(prefix) < maxLeadingExchangeRows {
		beforeRows, err := qtx.ListSessionMessagesBeforeOrd(ctx, db.ListSessionMessagesBeforeOrdParams{
			SessionID: sessionID,
			Ord:       beforeOrd,
			Limit:     pageSize,
		})
		if err != nil {
			return nil, false, err
		}
		if len(beforeRows) == 0 {
			break
		}
		for _, r := range beforeRows {
			if !needExchange || len(prefix) >= maxLeadingExchangeRows {
				break
			}
			msg, mapErr := messageFromRow(db.ListSessionMessagesRow(r))
			if mapErr != nil {
				return nil, false, mapErr
			}
			prefix = append(prefix, msg)
			needExchange = msg.Role == api.MessageRoleTool || api.DraftRecoveryTarget(msg) != ""
		}
		if !needExchange || len(beforeRows) < pageSize {
			break
		}
		beforeOrd = beforeRows[len(beforeRows)-1].Ord
	}
	drop := 0
	for drop < len(canonical) && (canonical[drop].Role == api.MessageRoleTool || api.DraftRecoveryTarget(canonical[drop]) != "") {
		drop++
	}
	if !needExchange && len(prefix) > 0 {
		reverseMessages(prefix)
		leading := make([]api.Message, 0, len(prefix)-1+drop)
		leading = append(leading, prefix[1:]...)
		leading = append(leading, canonical[:drop]...)
		exchangeClosed := drop < len(canonical)
		if validLeadingExchangeOpener(prefix[0], leading, exchangeClosed) {
			combined := make([]api.Message, 0, len(prefix)+len(canonical))
			combined = append(combined, prefix...)
			combined = append(combined, canonical...)
			return combined, combined[0].Ord > 1, nil
		}
	}
	// Opener was unreachable, wrong role, or lacked exact pair completeness:
	// lawfully omit the entire orphaned leading exchange so no invalid tool
	// result can ever be rendered or serialized.
	if drop > 0 {
		return canonical[drop:], true, nil
	}
	return canonical, true, nil
}

func validLeadingExchangeOpener(opener api.Message, leading []api.Message, exchangeClosed bool) bool {
	if opener.Role == api.MessageRoleTool || api.DraftRecoveryTarget(opener) != "" {
		return false
	}
	var callIDs map[string]bool
	if opener.Role == api.MessageRoleAssistant && len(opener.ToolCalls) > 0 {
		callIDs = make(map[string]bool, len(opener.ToolCalls))
		for _, tc := range opener.ToolCalls {
			if tc.ID != "" {
				callIDs[tc.ID] = true
			}
		}
	}
	seenResults := make(map[string]bool, len(callIDs))
	hasToolResult := false
	for _, m := range leading {
		if m.Role != api.MessageRoleTool {
			continue
		}
		hasToolResult = true
		if opener.Role != api.MessageRoleAssistant || m.ToolResult == nil {
			return false
		}
		callID := m.ToolResult.ToolCallID
		if !callIDs[callID] || seenResults[callID] {
			return false
		}
		seenResults[callID] = true
	}
	if hasToolResult && exchangeClosed && len(seenResults) != len(callIDs) {
		return false
	}
	return true
}

func readMessageByIDTx(ctx context.Context, qtx *db.Queries, sessionID, messageID string) (api.Message, error) {
	position, err := qtx.GetMessageOrd(ctx, db.GetMessageOrdParams{
		SessionID: sessionID, ID: messageID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return api.Message{}, ErrMessageNotFound
	}
	if err != nil {
		return api.Message{}, err
	}
	rows, err := qtx.ListSessionMessagesAfterOrd(ctx, db.ListSessionMessagesAfterOrdParams{
		SessionID: sessionID, Ord: position - 1, Limit: 1,
	})
	if err != nil {
		return api.Message{}, err
	}
	if len(rows) != 1 || rows[0].ID != messageID {
		return api.Message{}, ErrMessageNotFound
	}
	return messageFromRow(db.ListSessionMessagesRow(rows[0]))
}

func readCurrentIntentRowTx(ctx context.Context, qtx *db.Queries, sessionID string, byID map[string]api.Message) (*api.Message, error) {
	turn, err := qtx.GetSessionUserTurnOrdinal(ctx, sessionID)
	if err != nil {
		if db.IsNoRows(err) {
			return nil, nil
		}
		return nil, err
	}
	if turn <= 0 {
		return nil, nil
	}
	openingID, err := qtx.GetUserTurnOpeningMessageID(ctx, db.GetUserTurnOpeningMessageIDParams{
		SessionID: sessionID, Turn: turn,
	})
	if db.IsNoRows(err) || openingID == "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if existing, ok := byID[openingID]; ok {
		if api.IsUserIntentMessage(existing) {
			return &existing, nil
		}
		return nil, nil
	}
	opener, err := readMessageByIDTx(ctx, qtx, sessionID, openingID)
	if errors.Is(err, ErrMessageNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !api.IsUserIntentMessage(opener) {
		return nil, nil
	}
	return &opener, nil
}

func readViewSurvivorRowsTx(ctx context.Context, qtx *db.Queries, sessionID string, view *CompactionView, viewCurrent bool, byID map[string]api.Message) (map[string]api.Message, error) {
	if view == nil || !viewCurrent {
		return nil, nil
	}
	var survivors map[string]api.Message
	for _, row := range view.Messages {
		if row.Ord <= 0 || row.Role != api.MessageRoleAssistant || row.CompactedChunk != nil || row.ID == "" {
			continue
		}
		if _, inTail := byID[row.ID]; inTail {
			continue
		}
		canonRow, err := readMessageByIDTx(ctx, qtx, sessionID, row.ID)
		if errors.Is(err, ErrMessageNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if survivors == nil {
			survivors = make(map[string]api.Message)
		}
		survivors[row.ID] = canonRow
	}
	return survivors, nil
}

// CompactionViewCurrent detects mutations at or below the view watermark.
func (s *sqlCompaction) CompactionViewCurrent(ctx context.Context, sessionID string, coveredThroughOrd int64, coveredThroughID string, sourceSeq int64) (bool, error) {
	err := validateCompactionSource(ctx, s.core.queries, sessionID, CompactionView{
		CoveredThroughOrd: coveredThroughOrd, CoveredThroughID: coveredThroughID, SourceSeq: sourceSeq,
	})
	if errors.Is(err, errCompactionSourceChanged) {
		return false, nil
	}
	return err == nil, err
}

func hasDamagedContinuationProjection(projection compactionProjection) bool {
	if projection.Continuation == nil || len(projection.Messages) == 0 {
		return false
	}
	hasCheckpoint := false
	hasCompactedChunk := false
	for _, msg := range projection.Messages {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			return false
		}
		if msg.CompactionCheckpoint {
			hasCheckpoint = true
		}
		if msg.CompactedChunk != nil {
			hasCompactedChunk = true
			continue
		}
		for _, part := range msg.ContentParts {
			if part.Source == api.ContentSourceCompactedChunk {
				hasCompactedChunk = true
				break
			}
		}
	}
	return hasCheckpoint || hasCompactedChunk
}

// rescreenCompactedViews screens the active and the staged projection.
func (s *sqlCore) rescreenCompactedViews(ctx context.Context, pass storedtext.Pass) (int, error) {
	if pass.Redact == nil {
		return 0, nil
	}
	unlock := s.lockMutation(pass.SessionID)
	defer unlock()
	projectID, err := s.queries.GetSessionProjectID(ctx, pass.SessionID)
	if err != nil {
		return 0, err
	}
	ctx = messageScreenContext(ctx, projectID, pass.SessionID)
	rewritten := 0
	view, err := s.queries.GetCompactionView(ctx, pass.SessionID)
	if err != nil && !db.IsNoRows(err) {
		return 0, err
	}
	if screened := screenProjection(ctx, view.ViewJson, pass.Redact); screened != view.ViewJson {
		n, err := s.queries.ReplaceCompactionViewText(ctx, db.ReplaceCompactionViewTextParams{Screened: screened, SessionID: pass.SessionID, Stored: view.ViewJson})
		if err := replacedOnce(n, err); err != nil {
			return rewritten, err
		}
		rewritten++
	}
	staged, err := s.queries.GetPendingCompactionEnrichment(ctx, pass.SessionID)
	if err != nil && !db.IsNoRows(err) {
		return rewritten, err
	}
	if screened := screenProjection(ctx, staged.ViewJson, pass.Redact); screened != staged.ViewJson {
		n, err := s.queries.ReplacePendingCompactionViewText(ctx, db.ReplacePendingCompactionViewTextParams{Screened: screened, SessionID: pass.SessionID, Stored: staged.ViewJson})
		if err := replacedOnce(n, err); err != nil {
			return rewritten, err
		}
		rewritten++
	}
	return rewritten, nil
}

// screenProjection screens the messages of a projection as messages, which
// drops signed reasoning whole, and everything else as text.
func screenProjection(ctx context.Context, viewJSON string, redact func(string) string) string {
	screened := storedtext.ScreenJSON(viewJSON, redact)
	if screened == viewJSON {
		return viewJSON
	}
	var projection compactionProjection
	if json.Unmarshal([]byte(viewJSON), &projection) != nil || projection.Format != 1 {
		return screened
	}
	screenMessagesForStore(ctx, projection.Messages)
	encoded, err := json.Marshal(projection)
	if err != nil {
		return screened
	}
	return storedtext.ScreenJSON(string(encoded), redact)
}
