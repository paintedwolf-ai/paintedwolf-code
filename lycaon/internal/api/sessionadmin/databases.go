package sessionadmin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func databaseBudget() (projectpaths.DatabaseBudget, error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return projectpaths.DatabaseBudget{}, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	return projectpaths.DatabaseBudget{Memory: memory}, err
}

func databasePlan(item workspace.Review) wire.DatabasePlan {
	op := "rename"
	if item.Intent.Rename == nil {
		op = "retarget"
	}
	return wire.DatabasePlan{ProposalID: item.Intent.PlanID, Digest: item.Digest, Operation: op, State: item.State, Reason: item.Reason, Files: len(item.Bases)}
}

func writePlan(c workspace.WriteChallenge, state string) wire.DatabasePlan {
	plan := wire.DatabasePlan{ProposalID: c.ID, Digest: c.Digest, Operation: "SQL", State: state, Generation: c.Generation, ParameterCount: c.Parameters}
	for _, impact := range c.Impacts {
		plan.Impacts = append(plan.Impacts, wire.DatabaseImpact{Table: impact.Table, Effect: impact.Effect, ExistingRows: impact.Rows})
	}
	return plan
}

func listDatabase(ctx context.Context, f *workspace.Frame, e workspace.Entry, budget projectpaths.DatabaseBudget) (wire.SessionDatabase, error) {
	var row wire.SessionDatabase
	in, err := f.ReviewOperand(e, budget, false)
	if err != nil {
		return row, err
	}
	m, err := shell.Inspect(ctx, in)
	if err != nil {
		return row, err
	}
	_, _, ro := f.Operand(e.RootID(), e.Label)
	row = wire.SessionDatabase{RootID: e.RootID(), Label: e.Label, Name: e.Name, Generation: m.Generation, Bytes: m.Size, Partial: m.Partial, ReadOnly: ro}
	if !m.UpdatedAt.IsZero() {
		row.LastCommit = m.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return row, nil
}

func listDatabasePlans(ctx context.Context, f *workspace.Frame, e workspace.Entry, row wire.SessionDatabase, budget projectpaths.DatabaseBudget) ([]wire.DatabasePlan, error) {
	var plans []wire.DatabasePlan
	if !row.ReadOnly {
		pending, err := f.PendingWrites(ctx, e, row.Generation, budget)
		if err != nil {
			return nil, err
		}
		for _, challenge := range pending {
			plans = append(plans, writePlan(challenge, "approval"))
		}
	}
	reviews, err := f.Reviews(e.Key, budget, nil)
	if err != nil {
		return nil, err
	}
	defer reviews.Close()
	items, err := reviews.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		plans = append(plans, databasePlan(item))
	}
	return plans, nil
}

// databaseGap explains a failed read to a caller who may still see the entry.
// A caller who no longer may see it learns nothing. An error means the host
// could not decide which of the two applies.
func databaseGap(ctx context.Context, f *workspace.Frame, e workspace.Entry, cause error) (reason wire.DatabaseGapReason, visible bool, err error) {
	switch access := f.Authorize(ctx, e.Key); {
	case errors.Is(access, workspace.ErrUnavailable) || errors.Is(access, workspace.ErrStale):
		return "", false, nil
	case errors.Is(access, workspace.ErrBusy):
		return wire.DatabaseGapBusy, true, nil
	case access != nil:
		return "", false, access
	}
	switch shell.Kind(cause) {
	case shell.Recovery, shell.Uncertain:
		return wire.DatabaseGapRecovery, true, nil
	case shell.BudgetExceeded:
		return wire.DatabaseGapLimit, true, nil
	default:
		return wire.DatabaseGapUnavailable, true, nil
	}
}

func listDatabases(ctx context.Context, f *workspace.Frame, budget projectpaths.DatabaseBudget) (wire.SessionDatabases, error) {
	type read struct {
		row            wire.SessionDatabase
		failed, noPlan error
	}
	entries := f.Entries()
	reads := make([]read, len(entries))
	for i, e := range entries {
		if reads[i].row, reads[i].failed = listDatabase(ctx, f, e, budget); reads[i].failed == nil {
			reads[i].row.Plans, reads[i].noPlan = listDatabasePlans(ctx, f, e, reads[i].row, budget)
		}
	}
	// Authority may change during the reads, so each entry is admitted after
	// the last one.
	var out wire.SessionDatabases
	for i, e := range entries {
		scope, cause := wire.DatabaseGapScopePlans, reads[i].noPlan
		err := reads[i].failed
		if err == nil {
			err = f.Guard(ctx, []string{e.Key}, func() error { return nil })
		}
		if err != nil {
			scope, cause = wire.DatabaseGapScopeDatabase, err
		} else {
			out.Entries = append(out.Entries, reads[i].row)
		}
		if cause == nil {
			continue
		}
		reason, visible, err := databaseGap(ctx, f, e, cause)
		if err != nil {
			return wire.SessionDatabases{}, err
		}
		if visible {
			out.Coverage.Gaps = append(out.Coverage.Gaps, wire.DatabaseGap{RootID: e.RootID(), Label: e.Label, Name: e.Name, Scope: scope, Reason: reason})
		}
	}
	return out, ctx.Err()
}

