package extensionstate

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecoveryConflictNotice reports that interrupted extension recovery kept
// a modified file rather than overwriting it and closed the journal entry.
type RecoveryConflictNotice struct {
	OperationID string
	Scope       Scope
	Path        string
}

// ConflictNotifier optionally receives typed conflict notices during recovery.
type ConflictNotifier interface {
	ExtensionRecoveryConflict(ctx context.Context, notice RecoveryConflictNotice)
}

// SQLJournal persists extension operations in extension_operations.
type SQLJournal struct {
	db              db.Handle
	mu              sync.Mutex
	OnConflict      func(ctx context.Context, notice RecoveryConflictNotice)
	conflictNotices []RecoveryConflictNotice
}

// TakeConflictNotices returns and clears any conflict notices recorded during
// recovery so each kept-file notice is surfaced once.
func (j *SQLJournal) TakeConflictNotices() []RecoveryConflictNotice {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.conflictNotices) == 0 {
		return nil
	}
	out := append([]RecoveryConflictNotice(nil), j.conflictNotices...)
	j.conflictNotices = nil
	return out
}

func (j *SQLJournal) recordConflict(ctx context.Context, events Emitter, notice RecoveryConflictNotice) {
	j.mu.Lock()
	j.conflictNotices = append(j.conflictNotices, notice)
	handler := j.OnConflict
	j.mu.Unlock()
	if handler != nil {
		handler(ctx, notice)
	}
	if notifier, ok := events.(ConflictNotifier); ok {
		notifier.ExtensionRecoveryConflict(ctx, notice)
	}
}

// NewSQLJournal wraps the store handle.
func NewSQLJournal(database db.Handle) *SQLJournal {
	return &SQLJournal{db: database}
}

type journalRow struct {
	ID     string
	Status string
	Op     Operation
}

// Begin records the operation before any file is touched.
func (j *SQLJournal) Begin(ctx context.Context, op Operation) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	planJSON, err := json.Marshal(op)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var projectDir, projectID any
	if op.ProjectDir != "" {
		projectDir = op.ProjectDir
	}
	if op.ProjectID != "" {
		projectID = op.ProjectID
	}
	_, err = j.db.ExecContext(ctx,
		`INSERT INTO extension_operations(id, scope, project_dir, project_id, status, plan_json, created_at) VALUES(?,?,?,?,?,?,?)`,
		id, op.Scope, projectDir, projectID, journalPrepared, string(planJSON), now)
	if err != nil {
		return "", err
	}
	return id, nil
}

// FilesApplied marks both state files published.
func (j *SQLJournal) FilesApplied(ctx context.Context, id string) error {
	return j.setStatus(ctx, id, journalFilesApplied)
}

// Finish removes a settled recovery record.
func (j *SQLJournal) Finish(ctx context.Context, id string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.db.ExecContext(ctx, `DELETE FROM extension_operations WHERE id=?`, id)
	return err
}

func (j *SQLJournal) setStatus(ctx context.Context, id, status string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.db.ExecContext(ctx,
		`UPDATE extension_operations SET status=? WHERE id=?`, status, id)
	return err
}

