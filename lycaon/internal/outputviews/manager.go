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
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scratch"
)

const (
	// DefaultMaxSessionOutputBytes caps total retained result views per session.
	DefaultMaxSessionOutputBytes int64 = 256 << 20
	recoveryBatchSize                  = 64
)

var (
	// ErrQuotaExceeded marks a publication or repair that would exceed the session's view quota.
	ErrQuotaExceeded = errors.New("session output view quota exceeded")
	// ErrOutputViewNotFound marks a view path not bound to the caller's session.
	ErrOutputViewNotFound = errors.New("session output view not found")
	// ErrOutputViewUnavailable marks a view whose backing blob is missing, expired, or corrupt.
	ErrOutputViewUnavailable = errors.New("session output view is unavailable")
	// ErrOccurrenceConflict marks an attempt to rebind an existing occurrence with different content or type.
	ErrOccurrenceConflict = errors.New("session output occurrence identity conflict")
)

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

// ResultPath is the @output path the request's result is published at. One
// occurrence in one session always has the same path, so a caller can record
// what is known about the file before it exists.
func (r PublishRequest) ResultPath() (string, error) {
	if strings.TrimSpace(r.SessionID) == "" || strings.TrimSpace(r.OccurrenceKey) == "" {
		return "", fmt.Errorf("%w: a result path needs a session and an occurrence", ErrOutputViewUnavailable)
	}
	ext, err := extensionForRepresentation(r.Representation, r.Complete)
	if err != nil {
		return "", err
	}
	rel, err := scratch.ResultOutput{HostID: r.resultHostID(), Extension: ext}.Path()
	if err != nil {
		return "", err
	}
	return "@output/" + rel, nil
}

func (r PublishRequest) resultHostID() string {
	key := strings.TrimSpace(r.SessionID) + "\x00" + strings.TrimSpace(r.OccurrenceKey)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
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
}

// Manager commits, materializes, verifies, repairs, and evicts session output views.
type Manager struct {
	authorizeReach  func(context.Context, View) (bool, error)
	database        db.Handle
	dataDir         string
	maxSessionBytes int64

	cmdMu         sync.RWMutex
	commandRepair CommandRepairer

	lockMu sync.Mutex
	locks  map[string]*refLock

	verified *scratch.BoundedStatCache
}

type refLock struct {
	mu    sync.Mutex
	users int
}