func (s *Lifecycle) HandleListSessionDatabases(w http.ResponseWriter, r *http.Request) {
	sess, profile, ok := s.databaseChat(w, r)
	if !ok {
		return
	}
	ctx := sandbox.WithSessionID(r.Context(), sess.ID)
	w.Header().Set("Cache-Control", "no-store")
	f, err := s.Sessions.Workspace.OpenDatabaseFrame(ctx, sess, profile)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if f == nil {
		httpio.WriteJSON(w, http.StatusOK, wire.SessionDatabases{})
		return
	}
	budget, err := databaseBudget()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	out, err := listDatabases(ctx, f, budget)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, out)
}

func (s *Lifecycle) HandleReviewSessionDatabase(w http.ResponseWriter, r *http.Request) {
	sess, profile, ok := s.databaseChat(w, r)
	if !ok {
		return
	}
	var req wire.DatabaseReviewRequest
	if err := httpio.DecodeJSONLimit(w, r, &req, 4096); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if len(req.ProposalID) != 64 || len(req.Digest) != 64 || (req.Action != "inspect" && req.Action != "apply" && req.Action != "cancel" && req.Action != "reconcile" && req.Action != "authorize" && req.Action != "decline") {
		s.responses.InvalidField(w, "action", "requires a current proposal")
		return
	}
	ctx := sandbox.WithSessionID(r.Context(), sess.ID)
	out, err := s.reviewSessionDatabase(ctx, sess, profile, req)
	if err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeNotFound, "proposal unavailable or changed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpio.WriteJSON(w, http.StatusOK, out)
}

func decideDatabaseWrite(ctx context.Context, f *workspace.Frame, entry workspace.Entry, budget projectpaths.DatabaseBudget, req wire.DatabaseReviewRequest) (wire.DatabaseReviewResult, error) {
	var out wire.DatabaseReviewResult
	in, err := f.ReviewOperand(entry, budget, false)
	if err != nil {
		return out, err
	}
	meta, err := shell.Inspect(ctx, in)
	if err != nil {
		return out, err
	}
	allow := req.Action == "authorize"
	challenge, err := f.DecideWrite(ctx, entry, meta.Generation, req.ProposalID, req.Digest, allow, budget)
	if err != nil {
		return out, err
	}
	state := "Declined"
	if allow {
		state = "Authorized one matching retry"
	}
	out.Plan = writePlan(challenge, state)
	return out, nil
}

