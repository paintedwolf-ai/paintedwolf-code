package checkpointcontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/pkg/api"
)

// Rewind errors map to API responses.
var (
	// ErrSessionNotIdle rejects rewinds during live work.
	ErrSessionNotIdle = errors.New("session not idle")
	// ErrWorkersInFlight is the ErrSessionNotIdle of a chat whose turn is over while its workers run.
	ErrWorkersInFlight = fmt.Errorf("%w: workers in flight", ErrSessionNotIdle)
	// ErrRewindAnchorNotFound reports an anchor id absent from the transcript.
	ErrRewindAnchorNotFound = errors.New("rewind anchor not found")
	// ErrRewindAnchorIneligible reports a row that exists but is not a user ask.
	ErrRewindAnchorIneligible = errors.New("rewind anchor ineligible")
)

// RewindResult reports what a rewind changed.
type RewindResult struct {
	RestoredPaths         []string
	TruncatedMessageCount int
	// RestoredPrompt excludes generated attachment content.
	RestoredPrompt string
	// RestoredContentParts preserve structured prompt content.
	RestoredContentParts []api.MessageContentPart
	// RestoredArtifactIDs are visual artifacts linked on the anchor ask.
	RestoredArtifactIDs []string
}

var ErrRewindOperationConflict = errors.New("rewind operation id was already used for different input")

var (
	errRewindOpen              = errors.New("rewind operation is not settled")
	errRewindJournalUnreadable = errors.New("its journal cannot be read")
)

// RewindToPrompt undoes the source contributions from an idle session's prompt onward.
func (m *Rewinds) RewindToPrompt(ctx context.Context, operationID, sessionID, anchorMessageID, planDigest string) (*RewindResult, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.rewindStore == nil) {
		return nil, fmt.Errorf("session manager not configured")
	}
	operationID = strings.TrimSpace(operationID)
	sessionID = strings.TrimSpace(sessionID)
	anchorMessageID = strings.TrimSpace(anchorMessageID)
	if operationID == "" || sessionID == "" || anchorMessageID == "" {
		return nil, ErrRewindAnchorNotFound
	}
	digest := rewindInputDigest(sessionID, anchorMessageID)
	// An open rewind is settled below, under the operation gate.
	if replayed, ok, err := m.replayRewind(ctx, operationID, sessionID, anchorMessageID, digest); (err != nil || ok) && !errors.Is(err, errRewindOpen) {
		return replayed, err
	}
	lock := m.prompt.Acquire(sessionID)
	if !lock.TryLock() {
		return nil, ErrSessionNotIdle
	}
	defer lock.Unlock()
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := m.assertRewindIdle(ctx, sess); err != nil {
		return nil, err
	}
	if err := m.SettleOpenRewinds(ctx, sessionID); err != nil {
		return nil, err
	}
	// Recheck after acquiring the operation gate.
	if replayed, ok, err := m.replayRewind(ctx, operationID, sessionID, anchorMessageID, digest); err != nil || ok {
		return replayed, err
	}

	msgs, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	anchor, ok := findMessage(msgs, anchorMessageID)
	if !ok {
		return nil, ErrRewindAnchorNotFound
	}
	if !api.IsUserIntentMessage(anchor) {
		return nil, ErrRewindAnchorIneligible
	}

	result := &RewindResult{
		RestoredPrompt:       api.MessageUserInstructionContent(anchor),
		RestoredContentParts: append([]api.MessageContentPart(nil), anchor.ContentParts...),
		RestoredArtifactIDs:  append([]string(nil), anchor.ArtifactIDs...),
	}

	// Persist checkpoint anchor IDs before truncation removes their messages.
	cpStore, err := m.captures.ForSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	rootID := sessiontree.RootID(ctx, m.sessionStore, sessionID)
	anchorIDs := eligibleAnchorIDsFrom(msgs, anchorMessageID)
	removed, err := m.executeRewind(ctx, cpStore, rootID, operationID, digest, sessionID, anchorMessageID, anchorIDs, planDigest, result)
	if err != nil {
		return nil, err
	}
	result.TruncatedMessageCount = removed

	m.rollbackEphemeralState(ctx, sess)
	m.dropCommittedRewindFiles(context.WithoutCancel(ctx), cpStore, sessionID, operationID, anchorIDs)
	m.publishRewound(ctx, sessionID)
	return result, nil
}

func rewindInputDigest(sessionID, anchorMessageID string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + anchorMessageID + "\x00before_turn"))
	return hex.EncodeToString(sum[:])
}

