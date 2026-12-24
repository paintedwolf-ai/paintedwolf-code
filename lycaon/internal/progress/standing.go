package progress

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// ContentNow returns the artifact as the reader finds it now. known is false
// when its content cannot be read. A file that is gone is known and has no
// version.
type ContentNow func(ctx context.Context, declared VerificationArtifact) (now VerificationArtifact, known bool, err error)

// SnapshotTx reads the session's plan as q sees it.
func SnapshotTx(ctx context.Context, q db.DBTX, sessionID string) (Snapshot, error) {
	return querySnapshot(ctx, q, normalizeKey(sessionID))
}

// VerificationID is the attempt's task.
func (a VerificationAttempt) VerificationID() string { return a.verificationID }

// Task is the attempt as a finished task.
func (a VerificationAttempt) Task() (questionledgers.TaskMapping, error) {
	return questionledgers.MapVerification(a.Decision.Status, !a.Observation.Executed && a.Observation.RefusalCode != "")
}

// SameContent reports whether what the attempt ran against has its content
// again. It is nil for an attempt that ran nothing on the content its check was
// declared for, and when the content now cannot be read.
func (a VerificationAttempt) SameContent(ctx context.Context, now ContentNow) (*bool, error) {
	if !a.Observation.Executed || a.Decision.Reason == otherContent {
		return nil, nil
	}
	return sameContent(ctx, now, a.Observation.Objective.Artifact)
}

// SameContent is that of the attempt that decided the check, and nil while no
// attempt has.
func (v *VerificationRecord) SameContent(ctx context.Context, now ContentNow) (*bool, error) {
	at := slices.IndexFunc(v.History, func(a VerificationAttempt) bool {
		return a.Decision == v.Decision && v.Decision.ReceiptID != ""
	})
	if at < 0 || !v.decided() {
		return nil, nil
	}
	return v.History[at].SameContent(ctx, now)
}

func (v *VerificationRecord) decided() bool {
	return v.Decision.Status == api.VerificationDecisionVerified || v.Decision.Status == api.VerificationDecisionFailed
}

func sameContent(ctx context.Context, now ContentNow, declared VerificationArtifact) (*bool, error) {
	if now == nil {
		return nil, errors.New("check content reader not configured")
	}
	current, known, err := now(ctx, declared)
	if err != nil || !known {
		return nil, err
	}
	same := current == declared
	return &same, nil
}

// StandingReason says why a plan, one of its items or a check is not met.
type StandingReason string

const (
	StandingCheckPending   StandingReason = "check_pending"
	StandingCheckFailed    StandingReason = "check_failed"
	StandingSourceChanged  StandingReason = "source_changed"
	StandingUnreadable     StandingReason = "unreadable"
	StandingNoCheck        StandingReason = "no_check"
	StandingNotApplicable  StandingReason = "not_applicable"
	StandingDoneUnverified StandingReason = "declared_done_unverified"
	StandingNoItems        StandingReason = "no_items"
)

// Standing is the host's judgment of a plan, an item or a check. Reason is empty
// when it is met.
type Standing struct {
	State  questionledgers.RequirementState
	Reason StandingReason
}

// CheckStanding judges a check by its decision and by whether that still
// describes the content the check is about.
func (v *VerificationRecord) CheckStanding(sameContent *bool) Standing {
	switch v.Decision.Status {
	case api.VerificationDecisionVerified:
		switch {
		case sameContent == nil:
			return Standing{questionledgers.ReqUnknown, StandingUnreadable}
		case !*sameContent:
			return Standing{questionledgers.ReqOpen, StandingSourceChanged}
		}
		return Standing{State: questionledgers.ReqMet}
	case api.VerificationDecisionFailed:
		return Standing{questionledgers.ReqBlocked, StandingCheckFailed}
	}
	return Standing{questionledgers.ReqOpen, StandingCheckPending}
}

// ItemStanding judges an item by its check, which is nil when it has none. What
// the agent declared never makes an item met.
func (r Row) ItemStanding(check *Standing) Standing {
	switch {
	case r.State == ProgressStateNA:
		return Standing{questionledgers.ReqVoid, StandingNotApplicable}
	case check == nil:
		return Standing{questionledgers.ReqUnknown, StandingNoCheck}
	case check.State == questionledgers.ReqMet:
		return *check
	case r.State == ProgressStateDone:
		return Standing{check.State, StandingDoneUnverified}
	case check.State == questionledgers.ReqOpen:
		return Standing{questionledgers.ReqOpen, StandingCheckPending}
	}
	return *check
}

// Counted reports whether the plan waits for the item.
func (r Row) Counted() bool { return r.State != ProgressStateNA && r.State != ProgressStateOptional }
