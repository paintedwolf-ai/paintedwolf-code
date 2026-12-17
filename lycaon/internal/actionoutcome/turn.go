package actionoutcome

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

var ErrNoRequest = errors.New("turn has no open request")

type TurnRecord struct {
	Refusal         api.WakeReason                       `json:"refusal,omitempty"`
	LeaseID         string                               `json:"lease_id,omitempty"`
	TurnID          string                               `json:"turn_id"`
	SessionID       string                               `json:"session_id"`
	AdmittedAt      time.Time                            `json:"admitted_at"`
	DispatchedAt    time.Time                            `json:"dispatched_at,omitzero"`
	SettledAt       time.Time                            `json:"settled_at,omitzero"`
	Outcome         api.TurnOutcomeKind                  `json:"outcome,omitempty"`
	OutputTruncated *promptresult.OutputTruncatedOutcome `json:"output_truncated,omitempty"`
	CloseoutBlocked *promptresult.CloseoutBlocked        `json:"closeout_blocked,omitempty"`
	Detail          promptresult.Outcome                 `json:"detail,omitempty"`
	FailureCode     api.NoticeCode                       `json:"failure_code,omitempty"`
	CanceledBy      api.TurnCancellationSource           `json:"canceled_by,omitempty"`
}

type turnContextKey struct{}
type Turn struct {
	fromWake      bool
	recoverNotice func()
	handoff       *Handoff
	id            string
	leaseID       string
	history       *History[TurnRecord]
}

// ID returns the turn identifier, or empty when t is nil.
func (t *Turn) ID() string {
	if t == nil {
		return ""
	}
	return t.id
}

// LeaseID returns the wait lease this turn was admitted to resume, or empty.
func (t *Turn) LeaseID() string {
	if t == nil {
		return ""
	}
	return t.leaseID
}

func BeginTurn(ctx context.Context, history *History[TurnRecord], sessionID, turnID string) (context.Context, *Turn) {
	lease, _ := ctx.Value(leaseKey{}).(leaseWitness)
	history.Open(turnID, TurnRecord{LeaseID: lease.id, TurnID: turnID, SessionID: sessionID, AdmittedAt: time.Now().UTC()})
	var path *Path
	ticket, _ := ctx.Value(ticketKey{}).(*Ticket)
	if ticket != nil {
		ticket.Record(api.WakeStateDelivered, "", turnID, "")
		path = ticket.path
		ctx = WithTicket(ctx, nil)
	}
	handoff := lease.delivery
	if handoff == nil {
		handoff = &Handoff{}
	}
	handoff.Follow(path)
	// The turn owns the lease from here; work started inside it does not inherit it.
	ctx = context.WithValue(ctx, leaseKey{}, leaseWitness{})
	t := &Turn{fromWake: ticket != nil && !ticket.requestSupplied, handoff: handoff, id: turnID, leaseID: lease.id, history: history}
	return context.WithValue(ctx, turnContextKey{}, t), t
}

func RequiresWakeRequest(ctx context.Context) bool {
	t := CurrentTurn(ctx)
	return t != nil && t.fromWake
}

func (t *Turn) RecoverNotice(notices *Notices, id string) {
	if id != "" {
		t.recoverNotice = func() { notices.Recover(id) }
	}
}

func Dispatch(ctx context.Context) {
	t, _ := ctx.Value(turnContextKey{}).(*Turn)
	if t == nil {
		return
	}
	t.history.Change(t.id, func(r TurnRecord) (TurnRecord, bool) {
		if r.DispatchedAt.IsZero() {
			r.DispatchedAt = time.Now().UTC()
		}
		return r, false
	})
	if t.recoverNotice != nil {
		t.recoverNotice()
	}
	t.handoff.Resolve(Result{State: api.ContinuationStateContinued, TurnID: t.id})
}

func (t *Turn) Finish(result *promptresult.Result, err error, canceledBy api.TurnCancellationSource) {
	var handoff Result
	t.history.Change(t.id, func(r TurnRecord) (TurnRecord, bool) {
		r.SettledAt = time.Now().UTC()
		r.Outcome = api.TurnOutcomeKindCompleted
		if result != nil {
			r.Detail = result.Outcome
			r.OutputTruncated = result.OutputTruncated
			r.CloseoutBlocked = result.CloseoutBlocked
		}
		switch {
		case canceledBy != "":
			r.Outcome = api.TurnOutcomeKindCanceled
			r.CanceledBy = canceledBy
		case r.DispatchedAt.IsZero() && errors.Is(err, ErrNoRequest):
			r.Outcome = api.TurnOutcomeKindRefused
			r.Refusal = api.WakeReasonNoRequest
		case err != nil:
			r.Outcome = api.TurnOutcomeKindFailed
			r.FailureCode = PromptFailureCode(err)
		}
		if r.DispatchedAt.IsZero() {
			result := WakeResult(api.WakeReasonTurnSettled)
			if r.Outcome == api.TurnOutcomeKindRefused {
				result = WakeResult(r.Refusal)
			}
			if r.Outcome == api.TurnOutcomeKindFailed {
				result = Result{State: api.ContinuationStateFailed, FailureCode: string(r.FailureCode)}
			}
			if r.Outcome == api.TurnOutcomeKindCanceled {
				switch canceledBy {
				case api.TurnCancellationSourceHost:
					result = WakeResult(api.WakeReasonTurnSettled)
				case api.TurnCancellationSourceUser:
					result = WakeResult(api.WakeReasonUserStopped)
				case api.TurnCancellationSourceShutdown:
					result = WakeResult(api.WakeReasonSessionClosed)
				}
			}
			result.TurnID = r.TurnID
			handoff = result
		}
		return r, true
	})
	if handoff.State != "" {
		t.handoff.Resolve(handoff)
	}
}

func PromptFailureCode(err error) api.NoticeCode {
	if code, ok := noticeerr.CodeOf(err); ok && code == api.NoticeCodeTurnSettlementPending {
		return code
	}
	if descriptors.Classify(err) != descriptors.NoLimit {
		return api.NoticeCodePromptFileLimit
	}
	if code, ok := noticeerr.CodeOf(err); ok {
		return code
	}
	if httpclient.Unreachable(err) {
		return api.NoticeCodeProviderUnreachable
	}
	return api.NoticeCodePromptFailed
}
