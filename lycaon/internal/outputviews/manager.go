// Package outputviews owns the lifecycle of read-only materialized result views
// under a session's @output/results/<host-id>/body.{txt,json} namespace.
package outputviews

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scratch"
)

const (
	// DefaultMaxSessionOutputBytes caps the files in one session's @output.
	DefaultMaxSessionOutputBytes int64 = 256 << 20
	recoveryBatchSize                  = 64
)

var (
	// ErrQuotaExceeded marks a file that does not fit even when every file that may make way has.
	ErrQuotaExceeded = errors.New("session output view quota exceeded")
	// ErrOutputViewNotFound marks a view path not bound to the caller's session.
	ErrOutputViewNotFound = errors.New("session output view not found")
	// ErrOutputViewUnavailable marks a view whose backing blob is missing, expired, or corrupt.
	ErrOutputViewUnavailable = errors.New("session output view is unavailable")
	// ErrOccurrenceConflict marks an attempt to rebind an existing occurrence with different content or type.
	ErrOccurrenceConflict = errors.New("session output occurrence identity conflict")

	errReachWithdrawn = fmt.Errorf("%w: the session may no longer read it", ErrOutputViewUnavailable)
)

// LostOutputError marks a file that is missing together with its stored copy.
// It names the call that made the result.
type LostOutputError struct {
	ToolName   string
	ToolCallID string
	Err        error
}

func (e *LostOutputError) Error() string { return e.Err.Error() }

func (e *LostOutputError) Unwrap() error { return e.Err }

// CommandRepairer verifies and repairs existing command stream views under @output.
type CommandRepairer interface {
	RepairCommandOutputView(ctx context.Context, sessionID, outputDir, relPath string) error
	EnsureCommandOutputViews(ctx context.Context, sessionID, outputDir string) error
}

// Representation is how a view's retained bytes are encoded.
type Representation string

// Supported view encodings.
const (
	RepresentationJSON Representation = "json"
	RepresentationText Representation = "text"
)

// OriginReach marks the lists of files a guidance entry reaches. The session
// must still be allowed to read them.
const OriginReach = "reach"

// PublishRequest describes one screened retained result to bind and materialize.
type PublishRequest struct {
	SessionID      string
	ProjectID      string
	OccurrenceKey  string
	ToolName       string
	ToolCallID     string
	BlobRelPath    string
	BlobSHA256     string
	Representation Representation
	Complete       bool
	RetainedBytes  int64
	OriginalBytes  int64
	Origin         string
	OutputDir      string
}

// View is a committed and materialized session output view.
type View struct {
	HostID         string
	SessionID      string
	ProjectID      string
	OccurrenceKey  string
	RelPath        string
	OutputPath     string
	BlobRelPath    string
	BlobSHA256     string
	Representation Representation
	Complete       bool
	RetainedBytes  int64
	OriginalBytes  int64
	Origin         string
	ToolName       string
	ToolCallID     string
	Placement      Placement
}

// Manager commits, materializes, verifies, repairs, and evicts session output views.
type Manager struct {
	authorizeReach  func(context.Context, View) (bool, error)
	database        db.Handle
	dataDir         string
	maxSessionBytes int64

	cmdMu         sync.RWMutex
	commandRepair CommandRepairer

	spaceMu sync.Mutex
	spaces  map[string]*sessionSpace

	verified *scratch.VerifiedFiles
}

// New creates an output view lifecycle manager backed by database and dataDir
// with maxSessionBytes of files per session (non-positive values fall back to
// DefaultMaxSessionOutputBytes so @output stays bounded).
func New(database db.Handle, dataDir string, maxSessionBytes int64) *Manager {
	if maxSessionBytes <= 0 {
		maxSessionBytes = DefaultMaxSessionOutputBytes
	}
	return &Manager{
		database:        database,
		dataDir:         strings.TrimSpace(dataDir),
		maxSessionBytes: maxSessionBytes,
		spaces:          make(map[string]*sessionSpace),
		verified:        scratch.NewVerifiedFiles(),
	}
}

