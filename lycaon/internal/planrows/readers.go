package planrows

import (
	"context"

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

type planKey struct{ session string }

// read gives one statement the same plan in both relations.
func read(ctx context.Context, source Source, sessionID string) (planState, error) {
	state, _, err := recordrelations.Shared(ctx, planKey{sessionID}, func(ctx context.Context) (planState, func(), error) {
		snapshot, checks, err := source.Plan(ctx, sessionID)
		return planState{snapshot, checks}, func() {}, err
	})
	return state, err
}

// Bind adds the readers of one session's plan. content says what its checks are
// about now.
func Bind(target *recordrelations.Readers, source Source, sessionID string, content progress.ContentNow) {
	target.Plan = recordrelations.CompleteReader(func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.PlanRow, error) {
		state, err := read(ctx, source, sessionID)
		if err != nil {
			return nil, err
		}
		out := make([]recordrelations.PlanRow, len(state.snapshot.Rows))
		for i, item := range state.snapshot.Rows {
			id, err := itemNumber(item.ID)
			if err != nil {
				return nil, err
			}
			at := int64(i + 1)
			out[i] = recordrelations.PlanRow{Id: id, Label: item.Label, State: item.State, Position: &at}
		}
		return out, nil
	})
	target.PlanChecks = recordrelations.CompleteReader(func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.PlanChecksRow, error) {
		state, err := read(ctx, source, sessionID)
		if err != nil {
			return nil, err
		}
		out := make([]recordrelations.PlanChecksRow, len(state.checks))
		for i, check := range state.checks {
			same, err := check.Record.SameContent(ctx, content)
			if err != nil {
				return nil, err
			}
			if out[i], err = checkRow(check, same); err != nil {
				return nil, err
			}
		}
		return out, nil
	})
	// An acknowledgement is read back from tasks.accounted.
	target.ResultAcknowledgements = recordrelations.CompleteReader(func(context.Context, recordrelations.Request) ([]recordrelations.ResultAcknowledgementsRow, error) {
		return nil, nil
	})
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
		Decision:     string(record.Decision.Status), Reason: optional(record.Decision.Reason),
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