func (j *SQLJournal) pending(ctx context.Context) ([]journalRow, error) {
	rows, err := j.db.QueryContext(ctx,
		pendingOperationsSQL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []journalRow
	for rows.Next() {
		var row journalRow
		var planJSON string
		if err := rows.Scan(&row.ID, &row.Status, &planJSON); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(planJSON), &row.Op); err != nil {
			return nil, fmt.Errorf("extension op %s plan: %w", row.ID, err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Recover settles interrupted operations before mutations are served.
func (j *SQLJournal) Recover(ctx context.Context, publisher Publisher, events Emitter) error {
	if j == nil || j.db == nil {
		return nil
	}
	rows, err := j.pending(ctx)
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, row := range rows {
		if err := j.resume(ctx, row, publisher, events); err != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("recover extension op %s: %w", row.ID, err))
		}
	}
	return recoveryErr
}

func (j *SQLJournal) resume(ctx context.Context, row journalRow, publisher Publisher, events Emitter) error {
	op := row.Op
	scope, err := Scope{Kind: op.Scope, ProjectID: op.ProjectID, ProjectDir: op.ProjectDir}.normalize()
	if err != nil {
		return fmt.Errorf("extension operation %s: %w", row.ID, err)
	}
	release, err := extpacks.AcquireIntentLocks(ctx, []string{scope.contextDir()})
	if err != nil {
		return err
	}
	defer release()
	published, err := filesMatch(op)
	if err != nil {
		return err
	}
	if row.Status == journalPrepared && !published {
		// Verify both files before writing either: restore only when each file
		// still matches either the recorded previous state or the staged bytes.
		// On conflict, keep both files untouched, close the conflicting journal
		// row so startup and later changes proceed, and emit a typed notice once.
		desiredOK, err := fileMatchesPrevOrNext(op.DesiredPath, op.PrevDesired, op.PrevDesiredGone, op.NextDesired)
		if err != nil {
			return err
		}
		if !desiredOK {
			if err := j.Finish(ctx, row.ID); err != nil {
				return err
			}
			j.recordConflict(ctx, events, RecoveryConflictNotice{
				OperationID: row.ID,
				Scope:       scope,
				Path:        op.DesiredPath,
			})
			return nil
		}
		if strings.TrimSpace(op.LockPath) != "" {
			lockOK, err := fileMatchesPrevOrNext(op.LockPath, op.PrevLock, op.PrevLockGone, op.NextLock)
			if err != nil {
				return err
			}
			if !lockOK {
				if err := j.Finish(ctx, row.ID); err != nil {
					return err
				}
				j.recordConflict(ctx, events, RecoveryConflictNotice{
					OperationID: row.ID,
					Scope:       scope,
					Path:        op.LockPath,
				})
				return nil
			}
		}
		// Restore the recorded source state.
		desiredErr := restoreStateFile(op.DesiredPath, stateFile{Bytes: op.PrevDesired, Missing: op.PrevDesiredGone})
		var lockErr error
		if strings.TrimSpace(op.LockPath) != "" {
			lockErr = restoreStateFile(op.LockPath, stateFile{Bytes: op.PrevLock, Missing: op.PrevLockGone})
		}
		if err := errors.Join(desiredErr, lockErr); err != nil {
			return err
		}
		return j.Finish(ctx, row.ID)
	}
	// Complete the published transition.
	if err := j.Finish(ctx, row.ID); err != nil {
		return err
	}
	// A project operation with no registry id — a CLI mutation on a working copy
	// — has no project for the app to refresh.
	if publisher != nil && (op.Scope != api.ExtensionsScopeProject || op.ProjectID != "") {
		publisher.InvalidateProjects(ctx, op.ProjectID)
	}
	if events != nil {
		events.ExtensionsChanged(ctx, Scope{Kind: op.Scope, ProjectID: op.ProjectID, ProjectDir: op.ProjectDir})
	}
	return nil
}

func fileMatchesPrevOrNext(path string, prev []byte, prevGone bool, next []byte) (bool, error) {
	data, missing, err := readCommittedState(path)
	if err != nil {
		return false, err
	}
	if prevGone && missing {
		return true, nil
	}
	if !prevGone && !missing && bytes.Equal(data, prev) {
		return true, nil
	}
	if !missing && bytes.Equal(data, next) {
		return true, nil
	}
	return false, nil
}

// filesMatch reports whether both state files hold the staged replacements.
func filesMatch(op Operation) (bool, error) {
	desired, desiredMissing, err := readCommittedState(op.DesiredPath)
	if err != nil {
		return false, err
	}
	if desiredMissing || !bytes.Equal(desired, op.NextDesired) {
		return false, nil
	}
	if strings.TrimSpace(op.LockPath) != "" {
		lock, lockMissing, err := readCommittedState(op.LockPath)
		if err != nil {
			return false, err
		}
		if lockMissing || !bytes.Equal(lock, op.NextLock) {
			return false, nil
		}
	}
	return true, nil
}

func readCommittedState(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return data, false, nil
}

//go:embed pending_operations.sql
var pendingOperationsSQL string
