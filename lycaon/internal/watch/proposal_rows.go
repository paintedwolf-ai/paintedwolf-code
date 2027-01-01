package watch

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProposalRows answers and writes the standing_watches relation. An insert
// proposes a watch to the person, and nothing is watched until they keep it.
type ProposalRows struct{ Store *Store }

var (
	_ recordcommits.Service  = (*ProposalRows)(nil)
	_ recordcommits.Notified = (*ProposalRows)(nil)
	_ recordcommits.Preparer = ProposalPreparer{}
)

const (
	proposalMade     = "proposed"
	proposalOverlaps = "overlaps"
)

// timerHorizon bounds the times a proposal may name. A kept watch has no end of
// its own.
const timerHorizon = 10 * 365 * 24 * time.Hour

// ProposalPreparer gives the rows of one tool call its chat and folders.
type ProposalPreparer struct {
	Rows *ProposalRows
	Tool tools.ToolContext
	// ProjectChat says whether the project is one that keeps watches.
	ProjectChat func(ctx context.Context, projectID string) bool
}

type preparedProposal struct {
	Request  RegisterRequest `json:"request"`
	Overlaps string          `json:"overlaps,omitempty"`
}

type proposalFacts struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// Prepare completes each proposal and refuses one that the person could not keep
// or has already declined in this chat.
func (p ProposalPreparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	store := p.Rows.Store
	if !store.Configured() {
		return nil, errors.New("watch store is not configured")
	}
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		req, err := p.request(ctx, r)
		if err != nil {
			return nil, proposalRefusal(r, err)
		}
		req.InvocationID = fmt.Sprintf("%s:%d:%d", c.OperationID, c.Position, r.Position)
		prepared := preparedProposal{}
		if prepared.Request, err = normalizeRegisterRequest(req, store.clock.Now()); err != nil {
			return nil, proposalRefusal(r, err)
		}
		if err := verifyAgentCapture(store, ctx, prepared.Request); err != nil {
			return nil, proposalRefusal(r, err)
		}
		if found := store.Standing().Overlapping(ctx, req.Owner.ProjectID, prepared.Request.Conditions); len(found) > 0 {
			prepared.Overlaps = found[0].WatchID
		}
		if out[i], err = json.Marshal(prepared); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (p ProposalPreparer) request(ctx context.Context, r recordrelations.WriteRequest) (RegisterRequest, error) {
	project := strings.TrimSpace(p.Tool.Identity.ProjectID)
	if p.Tool.Identity.WorkerJobID != "" || p.ProjectChat == nil || !p.ProjectChat(ctx, project) {
		return RegisterRequest{}, invalidDraft("only the coordinator of a project chat proposes watches", "standing_watches")
	}
	conditions, err := p.conditions(ctx, r)
	if err != nil {
		return RegisterRequest{}, err
	}
	text := func(column string) string { s, _ := r.Values[column].(string); return s }
	draft, err := newStandingDraft(text("name"), text("prompt"), "")
	if err != nil {
		return RegisterRequest{}, err
	}
	if replaces := strings.TrimSpace(text("replaces")); replaces != "" {
		if !p.Rows.Store.Standing().Exists(ctx, project, replaces) {
			return RegisterRequest{}, invalidDraft("replaces names no watch that the person keeps in this project", "replaces")
		}
		draft.Replaces = replaces
	}
	req := RegisterRequest{
		Owner: ownerFromToolContext(p.Tool), Conditions: conditions, Authority: authorityFromToolContext(p.Tool),
		Delivery: DeliveryCollect, Standing: draft,
	}
	if err := bindAgentSources(&req); err != nil {
		return RegisterRequest{}, err
	}
	declined, err := p.Rows.Store.DismissedStandingDraft(ctx, req.Owner.SessionID, req.Conditions)
	if err != nil {
		return RegisterRequest{}, err
	}
	if declined != "" {
		return RegisterRequest{}, &toolrejection.ToolReject{Code: policycode.WatchDraftDismissed, Data: map[string]any{"handle": declined}}
	}
	return req, nil
}

func (p ProposalPreparer) conditions(ctx context.Context, r recordrelations.WriteRequest) ([]awaitstore.Condition, error) {
	raw, _ := r.Values["conditions"].(string)
	var items []any
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, invalidField("conditions", "conditions must be a JSON array of objects")
	}
	for i, item := range items {
		obj, _ := item.(map[string]any)
		kind, _ := obj["kind"].(string)
		if !watchkind.Is(kind, watchkind.IsStanding) {
			return nil, invalidDraft("a standing watch allows only "+standingConditionKindList()+" conditions", fmt.Sprintf("conditions.%d.kind", i))
		}
		if _, set := obj["include_own"]; set {
			return nil, invalidDraft("a standing watch does not accept include_own", fmt.Sprintf("conditions.%d.include_own", i))
		}
	}
	now := p.Rows.Store.clock.Now()
	every := map[int]int64{}
	for i, item := range items {
		obj := item.(map[string]any)
		raw, set := obj["every_minutes"]
		if !set {
			continue
		}
		minutes, whole := awaitstore.ConditionInteger(raw)
		if obj["kind"] != "timer" || len(obj) != 2 || !whole || minutes < api.WatchConditionEveryMinutesMin || minutes > api.WatchConditionEveryMinutesMax {
			return nil, invalidDraft(fmt.Sprintf("every_minutes is from %d to %d and stands alone in a timer", api.WatchConditionEveryMinutesMin, api.WatchConditionEveryMinutesMax), fmt.Sprintf("conditions.%d.every_minutes", i))
		}
		// The other checks know no interval; a delay holds its place.
		every[i], items[i] = minutes, map[string]any{"kind": "timer", "delay_ms": float64(minutes * time.Minute.Milliseconds())}
	}
	conditions, err := parseConditionsArg(ctx, items, now, now.Add(timerHorizon), ToolDeps{}, "", "", p.Tool.Source.Roots)
	for i, minutes := range every {
		if err == nil {
			conditions[i] = awaitstore.Condition{Kind: "timer", EveryMinutes: minutes}
		}
	}
	return conditions, err
}

