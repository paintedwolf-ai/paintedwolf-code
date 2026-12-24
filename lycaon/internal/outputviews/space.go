package outputviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// State says what is kept of a view. The row stays through every state.
type State string

// States of a view.
const (
	// StatePending marks a bound view whose file is not written yet.
	StatePending State = "pending"
	// StatePresent marks a view whose file lies in @output.
	StatePresent State = "present"
	// StateReleasing marks a view given up for newer ones whose file and text may still be on disk.
	StateReleasing State = "releasing"
	// StateReleased marks a view of which only the row is left.
	StateReleased State = "released"
)

// Kept reports a view whose text the store still holds for it.
func (s State) Kept() bool { return s == StatePending || s == StatePresent }

// TextReclaimer removes stored texts of a project that nothing refers to.
type TextReclaimer interface {
	ReclaimSpills(ctx context.Context, projectID string, relPaths ...string)
}

// sessionSpace accounts for one session's @output: ended results and jobs are
// rows, the files of running jobs are reservations here. Its lock covers every
// change to either.
type sessionSpace struct {
	mu      sync.Mutex
	users   int
	running map[string]int64
}

func (s *sessionSpace) runningBytes(except string) int64 {
	var total int64
	for hostID, bytes := range s.running {
		if hostID != except {
			total += bytes
		}
	}
	return total
}

func (m *Manager) lockSpace(sessionID string) (*sessionSpace, func()) {
	m.spaceMu.Lock()
	space := m.spaces[sessionID]
	if space == nil {
		space = &sessionSpace{running: map[string]int64{}}
		m.spaces[sessionID] = space
	}
	space.users++
	m.spaceMu.Unlock()

	space.mu.Lock()
	return space, func() {
		idle := len(space.running) == 0
		space.mu.Unlock()
		m.spaceMu.Lock()
		space.users--
		if space.users == 0 && idle && m.spaces[sessionID] == space {
			delete(m.spaces, sessionID)
		}
		m.spaceMu.Unlock()
	}
}

// runningLimit leaves room for the largest result, so running jobs can never
// keep a result from its file.
func (m *Manager) runningLimit() int64 {
	return m.maxSessionBytes - min(tooloutput.DefaultMaxSpillFileBytes, m.maxSessionBytes/2)
}

// admitLocked makes room in tx for need more bytes beside running ones. The
// rows of replaced occurrences do not count: they are about to be rewritten.
func (m *Manager) admitLocked(ctx context.Context, tx *sql.Tx, sessionID string, replaced []string, running, need int64) error {
	allowed := m.maxSessionBytes - running - need
	if allowed < 0 {
		return fmt.Errorf("%w: %d bytes beside %d of running jobs exceed %d", ErrQuotaExceeded, need, running, m.maxSessionBytes)
	}
	left, err := releaseOldest(ctx, tx, sessionID, replaced, allowed)
	if err != nil {
		return err
	}
	if left > allowed {
		return fmt.Errorf("%w: %d bytes beside %d still in use exceed %d", ErrSpaceInUse, need, left, m.maxSessionBytes)
	}
	return nil
}

// releaseOldest gives up the views kept longest ago until at most allowed
// bytes are left, and returns what is left. A text that a message or a
// compaction names would stay on disk, so its view stays and keeps counting.
// What the last two model steps returned stays too, so that the next call can
// still copy it.
// A program that is already running may miss a file it has not opened yet.
func releaseOldest(ctx context.Context, tx *sql.Tx, sessionID string, except []string, allowed int64) (int64, error) {
	encoded, err := json.Marshal(append([]string{}, except...))
	if err != nil {
		return 0, err
	}
	var left int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(retained_bytes), 0) FROM session_output_views
		WHERE session_id = ? AND occurrence_key NOT IN (SELECT value FROM json_each(?))`, sessionID, string(encoded)).Scan(&left); err != nil {
		return 0, fmt.Errorf("count the session's output: %w", err)
	}
	if left <= allowed {
		return left, nil
	}
	oldest, err := db.New(tx).ListReleasableOutputViews(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("list the session's oldest output: %w", err)
	}
	for _, view := range oldest {
		if left <= allowed {
			break
		}
		if view.RetainedBytes == 0 || slices.Contains(except, view.OccurrenceKey) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_output_views SET state = 'releasing', retained_bytes = 0 WHERE host_id = ?`, view.HostID); err != nil {
			return 0, err
		}
		left -= view.RetainedBytes
	}
	return left, nil
}

