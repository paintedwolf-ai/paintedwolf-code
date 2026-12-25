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
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/pkg/api"
)

// SQLJournal persists extension operations in extension_operations.
type SQLJournal struct {
	db db.Handle
	mu sync.Mutex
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

// pending returns the readable operations, with an item error for each other one.
func (j *SQLJournal) pending(ctx context.Context) ([]journalRow, error) {
	rows, err := j.db.QueryContext(ctx,
		pendingOperationsSQL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var left bootrecovery.Items
	var out []journalRow
	for rows.Next() {
		var row journalRow
		var planJSON string
		if err := rows.Scan(&row.ID, &row.Status, &planJSON); err != nil {
			return nil, err
		}
		planErr := json.Unmarshal([]byte(planJSON), &row.Op)
		if err := left.Settled(ctx, bootrecovery.ItemExtension, row.ID, planErr); err != nil {
			return nil, err
		}
		if planErr == nil {
			out = append(out, row)
		}
	}
	return out, errors.Join(rows.Err(), left.Err())
}

// Recover settles interrupted operations before mutations are served.
func (j *SQLJournal) Recover(ctx context.Context, publisher Publisher, events Emitter) error {
	if j == nil || j.db == nil {
		return nil
	}
	var left bootrecovery.Items
	rows, err := j.pending(ctx)
	if err := left.Listed(err); err != nil {
		return errors.Join(err, left.Err())
	}
	for _, row := range rows {
		if err := left.Settled(ctx, bootrecovery.ItemExtension, row.ID, j.resume(ctx, row, publisher, events)); err != nil {
			return err
		}
	}
	return left.Err()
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

// filesMatch reports whether both state files hold the staged replacements.
func filesMatch(op Operation) (bool, error) {
	desired, err := readCommitted(op.DesiredPath)
	if err != nil {
		return false, err
	}
	lock := []byte(nil)
	if strings.TrimSpace(op.LockPath) != "" {
		lock, err = readCommitted(op.LockPath)
		if err != nil {
			return false, err
		}
	}
	return bytes.Equal(desired, op.NextDesired) && bytes.Equal(lock, op.NextLock), nil
}

func readCommitted(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

//go:embed pending_operations.sql
var pendingOperationsSQL string