// New creates an output view lifecycle manager backed by database and dataDir
// with per-session quota maxSessionBytes (non-positive values fall back to
// DefaultMaxSessionOutputBytes so the quota stays bounded).
func New(database db.Handle, dataDir string, maxSessionBytes int64) *Manager {
	if maxSessionBytes <= 0 {
		maxSessionBytes = DefaultMaxSessionOutputBytes
	}
	return &Manager{
		database:        database,
		dataDir:         strings.TrimSpace(dataDir),
		maxSessionBytes: maxSessionBytes,
		locks:           make(map[string]*refLock),
		verified:        scratch.NewBoundedStatCache(),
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

	unlockOcc := m.lockView(req.SessionID, "occ:"+req.OccurrenceKey)
	defer unlockOcc()

	view, created, err := m.commitBinding(ctx, req, ext)
	if err != nil {
		return View{}, err
	}

	unlock := m.lockView(view.SessionID, view.RelPath)
	defer unlock()

	if view.Origin == "reach" {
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
	if err := m.materializeViewLocked(ctx, view, req.OutputDir); err != nil {
		if view.Origin == "reach" {
			return View{}, err
		}
		if created {
			if _, delErr := m.database.ExecContext(ctx, `DELETE FROM session_output_views WHERE host_id = ? AND session_id = ? AND materialized = 0`, view.HostID, view.SessionID); delErr != nil {
				slog.WarnContext(ctx, "delete pending output view binding after materialization failure", "session_id", view.SessionID, "host_id", view.HostID, "error", delErr)
			}
			m.deleteCachedStat(view.SessionID, view.RelPath)
			_ = m.removeDerivedFiles(view, req.OutputDir)
		}
		return View{}, err
	}
	res, err := m.database.ExecContext(ctx, `UPDATE session_output_views SET materialized = 1 WHERE host_id = ? AND session_id = ?`, view.HostID, view.SessionID)
	if err != nil {
		return View{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return View{}, err
	}
	if affected != 1 {
		// Binding was evicted or session was deleted concurrently; remove any orphan file.
		m.deleteCachedStat(view.SessionID, view.RelPath)
		_ = m.removeDerivedFiles(view, req.OutputDir)
		return View{}, ErrOutputViewUnavailable
	}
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

	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(retained_bytes), 0) FROM session_output_views WHERE session_id = ?`, req.SessionID).Scan(&used); err != nil {
		return View{}, false, err
	}
	if m.maxSessionBytes > 0 && used+req.RetainedBytes > m.maxSessionBytes {
		return View{}, false, fmt.Errorf("%w: %d + %d > %d", ErrQuotaExceeded, used, req.RetainedBytes, m.maxSessionBytes)
	}

	hostID := uuid.NewString()
	var relPath string
	if strings.EqualFold(strings.TrimSpace(req.Origin), "reach") {
		relPath, err = (scratch.ReachOutput{HostID: hostID}).Path()
	} else {
		hostID = req.resultHostID()
		relPath, err = (scratch.ResultOutput{HostID: hostID, Extension: ext}).Path()
	}
	if err != nil {
		return View{}, false, err
	}
	completeInt := 0
	if req.Complete {
		completeInt = 1
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_output_views (
			host_id, session_id, project_id, occurrence_key, tool_name, tool_call_id,
			rel_path, blob_rel_path, blob_sha256, representation, complete,
			retained_bytes, original_bytes, origin, materialized, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		hostID, req.SessionID, req.ProjectID, req.OccurrenceKey, req.ToolName, req.ToolCallID,
		relPath, req.BlobRelPath, req.BlobSHA256, req.Representation, completeInt,
		req.RetainedBytes, req.OriginalBytes, req.Origin, now,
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
	}, true, nil
}

// RecoverPending replays unmaterialized session output views after restart.
func (m *Manager) RecoverPending(ctx context.Context, outputDir func(context.Context, string) (string, error)) error {
	if m == nil || m.database == nil || outputDir == nil {
		return nil
	}
	after := ""
	for {
		views, err := m.listPendingBatch(ctx, after, recoveryBatchSize)
		if err != nil {
			return err
		}
		for _, view := range views {
			after = view.HostID
			dir, dirErr := outputDir(ctx, view.SessionID)
			if dirErr != nil || strings.TrimSpace(dir) == "" {
				slog.WarnContext(ctx, "session output view recovery skipped unavailable session", "host_id", view.HostID, "session_id", view.SessionID, "error", dirErr)
				continue
			}
			unlock := m.lockView(view.SessionID, view.RelPath)
			if view.Origin == "reach" {
				// Recovery must use the latest authorized generation under the path lock.
				latest, found, lookupErr := m.lookupByRelPath(ctx, view.SessionID, view.RelPath)
				if lookupErr != nil {
					unlock()
					return lookupErr
				}
				if !found {
					unlock()
					continue
				}
				view = latest
				if err := m.checkReachLocked(ctx, view, dir); err != nil {
					unlock()
					if errors.Is(err, ErrOutputViewUnavailable) {
						continue
					}
					return err
				}
			}
			matErr := m.materializeViewLocked(ctx, view, dir)
			if matErr == nil {
				res, updErr := m.database.ExecContext(ctx, `UPDATE session_output_views SET materialized = 1 WHERE host_id = ? AND session_id = ?`, view.HostID, view.SessionID)
				if updErr != nil {
					unlock()
					return updErr
				}
				if affected, affErr := res.RowsAffected(); affErr != nil {
					unlock()
					return affErr
				} else if affected != 1 {
					m.deleteCachedStat(view.SessionID, view.RelPath)
					_ = m.removeDerivedFiles(view, dir)
				}
			}
			unlock()
			if matErr != nil {
				slog.WarnContext(ctx, "session output view remains unmaterialized", "host_id", view.HostID, "session_id", view.SessionID, "error", matErr)
				continue
			}
		}
		if len(views) < recoveryBatchSize {
			return nil
		}
	}
}

// EvictView removes one view's durable binding and derived file on disk.
func (m *Manager) EvictView(ctx context.Context, sessionID, hostID, outputDir string) error {
	if m == nil || m.database == nil {
		return nil
	}
	var relPath string
	err := m.database.QueryRowContext(ctx, `SELECT rel_path FROM session_output_views WHERE host_id = ? AND session_id = ?`, hostID, sessionID).Scan(&relPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock := m.lockView(sessionID, relPath)
	defer unlock()
	if _, reach := scratch.ParseReachOutputRel(relPath); reach && outputDir != "" {
		return m.withdrawReachLocked(ctx, View{HostID: hostID, SessionID: sessionID, RelPath: relPath}, outputDir)
	}
	if _, err := m.database.ExecContext(ctx, `DELETE FROM session_output_views WHERE host_id = ? AND session_id = ?`, hostID, sessionID); err != nil {
		return err
	}
	m.deleteCachedStat(sessionID, relPath)
	if strings.TrimSpace(outputDir) != "" {
		return m.removeDerivedFiles(View{HostID: hostID, RelPath: relPath}, outputDir)
	}
	return nil
}

// ForgetSession drops cached stat entries for a deleted session.
func (m *Manager) ForgetSession(sessionID string) {
	if m == nil {
		return
	}
	m.verified.ForgetSession(sessionID)
}

func (m *Manager) listPendingBatch(ctx context.Context, after string, limit int) ([]View, error) {
	rows, err := m.database.QueryContext(ctx, `
		SELECT host_id, session_id, project_id, occurrence_key, rel_path, blob_rel_path,
		       blob_sha256, representation, complete, retained_bytes, original_bytes, origin
		FROM session_output_views
		WHERE materialized = 0 AND host_id > ?
		ORDER BY host_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanViews(rows)
}

func lookupByOccurrenceTx(ctx context.Context, tx *sql.Tx, sessionID, occurrenceKey string) (View, bool, error) {
	var v View
	var complete int
	err := tx.QueryRowContext(ctx, `
		SELECT host_id, session_id, project_id, occurrence_key, rel_path, blob_rel_path,
		       blob_sha256, representation, complete, retained_bytes, original_bytes, origin
		FROM session_output_views
		WHERE session_id = ? AND occurrence_key = ?`, sessionID, occurrenceKey).Scan(
		&v.HostID, &v.SessionID, &v.ProjectID, &v.OccurrenceKey, &v.RelPath, &v.BlobRelPath,
		&v.BlobSHA256, &v.Representation, &complete, &v.RetainedBytes, &v.OriginalBytes, &v.Origin,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return View{}, false, nil
	}
	if err != nil {
		return View{}, false, err
	}
	v.Complete = complete != 0
	v.OutputPath = "@output/" + v.RelPath
	return v, true, nil
}

func scanViews(rows *sql.Rows) ([]View, error) {
	var out []View
	for rows.Next() {
		var v View
		var complete int
		if err := rows.Scan(
			&v.HostID, &v.SessionID, &v.ProjectID, &v.OccurrenceKey, &v.RelPath, &v.BlobRelPath,
			&v.BlobSHA256, &v.Representation, &complete, &v.RetainedBytes, &v.OriginalBytes, &v.Origin,
		); err != nil {
			return nil, err
		}
		v.Complete = complete != 0
		v.OutputPath = "@output/" + v.RelPath
		out = append(out, v)
	}
	return out, rows.Err()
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