func (s *Lifecycle) reviewSessionDatabase(ctx context.Context, sess *wire.Session, profile string, req wire.DatabaseReviewRequest) (wire.DatabaseReviewResult, error) {
	var out wire.DatabaseReviewResult
	if sess.Mode == wire.SessionModeAsk || sess.ParentSessionID != "" {
		return out, workspace.ErrUnavailable
	}
	tc, err := s.Sessions.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
	f := tc.Host.Databases
	if err != nil || f == nil || tc.Source.ReadOnly || tc.Source.AskMode {
		return out, workspace.ErrUnavailable
	}
	ctx = tools.SandboxScopeContext(ctx, tc)
	budget, err := databaseBudget()
	if err != nil {
		return out, err
	}
	var entry workspace.Entry
	for _, e := range f.Entries() {
		if e.RootID() == req.RootID {
			entry = e
			break
		}
	}
	if entry.Key == "" {
		return out, workspace.ErrUnavailable
	}
	if _, err := f.ReviewOperand(entry, budget, true); err != nil {
		return out, err
	}
	if req.Action == "authorize" || req.Action == "decline" {
		return decideDatabaseWrite(ctx, f, entry, budget, req)
	}
	if profile == toolcontract.CoordinatorProfileID && (req.Action == "inspect" || req.Action == "apply") {
		runner := s.Sessions.Runner
		if runner == nil || runner.Preparation == nil || runner.Preparation.History == nil || runner.Preparation.Workers == nil {
			return out, workspace.ErrUnavailable
		}
		prepare := runner.Preparation
		history, err := prepare.History.Load(ctx, sess)
		if err != nil {
			return out, workspace.ErrUnavailable
		}
		tc.Turn.TurnSurfaceID = prepare.Surface(ctx, sess, profile, prepare.History.ApplyView(ctx, sess, history))
	}
	if tc.Source.SourceMutations == nil {
		return out, workspace.ErrUnavailable
	}
	lookup, err := f.Reviews(entry.Key, budget, nil)
	if err != nil {
		return out, err
	}
	defer lookup.Close()
	items, err := lookup.List(ctx)
	if err != nil {
		return out, err
	}
	var stored workspace.Review
	for _, item := range items {
		if item.Intent.PlanID == req.ProposalID && item.Digest == req.Digest {
			stored = item
			break
		}
	}
	if stored.Digest == "" {
		return out, workspace.ErrUnavailable
	}
	origin := stored.Intent.Origin
	if req.Action == "inspect" || req.Action == "apply" && stored.State == "ready" {
		runner := s.Sessions.Runner
		if runner == nil || len(runner.History.DatabaseCommandAnchors(ctx, sess.ID, tc.Identity.Agent, origin)) == 0 {
			return out, workspace.ErrUnavailable
		}
	}
	tc.Identity.UserTurn = origin.Turn
	tc.Identity.MessageID = origin.MessageID
	tc.Identity.ToolCallID = origin.ToolCallID
	tc.Invocation.ToolName = "command"
	revisions := native.ExecutionRevisions{Boundary: s.Sessions.Workspace.DatabaseReviewBoundary(), Memory: budget.Memory}
	reviews, err := toolhost.PersonDatabaseReviews(ctx, tc, entry, revisions, stored.Intent.SnapshotID)
	if err != nil {
		return out, err
	}
	defer reviews.Close()
	switch req.Action {
	case "reconcile":
		item, err := reviews.Reconcile(ctx, req.ProposalID, req.Digest, native.ObserveReviewedPublication(tc, entry))
		if err != nil {
			return out, err
		}
		out.Plan = databasePlan(item)
	case "inspect":
		item, err := reviews.Inspect(ctx, req.ProposalID, req.Digest)
		if err != nil {
			return out, err
		}
		changes, done, err := revisions.DatabaseChanges(ctx, tc, entry, item.Preview, item.Bases)
		if err != nil {
			return out, err
		}
		defer done()
		if err := tc.ReviewFileChanges(ctx, changes...); err != nil {
			return out, err
		}
		out.Plan = databasePlan(item)
		for _, c := range changes {
			out.Changes = append(out.Changes, c.Preview)
		}
	default:
		enter := func(dir string, paths []string) (func(), bool) {
			runner := s.Sessions.Runner
			if runner == nil {
				return nil, false
			}
			unlock, ok := runner.Execution.TryIdleMutation(sess.ID)
			if !ok {
				return nil, false
			}
			current, err := s.SessionStore.Get(ctx, sess.ID)
			if err != nil || current == nil || current.ProjectID != sess.ProjectID || current.Mode == wire.SessionModeAsk || current.ParentSessionID != "" || current.OwnerPersonID != sess.OwnerPersonID {
				unlock()
				return nil, false
			}
			actor, err := s.Sessions.Profiles.PromptToolProfile(ctx, current)
			recorder, ok := tc.Source.MutationRecorder.(*checkpointcontrol.Capture)
			if err != nil || actor != profile || !ok || recorder == nil {
				unlock()
				return nil, false
			}
			anchors := runner.History.DatabaseCommandAnchors(ctx, sess.ID, actor, origin)
			// Resolving the active checkpoint root may validate a bound Git worktree.
			store, err := recorder.ForSession(ctx, sess.ID)
			if err != nil || store == nil || len(anchors) == 0 || f.Guard(ctx, []string{entry.Key}, func() error {
				return recorder.Capture.CaptureReviewed(ctx, store, sess.ID, anchors, entry.RootID(), dir, paths)
			}) != nil {
				unlock()
				return nil, false
			}
			return unlock, true
		}
		item, err := reviews.Decide(ctx, req.ProposalID, req.Digest, req.Action == "apply", revisions.PublishDatabaseChanges(tc, entry, enter))
		if err != nil && item.State != "partial" && item.State != "failed" {
			return out, err
		}
		out.Plan = databasePlan(item)
	}
	return out, f.Guard(ctx, []string{entry.Key}, func() error { return nil })
}
