// Package planrows applies writes to the plan and plan_checks relations.
package planrows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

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
	TurnID     string
	ReportTurn bool
	// Content finds the source tree of a check that does not name what it is about.
	Content progress.ContentNow
}

type preparedRow struct {
	TurnID     string `json:"turn_id"`
	ReportTurn bool   `json:"report_turn,omitempty"`
	// Artifact is what a check without one is about.
	Artifact *progress.VerificationArtifact `json:"artifact,omitempty"`
}

// Prepare states the turn with each row. It reads the source tree only for a
// check that leaves its artifact to the host.
func (p Preparer) Prepare(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	var tree *progress.VerificationArtifact
	for i, r := range requests {
		row := preparedRow{TurnID: p.TurnID, ReportTurn: p.ReportTurn}
		if leavesArtifact(r) {
			if tree == nil {
				tree = &progress.VerificationArtifact{}
				if p.Content != nil {
					now, known, err := p.Content(ctx, progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree})
					if err != nil {
						return nil, err
					}
					if known {
						tree = &now
					}
				}
			}
			row.Artifact = tree
		}
		raw, err := json.Marshal(row)
		if err != nil {
			return nil, err
		}
		out[i] = raw
	}
	return out, nil
}

// leavesArtifact reports a check of the source tree as it is now.
func leavesArtifact(r recordrelations.WriteRequest) bool {
	kind := text(r.Values, "artifact_kind")
	return r.Relation == recordrelations.PlanChecks && r.Op == recordrelations.RequestInsert &&
		(kind == "" || kind == string(progress.VerificationArtifactSourceTree)) &&
		r.Values["artifact_identity"] == nil && r.Values["artifact_version"] == nil
}

// Hold keeps the other writers of the session's plan waiting.
func (s *Service) Hold(ctx context.Context, sessionID string) (func(), error) {
	return s.Plans.Hold(ctx, sessionID)
}

// Act states the change of one item, or the check that is declared for it.
func (s *Service) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	id, err := number(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	if r.Relation == recordrelations.PlanChecks {
		row, err := prepared(r)
		if err != nil {
			return recordcommits.Act{}, err
		}
		check, err := checkFrom(id, r.Values, row.Artifact)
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
	if r.Op == recordrelations.RequestDelete {
		return recordcommits.Act{Args: map[string]any{"remove": []any{progress.ItemID(id)}}}, nil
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
	written, err := s.Plans.WriteTx(ctx, tx, c.SessionID, writes)
	if err != nil {
		return nil, refusal(err)
	}
	out := make([]recordcommits.RowResult, len(requests))
	outcomes, last := written.Outcomes, -1
	for i, r := range requests {
		out[i] = recordcommits.RowResult{RowID: rowID(r), Changed: true, Outcome: string(progress.WriteAdded)}
		if r.Relation == recordrelations.Plan {
			out[i].Outcome, out[i].Changed = string(outcomes[0]), outcomes[0] != progress.WriteUnchanged
			outcomes, last = outcomes[1:], i
		}
	}
	// One of the commit's rows says what the plan still asks for.
	if last >= 0 {
		if out[last].Other, err = pendingItems(written.Pending); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// listedLabel bounds the part of a label that a list of items shows.
const listedLabel = 60

// NameItems lists items by the ID of their row, each with its label and, if
// asked for, its state.
func NameItems(items []progress.Row, states bool) (string, error) {
	names := make([]string, len(items))
	for i, item := range items {
		number, err := progress.ItemNumber(item.ID)
		if err != nil {
			return "", err
		}
		label := []rune(item.Label)
		if len(label) > listedLabel {
			label = append(label[:listedLabel:listedLabel], '…')
		}
		names[i] = strconv.FormatUint(number, 10)
		if states {
			names[i] += " " + item.State
		}
		names[i] += " " + strconv.Quote(string(label))
	}
	return strings.Join(names, ", "), nil
}

// pendingItems counts the items and names each of them.
func pendingItems(items []progress.Row) (string, error) {
	out := strconv.Itoa(len(items))
	if len(items) == 0 {
		return out, nil
	}
	names, err := NameItems(items, false)
	return out + " (" + names + ")", err
}

// Committed announces the plan to those who show it.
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
	if r.Op != recordrelations.RequestInsert {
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

func prepared(r recordrelations.WriteRequest) (preparedRow, error) {
	var row preparedRow
	if err := json.Unmarshal(r.Prepared, &row); err != nil {
		return row, fmt.Errorf("%w: %s row %d: %w", recordcommits.ErrPreparedUnreadable, r.Relation, r.Position, err)
	}
	return row, nil
}

func decode(requests []recordrelations.WriteRequest) (progress.Writes, error) {
	var out progress.Writes
	for _, r := range requests {
		id, err := number(r)
		if err != nil {
			return out, err
		}
		p, err := prepared(r)
		if err != nil {
			return out, err
		}
		out.TurnID, out.ReportTurn = p.TurnID, p.ReportTurn
		switch {
		case r.Relation == recordrelations.Plan && r.Op == recordrelations.RequestDelete:
			was := itemFrom(id, r.Before)
			out.Items = append(out.Items, progress.ItemWrite{Number: id, Was: &was, Remove: true})
		case r.Relation == recordrelations.Plan:
			item := itemFrom(id, r.Values)
			if r.Op == recordrelations.RequestUpdate {
				was := itemFrom(id, r.Before)
				item.Was = &was
			}
			out.Items = append(out.Items, item)
		case r.Relation == recordrelations.PlanChecks && r.Op == recordrelations.RequestInsert:
			check, err := checkFrom(id, r.Values, p.Artifact)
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

// checkFrom reads a check, with the artifact the host found for it, if any. A range
// that does not fit an int is not a page range.
func checkFrom(id uint64, row map[string]any, about *progress.VerificationArtifact) (progress.CheckWrite, error) {
	item, err := positive(row["plan_id"])
	if err != nil {
		return progress.CheckWrite{}, &recordrelations.RequestInvalidError{
			Table: string(recordrelations.PlanChecks), Reason: string(progress.WriteItemUnknown), RowID: strconv.FormatUint(id, 10),
		}
	}
	minimum, _ := row["minimum"].(int64)
	maximum, _ := row["maximum"].(int64)
	artifact := progress.VerificationArtifact{
		Kind:     progress.VerificationArtifactKind(text(row, "artifact_kind")),
		Identity: text(row, "artifact_identity"),
		Version:  text(row, "artifact_version"),
	}
	if about != nil {
		artifact = *about
	}
	return progress.CheckWrite{Number: id, Item: item, Spec: progress.ObjectiveSpec{
		Artifact: artifact,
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
