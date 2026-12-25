package queryengine

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// PreviewResult is the structured output of --preview.
type PreviewResult struct {
	Admitted          bool                     `json:"admitted"`
	Refusal           *sqlshape.Refusal        `json:"refusal,omitempty"`
	ReadRelations     []string                 `json:"read_relations,omitempty"`
	PositionStores    []StoreKey               `json:"position_stores,omitempty"`
	EffectiveRoute    string                   `json:"effective_route,omitempty"`
	Mode              sqlshape.Mode            `json:"mode,omitempty"`
	HoldsNow          *bool                    `json:"holds_now,omitempty"`
	RowCount          int                      `json:"row_count,omitempty"`
	KeyCount          int                      `json:"key_count,omitempty"`
	BacklogSize       int64                    `json:"backlog_size,omitempty"`
	DueAt             *time.Time               `json:"due_at,omitempty"`
	Complete          bool                     `json:"complete"`
	IncompleteReason  string                   `json:"incomplete_reason,omitempty"`
	FixedKinds        map[string][]string      `json:"fixed_kinds,omitempty"`
	KnownKeys         map[string]bool          `json:"known_keys,omitempty"`
	SinceOptions      []sqlshape.Since         `json:"since_options,omitempty"`
	RootID            string                   `json:"root_id,omitempty"`
	BaselineID        string                   `json:"baseline_id,omitempty"`
	IncludedResults   []string                 `json:"included_results,omitempty"`
	Inputs            []sqlshape.RevisionInput `json:"inputs,omitempty"`
	TransientCoalesce bool                     `json:"transient_coalesce,omitempty"`
	KeyStability      sqlshape.KeyStability    `json:"key_stability,omitempty"`
	DuplicateOf       string                   `json:"duplicate_of,omitempty"`
}

// Preview runs admission and one evaluation without registering state or
// earning credit.
func (e *Engine) Preview(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (PreviewResult, error) {
	if e.authority.evaluator == nil {
		return PreviewResult{}, errors.New("source evaluator is nil")
	}
	auth, err := e.authority.evaluator.Authorize(ctx, route, req)
	if err != nil {
		refusal, err := refusedEvaluation(err)
		return PreviewResult{Refusal: refusal}, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.authority.catalog, auth)
	if refusal != nil {
		return PreviewResult{
			Admitted: false,
			Refusal:  refusal,
		}, nil
	}

	stmtHash := StatementHashWithDB(req.Database, analysis.NormalizedSQL, analysis.Mode, req.Params, req.Attached)
	tempSub := &Subscription{
		WatchID:       "preview",
		Handle:        "preview",
		Route:         route,
		Request:       req,
		Analysis:      analysis,
		StatementHash: stmtHash,
		AnchorTime:    e.clock.Now(),
	}
	snap, evalErr := e.authority.evaluator.Evaluate(ctx, route, tempSub)
	if evalErr != nil {
		refusal, err := refusedEvaluation(evalErr)
		if err != nil {
			return PreviewResult{}, err
		}
		return PreviewResult{Refusal: refusal}, nil
	}

	stores := make([]StoreKey, 0, len(analysis.RevisionInputs))
	for _, inp := range analysis.RevisionInputs {
		stores = append(stores, StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table})
	}
	res := PreviewResult{
		Admitted:         true,
		ReadRelations:    analysis.ReadRelations,
		PositionStores:   stores,
		EffectiveRoute:   route.Role,
		Mode:             analysis.Mode,
		Complete:         snap.Complete,
		IncompleteReason: snap.IncompleteReason,
		FixedKinds:       analysis.FixedKinds,
		RootID:           route.RootID,
		BaselineID:       route.BaselineID,
		IncludedResults:  route.IncludedResults,
		Inputs:           analysis.RevisionInputs,
		KeyStability:     analysis.KeyStability,
	}
	if analysis.Mode == sqlshape.ModeSatisfied {
		holds := snap.decides() && len(snap.Rows) > 0
		res.HoldsNow = &holds
		res.TransientCoalesce = true
	} else if analysis.Mode == sqlshape.ModeChange {
		res.RowCount = len(snap.Rows)
		res.KeyCount = len(snap.Rows)
	} else if analysis.Mode == sqlshape.ModeOccurrence {
		res.RowCount = len(snap.Rows)
		res.SinceOptions = []sqlshape.Since{sqlshape.SinceStart, sqlshape.SinceRetained}
		for _, rel := range analysis.ReadRelations {
			if spec, ok := e.authority.catalog.LookupRelation("main", rel); ok && spec.SupportsSinceOpen {
				res.SinceOptions = append(res.SinceOptions, sqlshape.SinceOpen)
				break
			}
		}
		if snap.LatestOccurrenceSeq >= snap.OldestRetainedSeq && snap.OldestRetainedSeq > 0 {
			res.BacklogSize = snap.LatestOccurrenceSeq - snap.OldestRetainedSeq + 1
		}
	}

	if analysis.HasClockInput {
		if dueAt, ok := ComputeDueTime(analysis.ClockComparisons, snap.ClockRows, snap.NextGeneratedDue, snap.WallClock, snap.MonoClock, tempSub.AnchorTime); ok {
			res.DueAt = &dueAt
		}
	}
	if known, kErr := e.authority.evaluator.CheckKnownKeys(ctx, route, req, analysis); kErr == nil && len(known) > 0 {
		res.KnownKeys = known
	}

	// Duplicate detection: identical normalized condition + typed params + owner + route.
	e.live.mu.Lock()
	for _, existing := range e.live.byID {
		if existing.State == StateTerminal {
			continue
		}
		if existing.StatementHash == stmtHash &&
			existing.Route.OwnerID == route.OwnerID &&
			existing.Route.VisibilityFingerprint == route.VisibilityFingerprint {
			res.DuplicateOf = existing.Handle
			break
		}
	}
	e.live.mu.Unlock()

	return res, nil
}
