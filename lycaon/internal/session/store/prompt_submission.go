package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrPromptSubmissionClaimLost means the conditional finish did not own the row.
var ErrPromptSubmissionClaimLost = errors.New("prompt submission claim lost")

var ErrPromptSubmissionNotFound = errors.New("prompt submission not found")

// ErrPromptSubmissionAuthorship rejects a user prompt without a sender or a
// host turn with one.
var ErrPromptSubmissionAuthorship = errors.New("prompt submission authorship does not match its origin")

// ErrPromptAttachmentRetained reports an active history reference.
var ErrPromptAttachmentRetained = errors.New("prompt attachment is retained")

// AllPromptSubmissionStatuses returns every PromptSubmissionStatus.
func AllPromptSubmissionStatuses() []PromptSubmissionStatus {
	return AllPromptSubmissionStatusValues()
}

// Terminal reports whether no further receipt transition is valid.
func (s PromptSubmissionStatus) Terminal() bool {
	return s.IsTerminal()
}

// PromptSubmissionOrigin determines recovery behavior for an admitted turn.
type PromptSubmissionOrigin string

const (
	// PromptSubmissionOriginUser is a turn admitted by the HTTP prompt path.
	PromptSubmissionOriginUser PromptSubmissionOrigin = "user"
	// PromptSubmissionOriginLoopWake is a coordinator loop wake.
	PromptSubmissionOriginLoopWake PromptSubmissionOrigin = "loop_wake"
	// PromptSubmissionOriginWorkerCloseout is a worker survey closeout or trim kick.
	PromptSubmissionOriginWorkerCloseout PromptSubmissionOrigin = "worker_closeout"
	// PromptSubmissionOriginGroundingRetry is a citation grounding retry kick.
	PromptSubmissionOriginGroundingRetry PromptSubmissionOrigin = "grounding_retry"
)

// HostInitiated reports whether the host asked for this turn rather than a client.
func (o PromptSubmissionOrigin) HostInitiated() bool {
	switch o {
	case PromptSubmissionOriginLoopWake, PromptSubmissionOriginWorkerCloseout, PromptSubmissionOriginGroundingRetry:
		return true
	default:
		return false
	}
}

// Valid reports whether the origin is one the store's CHECK constraint accepts.
func (o PromptSubmissionOrigin) Valid() bool {
	switch o {
	case PromptSubmissionOriginUser, PromptSubmissionOriginLoopWake,
		PromptSubmissionOriginWorkerCloseout, PromptSubmissionOriginGroundingRetry:
		return true
	}
	return false
}

// PromptSubmission is the receipt written before asynchronous prompt work begins.
type PromptSubmission struct {
	Admission         *SubmissionAdmission `json:"-"`
	Mode              *api.SessionMode
	ID                string
	SessionID         string
	AdmissionSeq      int64
	ProjectID         string
	InputDigest       string
	InputJSON         string
	Origin            PromptSubmissionOrigin
	Status            PromptSubmissionStatus
	ClaimToken        string
	ResultJSON        string
	Error             string
	CreatedAt         time.Time
	StartedAt         *time.Time
	CompletedAt       *time.Time
	AttachmentBlobIDs []string
	ErrorCode         string
	// SubmittedBy is the person who sent a user prompt; empty for host turns.
	SubmittedBy string
}

// validateAuthorship requires a sender on user prompts and none on host turns.
func (p PromptSubmission) validateAuthorship() error {
	if p.Mode != nil && p.Origin != PromptSubmissionOriginUser {
		return ErrInvalidSessionMode
	}
	if !p.Origin.Valid() {
		return fmt.Errorf("invalid prompt submission origin %q", p.Origin)
	}
	if (p.Origin == PromptSubmissionOriginUser) != (p.SubmittedBy != "") {
		return fmt.Errorf("prompt submission origin %q with submitter %q: %w", p.Origin, p.SubmittedBy, ErrPromptSubmissionAuthorship)
	}
	return nil
}