// finishReleasesLocked removes the files and texts of the session's views that
// were given up. What fails stays marked for the next release or start.
func (m *Manager) finishReleasesLocked(ctx context.Context, sessionID, outputDir string) error {
	views, err := m.listViews(ctx, `session_id = ? AND state = 'releasing'`, sessionID)
	if err != nil {
		return err
	}
	var failed error
	for _, view := range views {
		failed = errors.Join(failed, m.finishReleaseLocked(ctx, view, outputDir))
	}
	return failed
}

// finishReleaseLocked marks the view released last, so that a stop before then
// leaves a row that the next start finds.
func (m *Manager) finishReleaseLocked(ctx context.Context, view View, outputDir string) error {
	if err := m.removeFile(view, outputDir); err != nil {
		return fmt.Errorf("remove released output %s: %w", view.RelPath, err)
	}
	m.reclaimTexts(ctx, view.ProjectID, view.BlobRelPath)
	if err := m.setState(ctx, view, StateReleased); err != nil && !errors.Is(err, ErrOutputViewNotFound) {
		return err
	}
	return nil
}

// afterCommitLocked finishes what a committed change gave up. The change
// stands whatever comes of it, even when the caller has stopped waiting.
func (m *Manager) afterCommitLocked(ctx context.Context, sessionID, outputDir string) {
	if err := m.finishReleasesLocked(context.WithoutCancel(ctx), sessionID, outputDir); err != nil {
		slog.WarnContext(ctx, "released session output is still on disk", "session_id", sessionID, "error", err)
	}
}

func (m *Manager) reclaimTexts(ctx context.Context, projectID string, relPaths ...string) {
	if m.texts != nil && len(relPaths) > 0 {
		m.texts.ReclaimSpills(ctx, projectID, relPaths...)
	}
}

func (m *Manager) setState(ctx context.Context, view View, state State) error {
	res, err := m.database.ExecContext(ctx, `UPDATE session_output_views SET state = ? WHERE host_id = ? AND session_id = ?`,
		state, view.HostID, view.SessionID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrOutputViewNotFound
	}
	return nil
}

func keptNow() string { return timelayout.Format(time.Now()) }

// CountReleased returns how many files under folders, paths relative to the
// session's @output, were given up for newer ones.
func (m *Manager) CountReleased(ctx context.Context, sessionID string, folders []string) (int, error) {
	if m == nil || m.database == nil || len(folders) == 0 {
		return 0, nil
	}
	encoded, err := json.Marshal(folders)
	if err != nil {
		return 0, err
	}
	var count int
	err = m.database.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_output_views
		WHERE session_id = ? AND state IN ('releasing', 'released') AND EXISTS (
			SELECT 1 FROM json_each(?) WHERE value = '' OR substr(rel_path, 1, length(value) + 1) = value || '/')`,
		sessionID, string(encoded)).Scan(&count)
	return count, err
}

// ReserveLive grants a running job up to want bytes for its files. The files
// of other running jobs never make way for it.
func (m *Manager) ReserveLive(ctx context.Context, sessionID, hostID, outputDir string, want int64) (int64, error) {
	space, unlock := m.lockSpace(sessionID)
	defer unlock()
	others := space.runningBytes(hostID)
	grant := max(0, min(want, m.runningLimit()-others))
	if held, ok := space.running[hostID]; ok && grant <= held {
		space.running[hostID] = grant
		return grant, nil
	}
	tx, err := m.database.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	allowed := m.maxSessionBytes - others - grant
	left, err := releaseOldest(ctx, tx, sessionID, nil, allowed)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	grant = max(0, grant-max(0, left-allowed))
	space.running[hostID] = grant
	m.afterCommitLocked(ctx, sessionID, outputDir)
	return grant, nil
}

// SettleLive records the room a running job's files need after a write.
func (m *Manager) SettleLive(sessionID, hostID string, held int64) {
	space, unlock := m.lockSpace(sessionID)
	defer unlock()
	if held <= 0 {
		delete(space.running, hostID)
		return
	}
	space.running[hostID] = held
}
