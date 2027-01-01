package decisions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// RequestRows applies the decision_requests relation: a worker's question to
// its coordinator.
type RequestRows struct{ Store *SQL }

var (
	_ recordcommits.Service  = (*RequestRows)(nil)
	_ recordcommits.Notified = (*RequestRows)(nil)
	_ recordcommits.Preparer = RequestPreparer{}
)

const (
	requestAsked     = "asked"
	requestUnchanged = "unchanged"
)

// RequestPreparer completes the questions of one tool call.
type RequestPreparer struct {
	Artifacts visual.Store
	Tool      tools.ToolContext
}

// Prepare checks each question and the images it shows, before anyone approves it.
func (p RequestPreparer) Prepare(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		decision, err := p.decision(ctx, r)
		if err != nil {
			return nil, err
		}
		if out[i], err = json.Marshal(decision); err != nil {
			return nil, fmt.Errorf("encode decision request: %w", err)
		}
	}
	return out, nil
}

func (p RequestPreparer) decision(ctx context.Context, r recordrelations.WriteRequest) (api.WorkerDecisionRequest, error) {
	id := p.Tool.Identity
	decision := api.WorkerDecisionRequest{
		ChildSessionID: strings.TrimSpace(id.SessionID), WorkerID: strings.TrimSpace(id.WorkerJobID),
		Question: r.Text("question"), BlockerClass: api.WorkerBlockerClass(r.Text("blocker_class")),
	}
	if strings.TrimSpace(id.ParentSessionID) == "" || decision.ChildSessionID == "" || decision.WorkerID == "" {
		return decision, r.Refuse(policycode.RequestDecisionAddressedSession, nil)
	}
	if decision.Question == "" {
		return decision, r.RefuseValue("question", "value_required")
	}
	options, err := r.Texts("options")
	if err != nil {
		return decision, err
	}
	// Without options the coordinator answers in its own words.
	if decision.Options = cleanDecisionStrings(options); len(decision.Options) == 1 || len(options) > 0 && len(decision.Options) == 0 {
		return decision, r.RefuseValue("options", "two_or_more_options_or_none")
	}
	if decision.BlockerClass == "" {
		decision.BlockerClass = api.WorkerBlockerDecision
	}
	if decision.ArtifactID, decision.ArtifactIDs, err = attachment(r); err != nil {
		return decision, err
	}
	for _, image := range append([]string{decision.ArtifactID}, decision.ArtifactIDs...) {
		if image == "" {
			continue
		}
		if err := p.checkImage(ctx, r, image); err != nil {
			return decision, err
		}
	}
	return decision, nil
}

func (p RequestPreparer) checkImage(ctx context.Context, r recordrelations.WriteRequest, id string) error {
	res := visual.ResolveInTree(ctx, p.Artifacts, p.Tool.Identity.RootSessionID, id)
	switch {
	case res.IsPresent():
		if visual.IsInteractivePreviewMime(res.Meta().Mime) {
			return nil
		}
		return r.Refuse(policycode.RequestDecisionArtifactUnsupported, map[string]any{
			"artifact_id": id, "mime": res.Meta().Mime, "artifact_preview_mimes": visual.InteractivePreviewMIMEs(),
		})
	case res.Reason() == visual.AbsenceForeign:
		return r.Refuse(policycode.RequestDecisionArtifactForeign, map[string]any{"artifact_id": id})
	default:
		return r.Refuse(policycode.RequestDecisionArtifactNotFound, map[string]any{"artifact_id": id, "reason": string(res.Reason())})
	}
}

// attachment returns the one image a question is about, or the images to choose
// between.
func attachment(r recordrelations.WriteRequest) (string, []string, error) {
	shape := func(reason string) error {
		return r.Refuse(policycode.RequestDecisionArtifactShape, map[string]any{"reason": reason})
	}
	parse := func(raw string) (string, error) {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return "", shape("artifact IDs must be nonempty valid UUID strings")
		}
		return id.String(), nil
	}
	if r.Values["artifact_id"] != nil {
		if r.Values["artifact_ids"] != nil {
			return "", nil, shape("artifact_id and artifact_ids are mutually exclusive")
		}
		id, err := parse(r.Text("artifact_id"))
		return id, nil, err
	}
	if r.Values["artifact_ids"] == nil {
		return "", nil, nil
	}
	raw, err := r.Texts("artifact_ids")
	if err != nil {
		return "", nil, shape("artifact_ids must be an array of UUID strings")
	}
	if len(raw) < 2 || len(raw) > 4 {
		return "", nil, r.Refuse(policycode.RequestDecisionArtifactArity, map[string]any{"count": len(raw)})
	}
	ids, seen := make([]string, 0, len(raw)), map[string]bool{}
	for _, value := range raw {
		id, err := parse(value)
		if err != nil {
			return "", nil, err
		}
		if seen[id] {
			return "", nil, shape("artifact_ids must name distinct artifacts")
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return "", ids, nil
}

// Act states the question that a completed request asks.
func (s *RequestRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	d, err := decodeRequest(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	args := map[string]any{"question": d.Question, "blocker_class": string(d.BlockerClass)}
	if len(d.Options) > 0 {
		args["options"] = d.Options
	}
	if d.ArtifactID != "" {
		args["artifact_id"] = d.ArtifactID
	}
	if len(d.ArtifactIDs) > 0 {
		args["artifact_ids"] = d.ArtifactIDs
	}
	return recordcommits.Act{Args: args}, nil
}

// Validate refuses a question of a round that has ended.
func (s *RequestRows) Validate(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		d, err := decodeRequest(r)
		if err != nil {
			return err
		}
		if _, err := askingRound(ctx, tx, d); err != nil {
			return rowError(r, err)
		}
	}
	return nil
}

// Apply stores the question and owes it to the coordinator. A question that is
// already open stays as it is.
func (s *RequestRows) Apply(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		d, err := decodeRequest(r)
		if err != nil {
			return nil, err
		}
		stored, asked, err := s.Store.putTx(ctx, tx, d)
		if err != nil {
			return nil, rowError(r, err)
		}
		out[i] = recordcommits.RowResult{RowID: stored.DecisionID, JobID: stored.WorkerID, Changed: asked, Outcome: requestUnchanged}
		if asked {
			out[i].Outcome = requestAsked
		}
	}
	return out, nil
}

// Committed tells the observer of the worker's decision.
func (s *RequestRows) Committed(ctx context.Context, c recordcommits.Commit, _ []recordcommits.RowResult) {
	if s.Store.changed != nil {
		s.Store.changed(ctx, c.SessionID)
	}
}

func decodeRequest(r recordrelations.WriteRequest) (api.WorkerDecisionRequest, error) {
	var d api.WorkerDecisionRequest
	if r.Op != recordrelations.RequestInsert {
		return d, fmt.Errorf("decision requests do not take %s", r.Op)
	}
	if err := json.Unmarshal(r.Prepared, &d); err != nil {
		return d, fmt.Errorf("%w: decision request %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	d.DecisionID, _ = r.ID.(string)
	return d, nil
}

func rowError(r recordrelations.WriteRequest, err error) error {
	if errors.Is(err, errRoundEnded) {
		return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: recordcommits.ReasonStopped}
	}
	return err
}
