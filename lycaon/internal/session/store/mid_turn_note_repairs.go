package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// MidTurnNoteRepairStatus is the durable lifecycle state of a repair target.
type MidTurnNoteRepairStatus string

const (
	MidTurnNoteRepairPending   MidTurnNoteRepairStatus = "pending"
	MidTurnNoteRepairPublished MidTurnNoteRepairStatus = "published"
	MidTurnNoteRepairExhausted MidTurnNoteRepairStatus = "exhausted"
	MidTurnNoteRepairRetired   MidTurnNoteRepairStatus = "retired"
)

// ErrMidTurnNoteRepairNotPending reports that a repair target was no longer
// pending when atomic publication attempted to transition it.
var ErrMidTurnNoteRepairNotPending = errors.New("mid-turn note repair target is not pending")

// MidTurnNoteRepair records one withheld mid-turn draft eligible for
// citation-only text repair.
type MidTurnNoteRepair struct {
	SessionID              string
	CarrierID              string
	DraftRevision          int
	IntentID               string
	Token                  string
	SurfaceID              string
	ScreenedDraftRef       string
	ScreenedDraftText      string
	EvidenceBoundaryJSON   string
	Status                 MidTurnNoteRepairStatus
	PublishedNoteID        string
	PublishedContentSHA256 string
	AcceptedBodySHA256     string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// MidTurnNoteRepairRepository persists and atomically settles mid-turn note
// repair targets.
type MidTurnNoteRepairRepository interface {
	CreatePendingMidTurnNoteRepair(ctx context.Context, repair MidTurnNoteRepair) (MidTurnNoteRepair, error)
	GetPendingMidTurnNoteRepair(ctx context.Context, sessionID string) (*MidTurnNoteRepair, error)
	GetMidTurnNoteRepairByToken(ctx context.Context, sessionID, token string) (*MidTurnNoteRepair, error)
	RetirePendingMidTurnNoteRepair(ctx context.Context, sessionID string) error
	ExhaustPendingMidTurnNoteRepair(ctx context.Context, sessionID, token string) error
	PublishMidTurnNoteRepairTx(ctx context.Context, sessionID, token, intentID string, note api.Message, contentSHA256, acceptedBodySHA256 string) error
}

type sqlMidTurnNoteRepairs struct {
	core       *sqlCore
	transcript *sqlTranscript
}

func generateMidTurnRepairToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate mid-turn repair token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// CreatePendingMidTurnNoteRepair atomically retires any earlier pending target
// for the session and records the new pending repair target.
func (r *sqlMidTurnNoteRepairs) CreatePendingMidTurnNoteRepair(ctx context.Context, repair MidTurnNoteRepair) (MidTurnNoteRepair, error) {
	if err := ctx.Err(); err != nil {
		return MidTurnNoteRepair{}, err
	}
	repair.SessionID = strings.TrimSpace(repair.SessionID)
	repair.CarrierID = strings.TrimSpace(repair.CarrierID)
	repair.IntentID = strings.TrimSpace(repair.IntentID)
	repair.SurfaceID = strings.TrimSpace(repair.SurfaceID)
	repair.ScreenedDraftRef = strings.TrimSpace(repair.ScreenedDraftRef)
	if repair.SessionID == "" || repair.CarrierID == "" {
		return MidTurnNoteRepair{}, fmt.Errorf("session_id and carrier_id are required")
	}
	if strings.TrimSpace(repair.Token) == "" {
		tok, err := generateMidTurnRepairToken()
		if err != nil {
			return MidTurnNoteRepair{}, err
		}
		repair.Token = tok
	} else {
		repair.Token = strings.TrimSpace(repair.Token)
	}
	if strings.TrimSpace(repair.EvidenceBoundaryJSON) == "" {
		repair.EvidenceBoundaryJSON = "{}"
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	repair.Status = MidTurnNoteRepairPending
	repair.CreatedAt = now
	repair.UpdatedAt = now

	unlock := r.core.lockMutation(repair.SessionID)
	defer unlock()

	tx, err := r.core.db.BeginTx(ctx, nil)
	if err != nil {
		return MidTurnNoteRepair{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
UPDATE mid_turn_note_repairs
SET status = 'retired', screened_draft_text = '', evidence_boundary_json = '{}', updated_at = ?
WHERE session_id = ? AND status = 'pending'`, nowStr, repair.SessionID); err != nil {
		return MidTurnNoteRepair{}, fmt.Errorf("retire prior pending mid-turn note repair: %w", err)
	}

	if repair.DraftRevision <= 0 {
		var nextRev int
		if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(MAX(draft_revision), 0) + 1
FROM mid_turn_note_repairs
WHERE session_id = ? AND carrier_id = ?`, repair.SessionID, repair.CarrierID).Scan(&nextRev); err != nil {
			return MidTurnNoteRepair{}, fmt.Errorf("next mid-turn note repair revision: %w", err)
		}
		repair.DraftRevision = nextRev
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO mid_turn_note_repairs (
	session_id, carrier_id, draft_revision, intent_id, token, surface_id,
	screened_draft_ref, screened_draft_text, evidence_boundary_json,
	status, published_note_id, published_content_sha256, accepted_body_sha256, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', '', '', '', ?, ?)`,
		repair.SessionID, repair.CarrierID, repair.DraftRevision, repair.IntentID,
		repair.Token, repair.SurfaceID, repair.ScreenedDraftRef, repair.ScreenedDraftText,
		repair.EvidenceBoundaryJSON, nowStr, nowStr,
	); err != nil {
		return MidTurnNoteRepair{}, fmt.Errorf("insert mid-turn note repair: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return MidTurnNoteRepair{}, err
	}
	return repair, nil
}

func scanMidTurnNoteRepair(row *sql.Row) (*MidTurnNoteRepair, error) {
	var rec MidTurnNoteRepair
	var status, createdAt, updatedAt string
	err := row.Scan(
		&rec.SessionID, &rec.CarrierID, &rec.DraftRevision, &rec.IntentID,
		&rec.Token, &rec.SurfaceID, &rec.ScreenedDraftRef, &rec.ScreenedDraftText,
		&rec.EvidenceBoundaryJSON, &status, &rec.PublishedNoteID,
		&rec.PublishedContentSHA256, &rec.AcceptedBodySHA256, &createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	rec.Status = MidTurnNoteRepairStatus(status)
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
	return &rec, nil
}

const selectMidTurnNoteRepairColumns = `
SELECT session_id, carrier_id, draft_revision, intent_id, token, surface_id,
       screened_draft_ref, screened_draft_text, evidence_boundary_json,
       status, published_note_id, published_content_sha256, accepted_body_sha256, created_at, updated_at
FROM mid_turn_note_repairs`

func (r *sqlMidTurnNoteRepairs) GetPendingMidTurnNoteRepair(ctx context.Context, sessionID string) (*MidTurnNoteRepair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	row := r.core.db.QueryRowContext(ctx, selectMidTurnNoteRepairColumns+`
WHERE session_id = ? AND status = 'pending'`, sessionID)
	return scanMidTurnNoteRepair(row)
}

func (r *sqlMidTurnNoteRepairs) GetMidTurnNoteRepairByToken(ctx context.Context, sessionID, token string) (*MidTurnNoteRepair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	token = strings.TrimSpace(token)
	if sessionID == "" || token == "" {
		return nil, nil
	}
	row := r.core.db.QueryRowContext(ctx, selectMidTurnNoteRepairColumns+`
WHERE session_id = ? AND token = ?`, sessionID, token)
	return scanMidTurnNoteRepair(row)
}

func (r *sqlMidTurnNoteRepairs) RetirePendingMidTurnNoteRepair(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	unlock := r.core.lockMutation(sessionID)
	defer unlock()
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := r.core.db.ExecContext(ctx, `
UPDATE mid_turn_note_repairs
SET status = 'retired', screened_draft_text = '', evidence_boundary_json = '{}', updated_at = ?
WHERE session_id = ? AND status = 'pending'`, nowStr, sessionID)
	return err
}

func (r *sqlMidTurnNoteRepairs) ExhaustPendingMidTurnNoteRepair(ctx context.Context, sessionID, token string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	token = strings.TrimSpace(token)
	if sessionID == "" {
		return nil
	}
	unlock := r.core.lockMutation(sessionID)
	defer unlock()
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if token != "" {
		_, err := r.core.db.ExecContext(ctx, `
UPDATE mid_turn_note_repairs
SET status = 'exhausted', screened_draft_text = '', evidence_boundary_json = '{}', updated_at = ?
WHERE session_id = ? AND token = ? AND status = 'pending'`, nowStr, sessionID, token)
		return err
	}
	_, err := r.core.db.ExecContext(ctx, `
UPDATE mid_turn_note_repairs
SET status = 'exhausted', screened_draft_text = '', evidence_boundary_json = '{}', updated_at = ?
WHERE session_id = ? AND status = 'pending'`, nowStr, sessionID)
	return err
}

// PublishMidTurnNoteRepairTx atomically verifies pending + intent eligibility,
// marks the repair target published (clearing obsolete draft/boundary payloads),
// and appends the repaired agent note in the same transaction.
func (r *sqlMidTurnNoteRepairs) PublishMidTurnNoteRepairTx(ctx context.Context, sessionID, token, intentID string, note api.Message, contentSHA256, acceptedBodySHA256 string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	token = strings.TrimSpace(token)
	intentID = strings.TrimSpace(intentID)
	if sessionID == "" || token == "" {
		return fmt.Errorf("session_id and token are required")
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	return r.transcript.AppendMessagesWith(ctx, sessionID, func(tx *sql.Tx) ([]api.Message, error) {
		res, err := tx.ExecContext(ctx, `
UPDATE mid_turn_note_repairs
SET status = 'published',
    published_note_id = ?,
    published_content_sha256 = ?,
    accepted_body_sha256 = ?,
    screened_draft_text = '',
    evidence_boundary_json = '{}',
    updated_at = ?
WHERE session_id = ? AND token = ? AND intent_id = ? AND status = 'pending'`,
			note.ID, strings.TrimSpace(contentSHA256), strings.TrimSpace(acceptedBodySHA256),
			nowStr, sessionID, token, intentID)
		if err != nil {
			return nil, fmt.Errorf("mark mid-turn note repair published: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected == 0 {
			return nil, ErrMidTurnNoteRepairNotPending
		}
		return []api.Message{note}, nil
	})
}
