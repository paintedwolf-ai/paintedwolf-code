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

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// CompletionCueState persists per-intent cue delivery bits for a session.
type CompletionCueState struct {
	IntentID           string
	OutcomeDelivered   bool
	FinalItemDelivered bool
}

// CompletionCueRepository persists coordinator completion-cue delivery state.
type CompletionCueRepository interface {
	GetCompletionCueState(ctx context.Context, sessionID string) (CompletionCueState, error)
	SaveCompletionCueState(ctx context.Context, sessionID string, state CompletionCueState) error
}

type sqlCompletionCues struct{ core *sqlCore }

func (c *sqlCompletionCues) GetCompletionCueState(ctx context.Context, sessionID string) (CompletionCueState, error) {
	if err := ctx.Err(); err != nil {
		return CompletionCueState{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return CompletionCueState{}, nil
	}
	row, err := c.core.queries.GetCoordinatorCompletionCue(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CompletionCueState{}, nil
		}
		return CompletionCueState{}, err
	}
	return CompletionCueState{
		IntentID:           row.IntentID,
		OutcomeDelivered:   row.OutcomeDelivered != 0,
		FinalItemDelivered: row.FinalItemDelivered != 0,
	}, nil
}

func (c *sqlCompletionCues) SaveCompletionCueState(ctx context.Context, sessionID string, state CompletionCueState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	var outcome, finalItem int64
	if state.OutcomeDelivered {
		outcome = 1
	}
	if state.FinalItemDelivered {
		finalItem = 1
	}
	return c.core.queries.UpsertCoordinatorCompletionCue(ctx, db.UpsertCoordinatorCompletionCueParams{
		SessionID:          sessionID,
		IntentID:           strings.TrimSpace(state.IntentID),
		OutcomeDelivered:   outcome,
		FinalItemDelivered: finalItem,
	})
}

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

func midTurnNoteRepairFromRow(row db.MidTurnNoteRepairs) *MidTurnNoteRepair {
	createdAt, _ := time.Parse(time.RFC3339Nano, row.CreatedAt)
	updatedAt, _ := time.Parse(time.RFC3339Nano, row.UpdatedAt)
	return &MidTurnNoteRepair{
		SessionID:              row.SessionID,
		CarrierID:              row.CarrierID,
		DraftRevision:          int(row.DraftRevision),
		IntentID:               row.IntentID,
		Token:                  row.Token,
		SurfaceID:              row.SurfaceID,
		ScreenedDraftRef:       row.ScreenedDraftRef,
		ScreenedDraftText:      row.ScreenedDraftText,
		EvidenceBoundaryJSON:   row.EvidenceBoundaryJson,
		Status:                 MidTurnNoteRepairStatus(row.Status),
		PublishedNoteID:        row.PublishedNoteID,
		PublishedContentSHA256: row.PublishedContentSha256,
		AcceptedBodySHA256:     row.AcceptedBodySha256,
		CreatedAt:              createdAt,
		UpdatedAt:              updatedAt,
	}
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

	qtx := r.core.queries.WithTx(tx)
	if err := qtx.RetirePendingMidTurnNoteRepair(ctx, db.RetirePendingMidTurnNoteRepairParams{
		UpdatedAt: nowStr,
		SessionID: repair.SessionID,
	}); err != nil {
		return MidTurnNoteRepair{}, fmt.Errorf("retire prior pending mid-turn note repair: %w", err)
	}

	if repair.DraftRevision <= 0 {
		nextRev, err := qtx.NextMidTurnNoteRepairDraftRevision(ctx, db.NextMidTurnNoteRepairDraftRevisionParams{
			SessionID: repair.SessionID,
			CarrierID: repair.CarrierID,
		})
		if err != nil {
			return MidTurnNoteRepair{}, fmt.Errorf("next mid-turn note repair revision: %w", err)
		}
		repair.DraftRevision = int(nextRev)
	}

	if err := qtx.InsertPendingMidTurnNoteRepair(ctx, db.InsertPendingMidTurnNoteRepairParams{
		SessionID:            repair.SessionID,
		CarrierID:            repair.CarrierID,
		DraftRevision:        int64(repair.DraftRevision),
		IntentID:             repair.IntentID,
		Token:                repair.Token,
		SurfaceID:            repair.SurfaceID,
		ScreenedDraftRef:     repair.ScreenedDraftRef,
		ScreenedDraftText:    repair.ScreenedDraftText,
		EvidenceBoundaryJson: repair.EvidenceBoundaryJSON,
		CreatedAt:            nowStr,
		UpdatedAt:            nowStr,
	}); err != nil {
		return MidTurnNoteRepair{}, fmt.Errorf("insert mid-turn note repair: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return MidTurnNoteRepair{}, err
	}
	return repair, nil
}

func (r *sqlMidTurnNoteRepairs) GetPendingMidTurnNoteRepair(ctx context.Context, sessionID string) (*MidTurnNoteRepair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	row, err := r.core.queries.GetPendingMidTurnNoteRepair(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return midTurnNoteRepairFromRow(row), nil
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
	row, err := r.core.queries.GetMidTurnNoteRepairByToken(ctx, db.GetMidTurnNoteRepairByTokenParams{
		SessionID: sessionID,
		Token:     token,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return midTurnNoteRepairFromRow(row), nil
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
	return r.core.queries.RetirePendingMidTurnNoteRepair(ctx, db.RetirePendingMidTurnNoteRepairParams{
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		SessionID: sessionID,
	})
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
		return r.core.queries.ExhaustPendingMidTurnNoteRepairByToken(ctx, db.ExhaustPendingMidTurnNoteRepairByTokenParams{
			UpdatedAt: nowStr,
			SessionID: sessionID,
			Token:     token,
		})
	}
	return r.core.queries.ExhaustPendingMidTurnNoteRepairForSession(ctx, db.ExhaustPendingMidTurnNoteRepairForSessionParams{
		UpdatedAt: nowStr,
		SessionID: sessionID,
	})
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
		qtx := r.core.queries.WithTx(tx)
		affected, err := qtx.PublishMidTurnNoteRepair(ctx, db.PublishMidTurnNoteRepairParams{
			PublishedNoteID:        note.ID,
			PublishedContentSha256: strings.TrimSpace(contentSHA256),
			AcceptedBodySha256:     strings.TrimSpace(acceptedBodySHA256),
			UpdatedAt:              nowStr,
			SessionID:              sessionID,
			Token:                  token,
			IntentID:               intentID,
		})
		if err != nil {
			return nil, fmt.Errorf("mark mid-turn note repair published: %w", err)
		}
		if affected == 0 {
			return nil, ErrMidTurnNoteRepairNotPending
		}
		return []api.Message{note}, nil
	})
}
