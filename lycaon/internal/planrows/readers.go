package planrows

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Source reads the plan that both the readers and update_progress show.
type Source interface {
	Plan(ctx context.Context, sessionID string) (progress.Snapshot, []progress.Check, error)
}

type planState struct {
	snapshot progress.Snapshot
	checks   []progress.Check
}

// statementPlan gives one statement the same plan in both relations.
type statementPlan struct {
	Source

	sessionID string

	mu    sync.Mutex
	scope *recordrelations.StatementScope
	seen  planState
}

// read returns the statement's plan, taken when its first relation is read. A
// read outside a statement takes its own.
func (s *statementPlan) read(ctx context.Context) (planState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope := recordrelations.StatementScopeFrom(ctx)
	if scope != nil && s.scope == scope {
		return s.seen, nil
	}
	snapshot, checks, err := s.Plan(ctx, s.sessionID)
	if err != nil {
		return planState{}, err
	}
	s.scope, s.seen = scope, planState{snapshot, checks}
	return s.seen, nil
}

// Bind adds the readers of one session's plan. content says what its checks are
// about now.
func Bind(target *recordrelations.Readers, source Source, sessionID string, content progress.ContentNow) {
	plan := &statementPlan{Source: source, sessionID: sessionID}
	target.Plan = func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.PlanRow, []recordrelations.Incomplete, error) {
		state, err := plan.read(ctx)
		if err != nil {
			return nil, nil, err
		}
		out := make([]recordrelations.PlanRow, len(state.snapshot.Rows))
		for i, item := range state.snapshot.Rows {
			id, err := itemNumber(item.ID)
			if err != nil {
				return nil, nil, err
			}
			at := int64(i + 1)
			out[i] = recordrelations.PlanRow{Id: id, Label: item.Label, State: item.State, Position: &at}
		}
		return out, nil, nil
	}
	target.PlanChecks = func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.PlanChecksRow, []recordrelations.Incomplete, error) {
		state, err := plan.read(ctx)
		if err != nil {
			return nil, nil, err
		}
		out := make([]recordrelations.PlanChecksRow, len(state.checks))
		for i, check := range state.checks {
			same, err := check.Record.SameContent(ctx, content)
			if err != nil {
				return nil, nil, err
			}
			if out[i], err = checkRow(check, same); err != nil {
				return nil, nil, err
			}
		}
		return out, nil, nil
	}
	// An acknowledgement is read back from tasks.accounted.
	target.ResultAcknowledgements = func(context.Context, recordrelations.Request) ([]recordrelations.ResultAcknowledgementsRow, []recordrelations.Incomplete, error) {
		return nil, nil, nil
	}
}

func itemNumber(id string) (int64, error) {
	n, err := progress.ItemNumber(id)
	return int64(n), err //nolint:gosec // G115 — the store counts in int64.
}

func checkRow(check progress.Check, same *bool) (recordrelations.PlanChecksRow, error) {
	item, err := itemNumber(check.ItemID)
	if err != nil {
		return recordrelations.PlanChecksRow{}, err
	}
	record := check.Record
	artifact, predicate := record.Objective.Artifact, record.Objective.Predicate
	return recordrelations.PlanChecksRow{
		Id: int64(record.CheckID), PlanId: item, //nolint:gosec // G115 — the store counts in int64.
		Kind: string(predicate.Kind), ArtifactKind: string(artifact.Kind),
		ArtifactIdentity: artifact.Identity, ArtifactVersion: artifact.Version,
		Selector: optional(predicate.Selector), Checker: optional(predicate.Checker),
		ActionSelector: optional(predicate.ActionSelector), Expected: optional(predicate.Expected),
		Minimum: optional(int64(predicate.Minimum)), Maximum: optional(int64(predicate.Maximum)),
		SupersededBy: optional(int64(check.SupersededBy)), //nolint:gosec // G115 — the store counts in int64.
		Decision:     record.Decision.Status, Reason: optional(record.Decision.Reason),
		ReceiptId: optional(record.Decision.ReceiptID), SameContent: flag(same),
	}, nil
}

func flag(b *bool) *int64 {
	if b == nil {
		return nil
	}
	if *b {
		return new(int64(1))
	}
	return new(int64(0))
}

// optional is NULL for a value that was not given.
func optional[T comparable](v T) *T {
	var none T
	if v == none {
		return nil
	}
	return &v
}