// rewindResultAPI preserves an empty restored_paths array on the wire.
func rewindResultAPI(result *RewindResult) api.RewindSessionResponse {
	return api.RewindSessionResponse{
		RestoredPaths:         append([]string{}, result.RestoredPaths...),
		TruncatedMessageCount: result.TruncatedMessageCount,
		RestoredPrompt:        result.RestoredPrompt,
		RestoredContentParts:  append([]api.MessageContentPart(nil), result.RestoredContentParts...),
		RestoredArtifactIDs:   append([]string(nil), result.RestoredArtifactIDs...),
	}
}

func rewindResultFromAPI(response api.RewindSessionResponse) *RewindResult {
	return &RewindResult{
		RestoredPaths:         append([]string{}, response.RestoredPaths...),
		TruncatedMessageCount: response.TruncatedMessageCount,
		RestoredPrompt:        response.RestoredPrompt,
		RestoredContentParts:  append([]api.MessageContentPart(nil), response.RestoredContentParts...),
		RestoredArtifactIDs:   append([]string(nil), response.RestoredArtifactIDs...),
	}
}

func (m *Rewinds) replayRewind(ctx context.Context, operationID, sessionID, anchorMessageID, digest string) (*RewindResult, bool, error) {
	op, err := m.rewindStore.GetRewindOperation(ctx, operationID)
	if err != nil || op == nil {
		return nil, false, err
	}
	if op.SessionID != sessionID || op.AnchorMessageID != anchorMessageID || op.InputDigest != digest {
		return nil, true, ErrRewindOperationConflict
	}
	switch op.Status {
	case store.RewindCommitted:
	case store.RewindRolledBack:
		return nil, false, nil
	case store.RewindPrepared:
		return nil, true, fmt.Errorf("%w: %s", errRewindOpen, operationID)
	default:
		return nil, true, fmt.Errorf("rewind operation %s is %s", operationID, op.Status)
	}
	var response api.RewindSessionResponse
	if err := json.Unmarshal([]byte(op.ResponseJSON), &response); err != nil {
		return nil, true, fmt.Errorf("decode rewind operation receipt: %w", err)
	}
	return rewindResultFromAPI(response), true, nil
}

// executeRewind changes the files, then commits the chat. The files' journal alone says whether an
// interrupted rewind goes forward or back; its row says only whether it is committed.
func (m *Rewinds) executeRewind(ctx context.Context, cpStore *sessioncheckpoint.Store, rootID, operationID, inputDigest, sessionID, anchorMessageID string, anchorIDs []string, planDigest string, result *RewindResult) (int, error) {
	if cpStore == nil {
		return 0, fmt.Errorf("rewind checkpoint store unavailable")
	}
	journal, err := m.prepareRewind(ctx, cpStore, rootID, operationID, inputDigest, sessionID, anchorMessageID, anchorIDs, planDigest)
	if err != nil {
		return 0, err
	}
	// The rows below settle a rewind whose caller may be gone.
	settling := context.WithoutCancel(ctx)
	restored, err := applyRewindJournal(journal)
	if err != nil {
		return 0, errors.Join(err, m.rollBackRewind(settling, journal, err.Error()))
	}
	result.RestoredPaths = restored
	removed, err := m.rewindStore.CommitRewind(ctx, operationID, sessionID, anchorMessageID, rewindResultAPI(result))
	if err == nil {
		return removed, nil
	}
	// A commit can succeed and still report an error; the row knows.
	op, getErr := m.rewindStore.GetRewindOperation(settling, operationID)
	switch {
	case getErr != nil:
		return 0, errors.Join(err, fmt.Errorf("resolve ambiguous rewind commit: %w", getErr))
	case op == nil:
		return 0, errors.Join(err, fmt.Errorf("resolve ambiguous rewind commit: receipt missing"))
	case op.Status != store.RewindCommitted:
		return 0, errors.Join(err, m.rollBackRewind(settling, journal, err.Error()))
	}
	var response api.RewindSessionResponse
	if err := json.Unmarshal([]byte(op.ResponseJSON), &response); err != nil {
		return 0, err
	}
	*result = *rewindResultFromAPI(response)
	return response.TruncatedMessageCount, nil
}