// replays reports whether in is the same admission as the stored receipt.
func (p PromptSubmission) replays(in PromptSubmission) bool {
	return p.SessionID == in.SessionID && p.ProjectID == in.ProjectID &&
		p.InputDigest == in.InputDigest && p.Origin == in.Origin && p.SubmittedBy == in.SubmittedBy
}

// PromptSubmissionInputUpdate replaces one queued receipt input.
type PromptSubmissionInputUpdate struct {
	ID        string
	InputJSON string
}

// PromptSubmissionFailure is the terminal error recorded for a submission.
// Code preserves the classification the raised error carried.
type PromptSubmissionFailure struct {
	Message string
	Code    string
}

// PromptSubmissionFailureFromError builds the persisted failure record for a
// prompt submission error, preserving any structured notice code.
func PromptSubmissionFailureFromError(err error) PromptSubmissionFailure {
	if err == nil {
		return PromptSubmissionFailure{}
	}
	failure := PromptSubmissionFailure{Message: err.Error()}
	if descriptors.Classify(err) != descriptors.NoLimit {
		failure.Code = string(api.NoticeCodePromptFileLimit)
	} else if code, ok := noticeerr.CodeOf(err); ok {
		failure.Code = string(code)
	}
	return failure
}

// PromptAttachmentRetention is one durable blob-retention claim.
type PromptAttachmentRetention struct {
	ProjectID   string
	OperationID string
	BlobID      string
}

// PromptSubmissionConflictError reports conflicting operation input.
type PromptSubmissionConflictError struct {
	ID string
}

func (e *PromptSubmissionConflictError) Error() string {
	return "prompt submission " + e.ID + " was already used for different input"
}

func normalizedBlobIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (s *sqlCore) promptSubmissionFromRow(ctx context.Context, row db.GetPromptSubmissionRow) (*PromptSubmission, error) {
	return s.promptSubmissionFromValues(
		ctx,
		row.ID, row.SessionID, row.AdmissionSeq, row.ProjectID, row.InputDigest, row.InputJson, row.Status,
		row.ClaimToken, row.ResultJson, PromptSubmissionFailure{Message: row.Error, Code: row.ErrorCode},
		row.CreatedAt, row.StartedAt, row.CompletedAt, row.Origin, row.SubmittedBy,
	)
}

func (s *sqlCore) promptSubmissionFromValues(
	ctx context.Context,
	id, sessionID string,
	admissionSeq int64,
	projectID, inputDigest, inputJSON, status, claimToken, resultJSON string,
	failure PromptSubmissionFailure,
	createdAt string,
	startedAt, completedAt sql.NullString,
	origin, submittedBy string,
) (*PromptSubmission, error) {
	opened, err := s.openJournal(ctx, "submission", id, projectID, sessionID, inputJSON)
	if err != nil {
		return nil, err
	}
	out := PromptSubmission{
		ID: id, SessionID: sessionID, AdmissionSeq: admissionSeq, ProjectID: projectID,
		InputDigest: inputDigest, InputJSON: opened, SubmittedBy: submittedBy,
		Origin: PromptSubmissionOrigin(origin), Status: PromptSubmissionStatus(status),
		ClaimToken: claimToken, ResultJSON: resultJSON,
		Error: failure.Message, ErrorCode: failure.Code,
	}
	out.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return nil, fmt.Errorf("parse prompt submission created_at: %w", err)
	}
	if startedAt.Valid {
		value, parseErr := time.Parse(time.RFC3339Nano, startedAt.String)
		if parseErr != nil {
			return nil, fmt.Errorf("parse prompt submission started_at: %w", parseErr)
		}
		out.StartedAt = &value
	}
	if completedAt.Valid {
		value, parseErr := time.Parse(time.RFC3339Nano, completedAt.String)
		if parseErr != nil {
			return nil, fmt.Errorf("parse prompt submission completed_at: %w", parseErr)
		}
		out.CompletedAt = &value
	}
	return &out, nil
}

// SubmissionAdmission binds the initiating operation to a new prompt receipt.
// Hooks are transient and never persisted in the submission journal.
type SubmissionAdmission struct {
	Eligible     func(context.Context) bool
	BeforeCommit func(context.Context, *sql.Tx) error
	AfterCommit  func() error
}