// SetCommandRepairer attaches the existing command stream view repair owner so
// old @output/<program>.{stdout,stderr} paths share the same pre-launch and
// native-read verification seam.
func (m *Manager) SetCommandRepairer(repairer CommandRepairer) {
	if m == nil {
		return
	}
	m.cmdMu.Lock()
	m.commandRepair = repairer
	m.cmdMu.Unlock()
}

func (m *Manager) commandRepairer() CommandRepairer {
	if m == nil {
		return nil
	}
	m.cmdMu.RLock()
	defer m.cmdMu.RUnlock()
	return m.commandRepair
}

// Publish commits the blob reference and session binding before exposing the
// path, then materializes the read-only derived file atomically. Repeated
// publication for the same (session, occurrence) with identical facts is
// idempotent; changing representation, extension, or digest for an existing
// occurrence is refused.
func (m *Manager) Publish(ctx context.Context, req PublishRequest) (published View, publishErr error) {
	if m == nil || m.database == nil || m.dataDir == "" {
		return View{}, fmt.Errorf("%w: manager not configured", ErrOutputViewUnavailable)
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	req.OccurrenceKey = strings.TrimSpace(req.OccurrenceKey)
	req.BlobRelPath = strings.TrimSpace(req.BlobRelPath)
	req.BlobSHA256 = strings.ToLower(strings.TrimSpace(req.BlobSHA256))
	req.OutputDir = strings.TrimSpace(req.OutputDir)
	if req.SessionID == "" || req.ProjectID == "" || req.BlobRelPath == "" || len(req.BlobSHA256) != 64 || req.OutputDir == "" {
		return View{}, fmt.Errorf("%w: incomplete publication request", ErrOutputViewUnavailable)
	}
	if req.RetainedBytes < 0 || req.OriginalBytes < 0 {
		return View{}, fmt.Errorf("%w: negative byte length", ErrOutputViewUnavailable)
	}
	if req.OccurrenceKey == "" {
		req.OccurrenceKey = "occ:" + uuid.NewString()
	}
	ext, err := extensionForRepresentation(req.Representation, req.Complete)
	if err != nil {
		return View{}, err
	}
	if !req.Complete {
		req.Representation = RepresentationText
	}

	space, unlock := m.lockSpace(req.SessionID)
	defer unlock()

	view, created, err := m.commitBinding(ctx, req, ext)
	if err != nil {
		return View{}, err
	}

	if view.Origin == OriginReach {
		if created {
			defer func() {
				if publishErr != nil {
					publishErr = errors.Join(publishErr, m.withdrawReachLocked(context.WithoutCancel(ctx), view, req.OutputDir))
				}
			}()
		}
		if err := m.checkReachLocked(ctx, view, req.OutputDir); err != nil {
			return View{}, err
		}
	}
	if err := m.placeLocked(ctx, space, view, req.OutputDir); err != nil {
		if created && view.Origin != OriginReach {
			// The binding goes even when the caller has stopped waiting.
			return View{}, errors.Join(err, m.deleteViewLocked(context.WithoutCancel(ctx), view, req.OutputDir))
		}
		return View{}, err
	}
	view.Placement = PlacementPresent
	return view, nil
}

func (m *Manager) commitBinding(ctx context.Context, req PublishRequest, ext string) (View, bool, error) {
	tx, err := m.database.BeginTx(ctx, nil)
	if err != nil {
		return View{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, found, err := lookupByOccurrenceTx(ctx, tx, req.SessionID, req.OccurrenceKey)
	if err != nil {
		return View{}, false, err
	}
	if found {
		if existing.ProjectID != req.ProjectID ||
			existing.BlobRelPath != req.BlobRelPath ||
			existing.BlobSHA256 != req.BlobSHA256 ||
			existing.Representation != req.Representation ||
			existing.Complete != req.Complete ||
			existing.RetainedBytes != req.RetainedBytes ||
			existing.OriginalBytes != req.OriginalBytes ||
			existing.Origin != req.Origin {
			return View{}, false, ErrOccurrenceConflict
		}
		if err := tx.Commit(); err != nil {
			return View{}, false, err
		}
		return existing, false, nil
	}

	hostID := uuid.NewString()
	var relPath string
	if req.Origin == OriginReach {
		relPath, err = (scratch.ReachOutput{HostID: hostID}).Path()
	} else {
		relPath, err = (scratch.ResultOutput{HostID: hostID, Extension: ext}).Path()
	}
	if err != nil {
		return View{}, false, err
	}
	completeInt := 0
	if req.Complete {
		completeInt = 1
	}
	now := placementTime()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_output_views (
			host_id, session_id, project_id, occurrence_key, tool_name, tool_call_id,
			rel_path, blob_rel_path, blob_sha256, representation, complete,
			retained_bytes, original_bytes, origin, placement, placed_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		hostID, req.SessionID, req.ProjectID, req.OccurrenceKey, req.ToolName, req.ToolCallID,
		relPath, req.BlobRelPath, req.BlobSHA256, req.Representation, completeInt,
		req.RetainedBytes, req.OriginalBytes, req.Origin, now, now,
	)
	if err != nil {
		return View{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return View{}, false, err
	}
	return View{
		HostID:         hostID,
		SessionID:      req.SessionID,
		ProjectID:      req.ProjectID,
		OccurrenceKey:  req.OccurrenceKey,
		RelPath:        relPath,
		OutputPath:     "@output/" + relPath,
		BlobRelPath:    req.BlobRelPath,
		BlobSHA256:     req.BlobSHA256,
		Representation: req.Representation,
		Complete:       req.Complete,
		RetainedBytes:  req.RetainedBytes,
		OriginalBytes:  req.OriginalBytes,
		Origin:         req.Origin,
		ToolName:       req.ToolName,
		ToolCallID:     req.ToolCallID,
		Placement:      PlacementPending,
	}, true, nil
}

// RecoverPending writes the files whose publication a restart interrupted.
func (m *Manager) RecoverPending(ctx context.Context, outputDir func(context.Context, string) (string, error)) error {
	if m == nil || m.database == nil || outputDir == nil {
		return nil
	}
	after := ""
	recovery := bootrecovery.Items{Kind: "output view"}
	for {
		views, err := m.listViews(ctx, `placement = 'pending' AND host_id > ? ORDER BY host_id LIMIT ?`, after, recoveryBatchSize)
		if err != nil {
			return errors.Join(recovery.Err(), err)
		}
		for _, view := range views {
			after = view.HostID
			dir, dirErr := outputDir(ctx, view.SessionID)
			if dirErr != nil {
				recovery.Fail(view.HostID, fmt.Errorf("output folder of session %s: %w", view.SessionID, dirErr))
				continue
			}
			if err := recovery.Settle(ctx, view.HostID, func(ctx context.Context) error { return m.recoverPendingView(ctx, view, dir) }); err != nil {
				return errors.Join(recovery.Err(), err)
			}
		}
		if len(views) < recoveryBatchSize {
			return recovery.Err()
		}
	}
}

func (m *Manager) recoverPendingView(ctx context.Context, view View, dir string) error {
	space, unlock := m.lockSpace(view.SessionID)
	defer unlock()
	// The row may have changed since the batch was read.
	current, found, err := m.lookupByRelPath(ctx, view.SessionID, view.RelPath)
	if err != nil {
		return err
	}
	if !found {
		// A file without its row belongs to nobody.
		return m.removeTamperedDerived(view, dir)
	}
	view = current
	if err := m.checkReachLocked(ctx, view, dir); err != nil {
		if errors.Is(err, ErrOutputViewUnavailable) {
			return nil
		}
		return err
	}
	err = m.placeLocked(ctx, space, view, dir)
	switch {
	case err == nil, errors.Is(err, ErrOutputViewNotFound):
		return nil
	case errors.Is(err, ErrOutputViewUnavailable), errors.Is(err, ErrQuotaExceeded):
		slog.WarnContext(ctx, "session output view remains pending", "host_id", view.HostID, "session_id", view.SessionID, "error", err)
		return nil
	default:
		return err
	}
}

// EvictView removes one view's durable binding and derived file on disk.
func (m *Manager) EvictView(ctx context.Context, sessionID, hostID, outputDir string) error {
	if m == nil || m.database == nil {
		return nil
	}
	_, unlock := m.lockSpace(sessionID)
	defer unlock()
	views, err := m.listViews(ctx, `session_id = ? AND host_id = ?`, sessionID, hostID)
	if err != nil || len(views) == 0 {
		return err
	}
	view := views[0]
	if view.Origin == OriginReach && outputDir != "" {
		return m.withdrawReachLocked(ctx, view, outputDir)
	}
	return m.deleteViewLocked(ctx, view, outputDir)
}

func (m *Manager) deleteViewLocked(ctx context.Context, view View, outputDir string) error {
	if _, err := m.database.ExecContext(ctx, `DELETE FROM session_output_views WHERE host_id = ? AND session_id = ?`, view.HostID, view.SessionID); err != nil {
		return err
	}
	m.verified.Forget(view.SessionID, view.RelPath)
	if strings.TrimSpace(outputDir) == "" {
		return nil
	}
	return m.removeDerivedFiles(view, outputDir)
}

// ForgetSession drops what is known about the files of a deleted session.
func (m *Manager) ForgetSession(sessionID string) {
	if m == nil {
		return
	}
	m.verified.ForgetSession(sessionID)
}

const viewColumns = `host_id, session_id, project_id, occurrence_key, rel_path, blob_rel_path,
	blob_sha256, representation, complete, retained_bytes, original_bytes, origin,
	tool_name, tool_call_id, placement`

// listViews reads the views that match a constant condition.
func (m *Manager) listViews(ctx context.Context, where string, args ...any) ([]View, error) {
	rows, err := m.database.QueryContext(ctx, `SELECT `+viewColumns+` FROM session_output_views WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []View
	for rows.Next() {
		view, err := scanView(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, rows.Err()
}

func lookupByOccurrenceTx(ctx context.Context, tx *sql.Tx, sessionID, occurrenceKey string) (View, bool, error) {
	return foundView(scanView(tx.QueryRowContext(ctx, `SELECT `+viewColumns+` FROM session_output_views
		WHERE session_id = ? AND occurrence_key = ?`, sessionID, occurrenceKey).Scan))
}

func foundView(view View, err error) (View, bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return View{}, false, nil
	}
	return view, err == nil, err
}

func scanView(scan func(...any) error) (View, error) {
	var v View
	if err := scan(
		&v.HostID, &v.SessionID, &v.ProjectID, &v.OccurrenceKey, &v.RelPath, &v.BlobRelPath,
		&v.BlobSHA256, &v.Representation, &v.Complete, &v.RetainedBytes, &v.OriginalBytes, &v.Origin,
		&v.ToolName, &v.ToolCallID, &v.Placement,
	); err != nil {
		return View{}, err
	}
	v.OutputPath = "@output/" + v.RelPath
	return v, nil
}

func extensionForRepresentation(rep Representation, complete bool) (string, error) {
	if !complete {
		return "txt", nil
	}
	switch rep {
	case RepresentationJSON:
		return "json", nil
	case RepresentationText, "":
		return "txt", nil
	default:
		return "", fmt.Errorf("%w: unsupported representation %q", ErrOutputViewUnavailable, rep)
	}
}