// proposalRefusal makes a refused proposal a decision about its row. An error
// that decides nothing stays as it is.
func proposalRefusal(r recordrelations.WriteRequest, err error) error {
	var invalid *ValidationError
	if errors.As(err, &invalid) && invalid.Code == policycode.WatchConditionInvalid {
		err = invalidDraft(invalid.Message, invalid.InvalidFields()...)
	}
	reject := toolrejection.AsToolReject(mapToolReject(err))
	if reject == nil {
		return err
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data}
}

// Act states what the person would keep.
func (*ProposalRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: map[string]any{
		"name": r.Values["name"], "prompt": r.Values["prompt"], "conditions": r.Values["conditions"], "replaces": r.Values["replaces"],
	}}, nil
}

// Validate refuses a request that was never completed.
func (*ProposalRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decodeProposal(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply stores each proposal for the person to decide.
func (s *ProposalRows) Apply(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	now := s.Store.clock.Now()
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		p, err := decodeProposal(r)
		if err != nil {
			return nil, err
		}
		if stopped, err := SessionStoppedTx(ctx, tx, p.Request.Owner.SessionID); err != nil {
			return nil, err
		} else if stopped {
			return nil, ErrSessionStopped
		}
		_, reg, replayed, err := registerWatchTx(ctx, tx, p.Request, now, nil, false)
		if err != nil {
			return nil, proposalRefusal(r, err)
		}
		if !replayed {
			if err := publishAgentWatchEventTx(ctx, s.Store, tx, reg, reg.Lifecycle.Revision); err != nil {
				return nil, err
			}
		}
		out[i] = recordcommits.RowResult{RowID: reg.WatchID, Changed: !replayed, Outcome: proposalMade}
		if p.Overlaps != "" {
			out[i].Outcome, out[i].Other = proposalOverlaps, p.Overlaps
		}
		if out[i].Facts, err = json.Marshal(proposalFacts{ExpiresAt: reg.Lifecycle.ExpiresAt}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Committed shows the proposals to the person and starts the time they stay open.
func (s *ProposalRows) Committed(_ context.Context, _ recordcommits.Commit, rows []recordcommits.RowResult) {
	for _, row := range rows {
		var facts proposalFacts
		if row.Changed && json.Unmarshal(row.Facts, &facts) == nil {
			s.Store.heap.Upsert(KindWatchExpiry, row.RowID, facts.ExpiresAt)
		}
	}
	NotifyEvents(s.Store)
}

func decodeProposal(r recordrelations.WriteRequest) (preparedProposal, error) {
	var p preparedProposal
	dec := json.NewDecoder(bytes.NewReader(r.Prepared))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("%w: standing watch %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	if p.Request.Standing == nil || p.Request.Owner.SessionID == "" || p.Request.InvocationID == "" {
		return p, fmt.Errorf("%w: standing watch %d is incomplete", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	return p, nil
}

// Reader is the chat that reads standing watches and the folders it may see. A
// nil Visible means every folder.
type Reader struct {
	ProjectID, SessionID string
	Visible              map[string]bool
}

// Rows returns what the chat proposed and the watches that the person keeps in
// the project.
func (s *ProposalRows) Rows(ctx context.Context, reader Reader) ([]recordrelations.StandingWatchesRow, []recordrelations.Incomplete, error) {
	proposals, err := queryRegistrations(ctx, s.Store, s.Store.db, `SELECT `+registrationColumns+` FROM watch_registrations
		WHERE session_id = ? AND owner_kind = 'session' AND standing_draft IS NOT NULL ORDER BY seq`, reader.SessionID)
	if err != nil {
		return nil, nil, err
	}
	kept, err := s.Store.Standing().List(ctx, reader.ProjectID, true)
	if err != nil {
		return nil, nil, err
	}
	now := s.Store.clock.Now()
	var out []recordrelations.StandingWatchesRow
	var withheld int64
	add := func(row recordrelations.StandingWatchesRow, conditions []awaitstore.Condition, authority Authority) error {
		if !reader.sees(conditions) {
			withheld++
			return nil
		}
		raw, err := json.Marshal(namedRoots(conditions, authority))
		if err != nil {
			return err
		}
		row.Conditions, row.RowUntrusted = string(raw), true
		out = append(out, row)
		return nil
	}
	for _, reg := range proposals {
		state := proposalMade
		if expiredAgent(reg, now) {
			state = string(OutcomeExpired)
		} else if reg.Lifecycle.State != StateLive {
			state = string(reg.Lifecycle.Outcome)
		}
		if err := add(recordrelations.StandingWatchesRow{
			WatchId: reg.WatchID, Name: reg.Standing.Name, Prompt: reg.Standing.Prompt, Replaces: optionalText(reg.Standing.Replaces),
			State: state, StateReason: optionalText(reg.Lifecycle.StateReason), CreatedAt: rowTime(reg.CreatedAt), EndedAt: optionalTime(reg.EndedAt),
		}, reg.Conditions, reg.Authority); err != nil {
			return nil, nil, err
		}
	}
	for _, w := range kept {
		if err := add(recordrelations.StandingWatchesRow{
			WatchId: w.WatchID, Name: w.Name, Prompt: w.Prompt, State: string(w.State), StateReason: optionalText(w.StateReason),
			LastOutcome: optionalText(w.LastOutcome), CreatedAt: rowTime(w.CreatedAt), EndedAt: optionalTime(w.EndedAt),
		}, w.Conditions, w.Authority); err != nil {
			return nil, nil, err
		}
	}
	if withheld > 0 {
		return out, []recordrelations.Incomplete{{Reason: recordrelations.ReasonWithheld, Count: withheld}}, nil
	}
	return out, nil, nil
}

func (r Reader) sees(conditions []awaitstore.Condition) bool {
	return r.Visible == nil || !slices.ContainsFunc(conditions, func(c awaitstore.Condition) bool { return c.Root != "" && !r.Visible[c.Root] })
}

// namedRoots gives each condition the name of its folder, as an insert takes it.
func namedRoots(conditions []awaitstore.Condition, authority Authority) []awaitstore.Condition {
	out := slices.Clone(conditions)
	for i := range out {
		if grant, ok := boundWatchRoot(authority, out[i].Root); ok && grant.Label != "" {
			out[i].Root = grant.Label
		}
	}
	return out
}

func rowTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func optionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return optionalText(rowTime(*t))
}

func optionalText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