// prepareRewind writes the journal, then the row that makes recovery look for it.
func (m *Rewinds) prepareRewind(ctx context.Context, cpStore *sessioncheckpoint.Store, rootID, operationID, inputDigest, sessionID, anchorMessageID string, anchorIDs []string, planDigest string) (*sessioncheckpoint.Journal, error) {
	man, err := cpStore.Load(ctx, rootID, anchorMessageID)
	if errors.Is(err, checkpointrefs.ErrMissing) {
		man = &sessioncheckpoint.Manifest{SessionID: rootID, AnchorMessageID: anchorMessageID, ProjectDir: cpStore.ProjectDir()}
	} else if err != nil {
		return nil, err
	}
	discard := func(cause error) error { return errors.Join(cause, cpStore.DropRewind(operationID)) }
	journal, err := m.prepareSourceRewindJournal(ctx, cpStore, man, operationID, sessionID, anchorIDs)
	if err != nil {
		return nil, discard(err)
	}
	messages, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return nil, discard(err)
	}
	currentDigest, err := rewindPlanDigest(messages, journal.Source)
	if err != nil {
		return nil, discard(err)
	}
	if planDigest == "" || currentDigest != planDigest {
		return nil, discard(ErrRewindPlanChanged)
	}
	err = m.rewindStore.PrepareRewind(ctx, store.RewindOperation{
		ID: operationID, SessionID: sessionID, AnchorMessageID: anchorMessageID,
		InputDigest: inputDigest, ProjectDir: cpStore.ProjectDir(), Status: store.RewindPrepared,
		CheckpointAnchorIDs: anchorIDs,
	})
	if err == nil {
		return journal, nil
	}
	settling := context.WithoutCancel(ctx)
	op, getErr := m.rewindStore.GetRewindOperation(settling, operationID)
	switch {
	case getErr != nil:
		return nil, errors.Join(err, getErr)
	case op != nil && op.Status == store.RewindPrepared:
		return nil, errors.Join(err, m.rollBackRewind(settling, journal, err.Error()))
	default:
		return nil, discard(err)
	}
}

// rollBackRewind restores the files and records how that ended. A rollback that stopped for another
// reason than a changed file stays open: the next start goes on where the journal stands.
func (m *Rewinds) rollBackRewind(ctx context.Context, journal *sessioncheckpoint.Journal, detail string) error {
	err := journal.Rollback()
	switch {
	case err == nil:
		return m.settleRewind(ctx, journal.ID, store.RewindRolledBack, detail)
	case errors.Is(err, sourcerewind.ErrDiverged):
		return errors.Join(err, m.settleRewind(ctx, journal.ID, store.RewindDiverged, err.Error()))
	default:
		return err
	}
}

func (m *Rewinds) settleRewind(ctx context.Context, id string, status store.RewindStatus, detail string) error {
	if err := m.rewindStore.SettleRewind(ctx, id, status, detail); err != nil {
		return fmt.Errorf("record rewind %s as %s: %w", id, status, err)
	}
	return nil
}

// dropRewindFiles removes what a committed rewind leaves behind: its journal and the saved files of
// the removed turns.
func (m *Rewinds) dropRewindFiles(ctx context.Context, checkpoint *sessioncheckpoint.Store, sessionID, operationID string, anchorIDs []string) error {
	rootID := sessiontree.RootID(ctx, m.sessionStore, sessionID)
	return errors.Join(checkpoint.DropRewind(operationID), m.captures.Capture.DropAnchors(ctx, checkpoint, rootID, anchorIDs))
}

// dropCommittedRewindFiles does not fail a rewind that is committed: the sweep at the next start
// removes what is left.
func (m *Rewinds) dropCommittedRewindFiles(ctx context.Context, checkpoint *sessioncheckpoint.Store, sessionID, operationID string, anchorIDs []string) {
	if err := m.dropRewindFiles(ctx, checkpoint, sessionID, operationID, anchorIDs); err != nil {
		slog.WarnContext(ctx, "files of a finished rewind stay until the next start",
			"component", "session", "session_id", sessionID, "operation_id", operationID, "error", err)
	}
}

// RecoverRewinds resolves interrupted rewind operations at boot, then sweeps
// the files and rows of finished ones.
func (m *Rewinds) RecoverRewinds(ctx context.Context) error {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.rewindStore == nil) {
		return fmt.Errorf("session manager not configured")
	}
	operations, err := m.rewindStore.RewindOperationsForRecovery(ctx)
	if err != nil {
		return err
	}
	recoveryErr := m.resolveRewindOperations(ctx, operations)
	return errors.Join(recoveryErr, m.sweepSettledRewinds(ctx))
}

