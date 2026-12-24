// Package planrows applies writes to the plan and plan_checks relations through
// the store that the update_progress tool uses.
package planrows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Service applies the plan's rows. All of a commit's rows are judged by the plan
// they leave, so that no part of them applies alone.
type Service struct {
	Plans *progress.SQLStore
	// Deliver wakes the delivery of the events that the commit wrote.
	Deliver func()
}

var (
	_ recordcommits.Service   = (*Service)(nil)
	_ recordcommits.Exclusive = (*Service)(nil)
	_ recordcommits.Notified  = (*Service)(nil)
	_ recordcommits.Preparer  = Preparer{}
)

// Preparer binds a commit to the turn that asks for it. ReportTurn says that
// progress.OnReportTurn holds for that turn.
type Preparer struct {
	TurnID     string `json:"turn_id"`
	ReportTurn bool   `json:"report_turn,omitempty"`
}

// Prepare states the turn with each row.
func (p Preparer) Prepare(_ context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return slices.Repeat([]json.RawMessage{raw}, len(requests)), nil
}

// Hold keeps the other writers of the session's plan waiting.
func (s *Service) Hold(ctx context.Context, sessionID string) (func(), error) {
	return s.Plans.Hold(ctx, sessionID)
}

// Act states the update_progress call that changes the same item or declares the
// same check.
func (s *Service) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	id, err := number(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	if r.Relation == recordrelations.PlanChecks {
		check, err := checkFrom(id, r.Values)
		if err != nil {
			return recordcommits.Act{}, err
		}
		// The approval takes arguments as a tool call has them: plain JSON values.
		raw, err := json.Marshal(check.Spec)
		if err != nil {
			return recordcommits.Act{}, err
		}
		var objective map[string]any
		if err := json.Unmarshal(raw, &objective); err != nil {
			return recordcommits.Act{}, err
		}
		return recordcommits.Act{Args: map[string]any{"update": []any{map[string]any{"id": progress.ItemID(check.Item)}}, "objective": objective}}, nil
	}
	item := map[string]any{}
	for _, column := range r.Columns {
		item[column] = r.Values[column]
	}
	if r.Op == recordrelations.RequestInsert {
		return recordcommits.Act{Args: map[string]any{"add": []any{item}}}, nil
	}
	item["id"] = progress.ItemID(id)
	return recordcommits.Act{Args: map[string]any{"update": []any{item}}}, nil
}

// Validate refuses rows that the present plan does not admit.
func (s *Service) Validate(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	writes, err := decode(requests)
	if err != nil {
		return err
	}
	return refusal(s.Plans.CheckWritesTx(ctx, tx, c.SessionID, writes))
}

// Apply changes the plan. Its results are in the order of requests.
func (s *Service) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	writes, err := decode(requests)
	if err != nil {
		return nil, err
	}
	outcomes, err := s.Plans.WriteTx(ctx, tx, c.SessionID, writes)
	if err != nil {
		return nil, refusal(err)
	}
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		out[i] = recordcommits.RowResult{RowID: rowID(r), Changed: true, Outcome: string(progress.WriteAdded)}
		if r.Relation == recordrelations.Plan {
			out[i].Outcome, out[i].Changed = string(outcomes[0]), outcomes[0] != progress.WriteUnchanged
			outcomes = outcomes[1:]
		}
	}
	return out, nil
}

// Committed announces the plan as update_progress does.
func (s *Service) Committed(ctx context.Context, c recordcommits.Commit, _ []recordcommits.RowResult) {
	if s.Deliver != nil {
		s.Deliver()
	}
	if err := s.Plans.Announce(ctx, c.SessionID); err != nil {
		slog.WarnContext(ctx, "plan change was not announced", "component", "plan_rows", "session_id", c.SessionID, "error", err)
	}
}

func refusal(err error) error {
	var refused *progress.WriteRefusal
	if !errors.As(err, &refused) {
		return err
	}
	out := &recordrelations.RequestInvalidError{Table: string(recordrelations.Plan), Reason: string(refused.Reason)}
	if refused.Check {
		out.Table = string(recordrelations.PlanChecks)
	}
	if refused.Number > 0 {
		out.RowID = strconv.FormatUint(refused.Number, 10)
	}
	return out
}

func rowID(r recordrelations.WriteRequest) string {
	id, _ := number(r)
	return strconv.FormatUint(id, 10)
}

// number returns the item or check number a request is about.
func number(r recordrelations.WriteRequest) (uint64, error) {
	value := r.ID
	if r.Op == recordrelations.RequestUpdate {
		value = r.Before["id"]
	}
	return positive(value)
}

func positive(value any) (uint64, error) {
	n, ok := value.(int64)
	if !ok || n < 1 {
		return 0, fmt.Errorf("%v is not a plan number", value)
	}
	return uint64(n), nil
}

func decode(requests []recordrelations.WriteRequest) (progress.Writes, error) {
	var out progress.Writes
	for _, r := range requests {
		id, err := number(r)
		if err != nil {
			return out, err
		}
		var p Preparer
		if err := json.Unmarshal(r.Prepared, &p); err != nil {
			return out, fmt.Errorf("%w: %s row %d: %w", recordcommits.ErrPreparedUnreadable, r.Relation, r.Position, err)
		}
		out.TurnID, out.ReportTurn = p.TurnID, p.ReportTurn
		switch {
		case r.Relation == recordrelations.Plan && r.Op != recordrelations.RequestDelete:
			item := itemFrom(id, r.Values)
			if r.Op == recordrelations.RequestUpdate {
				was := itemFrom(id, r.Before)
				item.Was = &was
			}
			out.Items = append(out.Items, item)
		case r.Relation == recordrelations.PlanChecks && r.Op == recordrelations.RequestInsert:
			check, err := checkFrom(id, r.Values)
			if err != nil {
				return out, err
			}
			out.Checks = append(out.Checks, check)
		default:
			return out, fmt.Errorf("plan rows do not take %s of %s", r.Op, r.Relation)
		}
	}
	return out, nil
}

func itemFrom(id uint64, row map[string]any) progress.ItemWrite {
	item := progress.ItemWrite{Number: id, Label: text(row, "label"), State: text(row, "state")}
	if at, ok := row["position"].(int64); ok {
		item.Position = &at
	}
	return item
}

// checkFrom reads a check. A range that does not fit an int is not a page range.
func checkFrom(id uint64, row map[string]any) (progress.CheckWrite, error) {
	item, err := positive(row["plan_id"])
	if err != nil {
		return progress.CheckWrite{}, &recordrelations.RequestInvalidError{
			Table: string(recordrelations.PlanChecks), Reason: string(progress.WriteItemUnknown), RowID: strconv.FormatUint(id, 10),
		}
	}
	minimum, _ := row["minimum"].(int64)
	maximum, _ := row["maximum"].(int64)
	return progress.CheckWrite{Number: id, Item: item, Spec: progress.ObjectiveSpec{
		Artifact: progress.VerificationArtifact{
			Kind:     progress.VerificationArtifactKind(text(row, "artifact_kind")),
			Identity: text(row, "artifact_identity"),
			Version:  text(row, "artifact_version"),
		},
		Predicate: progress.VerificationPredicate{
			Kind: progress.VerificationPredicateKind(text(row, "kind")), Checker: text(row, "checker"),
			ActionSelector: text(row, "action_selector"), Selector: text(row, "selector"), Expected: text(row, "expected"),
			Minimum: int(minimum), Maximum: int(maximum),
		},
	}}, nil
}

func text(row map[string]any, column string) string {
	s, _ := row[column].(string)
	return s
}