// RecoverRewindsForSession resolves one session's interrupted rewinds.
// Cleanup of finished operations is boot-scoped.
func (m *Rewinds) RecoverRewindsForSession(ctx context.Context, sessionID string) error {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.rewindStore == nil) || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	operations, err := m.rewindStore.RewindOperationsForRecoverySession(ctx, sessionID)
	if err != nil {
		return err
	}
	return m.resolveRewindOperations(ctx, operations)
}

// SettleOpenRewinds finishes what an earlier rewind of this chat left open, so that nothing new
// starts from files and messages that do not belong together. The caller holds the chat's prompt lock.
func (m *Rewinds) SettleOpenRewinds(ctx context.Context, sessionID string) error {
	operations, err := m.rewindStore.RewindOperationsForRecoverySession(ctx, sessionID)
	if err != nil || len(operations) == 0 {
		return err
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, op := range operations {
		err := m.resolveOneRewindOperation(ctx, op)
		if errors.Is(err, errRewindJournalUnreadable) {
			// No later attempt would do better, and the chat must stay usable.
			slog.ErrorContext(ctx, "an interrupted rewind stays open",
				"component", "session", "session_id", sessionID, "operation_id", op.ID, "error", err)
			continue
		}
		if err != nil {
			return err
		}
	}
	m.rollbackEphemeralState(ctx, sess)
	m.publishRewound(ctx, sess.ID)
	return nil
}

func (m *Rewinds) resolveRewindOperations(ctx context.Context, operations []store.RewindOperation) error {
	// Missing recovery storage leaves operation receipts unchanged.
	if len(operations) > 0 && strings.TrimSpace(m.captures.dataDir) == "" {
		return fmt.Errorf("recover rewinds: %w", ErrCheckpointRootUnset)
	}
	var recoveryErr error
	for _, op := range operations {
		recoveryErr = errors.Join(recoveryErr, m.resolveOneRewindOperation(ctx, op))
	}
	return recoveryErr
}

// resolveOneRewindOperation finishes an open rewind in the direction its journal records.
func (m *Rewinds) resolveOneRewindOperation(ctx context.Context, op store.RewindOperation) error {
	// Each journal resolves against its project checkpoint store.
	checkpoint := sessioncheckpoint.New(m.captures.dataDir, op.ProjectDir, m.captures.references)
	if checkpoint == nil {
		err := fmt.Errorf("rewind operation %s names no project root", op.ID)
		return errors.Join(err, m.settleRewind(ctx, op.ID, store.RewindDiverged, err.Error()))
	}
	journal, err := sessioncheckpoint.LoadOperationJournal(m.captures.dataDir, op)
	if err != nil {
		return fmt.Errorf("recover rewind %s: %w: %w", op.ID, errRewindJournalUnreadable, err)
	}
	if err := m.bindSourceRewindJournal(ctx, journal); err != nil {
		return err
	}
	if journal.GoesForward() {
		return m.completeRecoveredRewind(ctx, op, journal, checkpoint)
	}
	if err := m.rollBackRewind(ctx, journal, "recovered interrupted rewind"); err != nil {
		return fmt.Errorf("roll back rewind %s: %w", op.ID, err)
	}
	return nil
}

// Commit applied files before reclaiming unreachable checkpoint anchors.
func (m *Rewinds) completeRecoveredRewind(ctx context.Context, op store.RewindOperation, journal *sessioncheckpoint.Journal, checkpoint *sessioncheckpoint.Store) error {
	// The files are written; this brings the open documents in line with them.
	if _, err := journal.Apply(); err != nil {
		return err
	}
	response, err := m.rewindRecoveryResponse(ctx, op, journal)
	if err != nil {
		return fmt.Errorf("build rewind %s receipt: %w", op.ID, err)
	}
	if _, err := m.rewindStore.CommitRewind(ctx, op.ID, op.SessionID, op.AnchorMessageID, response); err != nil {
		return fmt.Errorf("commit rewind %s: %w", op.ID, err)
	}
	m.dropCommittedRewindFiles(ctx, checkpoint, op.SessionID, op.ID, op.CheckpointAnchorIDs)
	return nil
}

const (
	// rewindReceiptRetention is how long a finished rewind answers a repeated request.
	rewindReceiptRetention = 24 * time.Hour
	// divergedRewindRetention keeps the journal of a rewind that could not be finished.
	divergedRewindRetention = db.DefaultOperationJournalRetention
)

// sweepSettledRewinds removes the files of finished rewinds, then their rows. A row stays until its
// files are gone, because nothing else leads to them.
func (m *Rewinds) sweepSettledRewinds(ctx context.Context) error {
	rows, err := m.rewindStore.SettledRewindOperationsForSweep(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var sweepErr error
	for _, row := range rows {
		if err := m.sweepSettledRewind(ctx, row, now); err != nil {
			sweepErr = errors.Join(sweepErr, fmt.Errorf("sweep rewind %s: %w", row.ID, err))
		}
	}
	return sweepErr
}

func (m *Rewinds) sweepSettledRewind(ctx context.Context, row store.RewindOperationSweepItem, now time.Time) error {
	retention := rewindReceiptRetention
	if row.Status == store.RewindDiverged {
		retention = divergedRewindRetention
	}
	cutoff := now.Add(-retention)
	expired := !row.CreatedAt.After(cutoff)
	if row.Status == store.RewindDiverged && !expired {
		return nil
	}
	if strings.TrimSpace(row.ProjectDir) != "" {
		checkpoint := sessioncheckpoint.New(m.captures.dataDir, row.ProjectDir, m.captures.references)
		if checkpoint == nil {
			return ErrCheckpointRootUnset
		}
		var anchors []string
		if row.Status == store.RewindCommitted {
			anchors = row.CheckpointAnchorIDs
		}
		if err := m.dropRewindFiles(ctx, checkpoint, row.SessionID, row.ID, anchors); err != nil {
			return err
		}
	}
	if !expired {
		return nil
	}
	return m.rewindStore.DeleteRewindOperation(ctx, row.ID, cutoff)
}

func (m *Rewinds) rewindRecoveryResponse(ctx context.Context, op store.RewindOperation, journal *sessioncheckpoint.Journal) (api.RewindSessionResponse, error) {
	messages, err := m.transcriptStore.GetMessages(ctx, op.SessionID)
	if err != nil {
		return api.RewindSessionResponse{}, err
	}
	anchor, ok := findMessage(messages, op.AnchorMessageID)
	if !ok || !api.IsUserIntentMessage(anchor) {
		return api.RewindSessionResponse{}, ErrRewindAnchorNotFound
	}
	return api.RewindSessionResponse{
		RestoredPaths:        journal.Source.Paths(),
		RestoredPrompt:       api.MessageUserInstructionContent(anchor),
		RestoredContentParts: append([]api.MessageContentPart(nil), anchor.ContentParts...),
		RestoredArtifactIDs:  append([]string(nil), anchor.ArtifactIDs...),
	}, nil
}

// assertRewindIdle rejects a rewind that would race live work.
func (m *Rewinds) assertRewindIdle(ctx context.Context, sess *api.Session) error {
	if sess == nil {
		return store.ErrSessionNotFound
	}
	switch sess.Status {
	case api.SessionStatusIdle, api.SessionStatusError:
	default:
		return fmt.Errorf("%w: status %s", ErrSessionNotIdle, sess.Status)
	}
	state := m.runtime.WorkersInFlight(ctx, sess)
	if state > 0 {
		return fmt.Errorf("%w: %d", ErrWorkersInFlight, state)
	}
	return nil
}

func findMessage(msgs []api.Message, id string) (api.Message, bool) {
	for _, m := range msgs {
		if m.ID == id {
			return m, true
		}
	}
	return api.Message{}, false
}

// Collect unreachable checkpoint anchors while their transcript messages still exist.
func eligibleAnchorIDsFrom(msgs []api.Message, anchorMessageID string) []string {
	var ids []string
	dropping := false
	for _, msg := range msgs {
		if msg.ID == anchorMessageID {
			dropping = true
		}
		if !dropping || !api.IsUserIntentMessage(msg) {
			continue
		}
		ids = append(ids, msg.ID)
	}
	return ids
}

// Convert apply panics to errors so the recorded journal phase can guide rollback.
func applyRewindJournal(journal *sessioncheckpoint.Journal) (restored []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic applying rewind journal: %v", r)
		}
	}()
	return journal.Apply()
}

// publishRewound invalidates the transcript after rows are removed.
func (m *Rewinds) publishRewound(ctx context.Context, sessionID string) {
	if m == nil || m.events == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.rewindStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return
	}
	lastMessage, _ := m.transcriptStore.LastTurnMessageContent(ctx, sessionID)
	m.events.PublishSession(ctx, sess.ProjectID, sessionID,
		sess.Status, lastMessage)
}
