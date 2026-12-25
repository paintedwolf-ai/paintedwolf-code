package sessionadmin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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

func (v databaseReviewer) sourcePlan(ctx context.Context, item workspace.Review) (wire.DatabasePlan, error) {
	plan := wire.DatabasePlan{ProposalID: item.Intent.PlanID, Digest: item.Digest, Operation: string(item.Operation()), State: string(item.State), Reason: string(item.Reason), Files: len(item.Bases)}
	for _, file := range item.Outcomes() {
		plan.Outcomes = append(plan.Outcomes, wire.DatabaseFileOutcome{Path: file.Path, Result: string(file.Result)})
	}
	var err error
	plan.AllowedActions, err = v.actions(ctx, item.State, item.Intent.Origin)
	return plan, err
}

func stagedReviewPlan(r *shell.StagedReviewRecord) *wire.DatabaseStagedReview {
	out := &wire.DatabaseStagedReview{
		RootID:          r.RootID,
		BaseGeneration:  r.BaseGeneration,
		InvocationBases: maps.Clone(r.InvocationBases),
		Destructive:     r.Destructive,
		Digest:          r.Digest,
		ScreenedCount:   r.ScreenedCount,
		Sample:          make([]wire.DatabaseReviewSampleTable, 0, len(r.Sample)),
		FileChanges:     make([]wire.ApprovalFileChange, 0, len(r.FileChanges)),
	}
	for _, s := range r.Sample {
		rows := make([][]any, len(s.Rows))
		for i, row := range s.Rows {
			rows[i] = slices.Clone(row)
		}
		out.Sample = append(out.Sample, wire.DatabaseReviewSampleTable{
			Table:       s.Table,
			Columns:     slices.Clone(s.Columns),
			Rows:        rows,
			TotalRows:   s.TotalRows,
			SampledRows: s.SampledRows,
			Truncated:   s.Truncated,
		})
	}
	for _, change := range r.FileChanges {
		shown := wire.ApprovalFileChange{
			Path: change.Path, RootID: change.RootID, FromPath: change.OldPath, Operation: change.Op,
			Before: change.Before, After: change.After, BeforeSHA256: change.BeforeSHA256, AfterSHA256: change.AfterSHA256,
			BeforeBytes: change.BeforeBytes, AfterBytes: change.AfterBytes, PreviewNote: change.Note,
		}
		if change.Omitted {
			shown.PreviewNote = native.PreviewTextOmitted
		}
		out.FileChanges = append(out.FileChanges, shown)
	}
	return out
}

func (v databaseReviewer) writePlan(ctx context.Context, c workspace.WriteChallenge, state workspace.ReviewState) (wire.DatabasePlan, error) {
	plan := wire.DatabasePlan{ProposalID: c.ID, Digest: c.Digest, Operation: string(workspace.OperationSQL), State: string(state), Generation: c.Generation, ParameterCount: c.Parameters}
	for _, impact := range c.Impacts {
		plan.Impacts = append(plan.Impacts, wire.DatabaseImpact{
			Table:         impact.Table,
			Effect:        string(impact.Effect),
			ExistingRows:  impact.Rows,
			ResultingRows: impact.ResultingRows,
		})
	}
	if c.Review != nil {
		plan.Files = len(c.Review.FileChanges)
		plan.Review = stagedReviewPlan(c.Review)
	}
	var err error
	plan.AllowedActions, err = v.actions(ctx, state, relation.Origin{})
	return plan, err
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

// listDatabasePlans returns every plan it could read. With an error the
// returned plans remain valid, and others are missing.
func listDatabasePlans(ctx context.Context, f *workspace.Frame, e workspace.Entry, row wire.SessionDatabase, budget projectpaths.DatabaseBudget, reviewer databaseReviewer) ([]wire.DatabasePlan, error) {
	var plans []wire.DatabasePlan
	var unread error
	if row.ReadOnly {
		reviewer.decides = false
	} else {
		pending, err := f.PendingWrites(ctx, e, row.Generation, budget)
		unread = err
		for _, challenge := range pending {
			plan, err := reviewer.writePlan(ctx, challenge, workspace.ReviewAwaitingApproval)
			if err != nil {
				return plans, errors.Join(unread, err)
			}
			plans = append(plans, plan)
		}
	}
	reviews, err := f.Reviews(e.Key, budget, nil)
	if err != nil {
		return plans, errors.Join(unread, err)
	}
	defer reviews.Close()
	items, err := reviews.List(ctx)
	if err != nil {
		return plans, errors.Join(unread, err)
	}
	for _, item := range items {
		plan, err := reviewer.sourcePlan(ctx, item)
		if err != nil {
			unread = errors.Join(unread, err)
			continue
		}
		plans = append(plans, plan)
	}
	return plans, unread
}

// openDatabases captures the caller's current view.
type openDatabases func() (*workspace.Frame, error)

// databaseGap explains a failed read to a caller who may still see the entry.
// The entry was renamed or its access changed when only a new capture can tell,
// so the gap names the entry as it is now. A caller who no longer may see it
// learns nothing. An error means the host could not decide which applies.
func databaseGap(ctx context.Context, f *workspace.Frame, e workspace.Entry, cause error, open openDatabases) (now workspace.Entry, reason wire.DatabaseGapReason, visible bool, err error) {
	switch access := f.Authorize(ctx, e.Key); {
	case access == nil:
		return e, gapReason(cause), true, ctx.Err()
	case errors.Is(access, workspace.ErrMoving):
		return e, wire.DatabaseGapBusy, true, nil
	case errors.Is(access, workspace.ErrFolderUnread):
		return e, gapReason(access), true, nil
	case !withoutDatabase(access):
		return e, "", false, access
	}
	current, err := open()
	if errors.Is(err, workspace.ErrUnavailable) {
		return e, "", false, nil
	}
	if err != nil {
		// A caller whose access changed again meanwhile may still see the entry.
		return e, "", false, err
	}
	for _, now := range current.Entries() {
		if now.RootID() == e.RootID() {
			return now, wire.DatabaseGapChanged, true, nil
		}
	}
	return e, "", false, nil
}

func listDatabases(ctx context.Context, f *workspace.Frame, open openDatabases, budget projectpaths.DatabaseBudget, reviewer databaseReviewer) (wire.SessionDatabases, error) {
	type read struct {
		row            wire.SessionDatabase
		failed, noPlan error
	}
	entries := f.Entries()
	reads := make([]read, len(entries))
	for i, e := range entries {
		if reads[i].row, reads[i].failed = listDatabase(ctx, f, e, budget); reads[i].failed == nil {
			reads[i].row.Plans, reads[i].noPlan = listDatabasePlans(ctx, f, e, reads[i].row, budget, reviewer)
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
		now, reason, visible, err := databaseGap(ctx, f, e, cause, open)
		if err != nil {
			return wire.SessionDatabases{}, err
		}
		if visible {
			out.Coverage.Gaps = append(out.Coverage.Gaps, wire.DatabaseGap{RootID: now.RootID(), Label: now.Label, Name: now.Name, Scope: scope, Reason: reason})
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
	open := func() (*workspace.Frame, error) { return s.Sessions.Workspace.DatabaseFrame(ctx, sess, profile) }
	f, err := open()
	if errors.Is(err, workspace.ErrUnavailable) {
		httpio.WriteJSON(w, http.StatusOK, wire.SessionDatabases{})
		return
	}
	if err != nil {
		s.failDatabaseList(w, r, err)
		return
	}
	budget, err := databaseBudget()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	out, err := listDatabases(ctx, f, open, budget, s.databaseReviewer(sess, profile))
	if err != nil {
		s.failDatabaseList(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, out)
}

func (s *Lifecycle) failDatabaseList(w http.ResponseWriter, r *http.Request, err error) {
	if !s.databaseFailure(w, r, err) {
		s.accessChanged(w)
	}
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
	if len(req.ProposalID) != 64 || len(req.Digest) != 64 || !slices.Contains(workspace.AllReviewActionValues(), workspace.ReviewAction(req.Action)) {
		s.responses.InvalidField(w, "action", "requires a current proposal")
		return
	}
	ctx := sandbox.WithSessionID(r.Context(), sess.ID)
	out, err := s.reviewSessionDatabase(ctx, sess, profile, req)
	if err != nil {
		if s.databaseFailure(w, r, err) {
			return
		}
		s.responses.Fail(w, wire.ApiErrorCodeNotFound, "proposal unavailable or changed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpio.WriteJSON(w, http.StatusOK, out)
}

func (v databaseReviewer) decideWrite(ctx context.Context, f *workspace.Frame, entry workspace.Entry, budget projectpaths.DatabaseBudget, req wire.DatabaseReviewRequest) (wire.DatabaseReviewResult, error) {
	var out wire.DatabaseReviewResult
	in, err := f.ReviewOperand(entry, budget, false)
	if err != nil {
		return out, err
	}
	meta, err := shell.Inspect(ctx, in)
	if err != nil {
		return out, err
	}
	allow := workspace.ReviewAction(req.Action) == workspace.ActionAuthorize
	challenge, err := f.DecideWrite(ctx, entry, meta.Generation, req.ProposalID, req.Digest, allow, budget)
	if err != nil {
		return out, err
	}
	state := workspace.ReviewDeclined
	if allow {
		state = workspace.ReviewAuthorized
	}
	out.Plan, err = v.writePlan(ctx, challenge, state)
	return out, err
}

func (s *Lifecycle) reviewSessionDatabase(ctx context.Context, sess *wire.Session, profile string, req wire.DatabaseReviewRequest) (wire.DatabaseReviewResult, error) {
	var out wire.DatabaseReviewResult
	reviewer, action := s.databaseReviewer(sess, profile), workspace.ReviewAction(req.Action)
	if !reviewer.decides {
		return out, workspace.ErrUnavailable
	}
	tc, err := s.Sessions.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
	if err != nil {
		return out, workspace.Unreadable(err)
	}
	if tc.Source.ReadOnly || tc.Source.AskMode {
		return out, workspace.ErrUnavailable
	}
	f := tc.Host.Databases
	if f == nil {
		return out, cmp.Or(tc.Host.DatabaseFault, workspace.ErrUnavailable)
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
	if workspace.ReviewAwaitingApproval.Offers(action) {
		return reviewer.decideWrite(ctx, f, entry, budget, req)
	}
	if profile == toolcontract.CoordinatorProfileID && (action == workspace.ActionInspect || action == workspace.ActionApply) {
		runner := s.Sessions.Runner
		if runner == nil || runner.Preparation == nil || runner.Preparation.History == nil || runner.Preparation.Workers == nil {
			return out, workspace.ErrUnavailable
		}
		prepare := runner.Preparation
		history, err := prepare.History.Load(ctx, sess)
		if err != nil {
			return out, workspace.Unreadable(err)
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
	if stored.State.Offers(action) {
		offered, err := reviewer.actions(ctx, stored.State, origin)
		if err != nil {
			return out, err
		}
		if !slices.Contains(offered, req.Action) {
			return out, workspace.ErrUnavailable
		}
	}
	tc.Identity.UserTurn = origin.Turn
	tc.Identity.MessageID = origin.MessageID
	tc.Identity.ToolCallID = origin.ToolCallID
	tc.Invocation.ToolName = "command"
	revisions := native.ExecutionRevisions{Boundary: s.Sessions.Workspace.DatabaseReviewBoundary(), Memory: budget.Memory}
	reviews, err := toolhost.PersonDatabaseReviews(tc, entry, revisions)
	if err != nil {
		return out, err
	}
	defer reviews.Close()
	switch action {
	case workspace.ActionReconcile:
		item, err := reviews.Reconcile(ctx, req.ProposalID, req.Digest, native.ObserveReviewedPublication(tc, entry))
		if err != nil {
			return out, err
		}
		if out.Plan, err = reviewer.sourcePlan(ctx, item); err != nil {
			return out, workspace.Unconfirmed(err)
		}
	case workspace.ActionInspect:
		item, err := reviews.Inspect(ctx, req.ProposalID, req.Digest)
		if err != nil {
			return out, err
		}
		if item.State == workspace.ReviewReady {
			changes, done, err := revisions.DatabaseChanges(ctx, tc, entry, item.Preview, item.Bases)
			if err != nil {
				return out, err
			}
			defer done()
			if err := tc.ReviewFileChanges(ctx, changes...); err != nil {
				return out, err
			}
			for _, c := range changes {
				out.Changes = append(out.Changes, c.Preview)
			}
		}
		if out.Plan, err = reviewer.sourcePlan(ctx, item); err != nil {
			return out, err
		}
	case workspace.ActionApply, workspace.ActionCancel:
		enter := func(dir string, paths []string) (func(), error) {
			return s.enterDatabaseReview(ctx, sess, profile, tc, origin, f, entry, dir, paths)
		}
		item, err := reviews.Decide(ctx, req.ProposalID, req.Digest, action == workspace.ActionApply, revisions.PublishDatabaseChanges(tc, entry, enter))
		if err != nil {
			return out, err
		}
		if out.Plan, err = reviewer.sourcePlan(ctx, item); err != nil {
			return out, workspace.Unconfirmed(err)
		}
	default:
		return out, fmt.Errorf("%w: a source proposal takes no %s", workspace.ErrUnavailable, action)
	}
	err = f.Guard(ctx, []string{entry.Key}, func() error { return nil })
	if action != workspace.ActionInspect {
		// The decision is saved, and source files may have changed.
		err = workspace.Unconfirmed(err)
	}
	return out, err
}

// enterDatabaseReview holds the chat's source gate while a person's approved
// changes are published, and records the files they replace.
func (s *Lifecycle) enterDatabaseReview(ctx context.Context, sess *wire.Session, profile string, tc tools.ToolContext, origin relation.Origin, f *workspace.Frame, entry workspace.Entry, dir string, paths []string) (_ func(), err error) {
	runner := s.Sessions.Runner
	recorder, ok := tc.Source.MutationRecorder.(*checkpointcontrol.Capture)
	if runner == nil || !ok || recorder == nil {
		return nil, workspace.ErrUnavailable
	}
	unlock, ok := runner.Execution.TryIdleMutation(sess.ID)
	if !ok {
		return nil, workspace.ErrBusy
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	current, err := s.SessionStore.Get(ctx, sess.ID)
	if err != nil {
		return nil, workspace.Unreadable(err)
	}
	if current == nil || current.ProjectID != sess.ProjectID || current.Mode == wire.SessionModeAsk || current.ParentSessionID != "" || current.OwnerPersonID != sess.OwnerPersonID {
		return nil, workspace.ErrStale
	}
	actor, err := s.Sessions.Profiles.PromptToolProfile(ctx, current)
	if err != nil {
		return nil, workspace.Unreadable(err)
	}
	anchors, err := history.DatabaseCommandAnchors(ctx, s.TranscriptStore, sess.ID, actor, origin)
	if err != nil {
		return nil, workspace.Unreadable(err)
	}
	if actor != profile || len(anchors) == 0 {
		return nil, workspace.ErrStale
	}
	// Resolving the active checkpoint root may validate a bound Git worktree.
	store, err := recorder.ForSession(ctx, sess.ID)
	if err != nil {
		return nil, workspace.Unreadable(err)
	}
	if store == nil {
		return nil, workspace.ErrUnavailable
	}
	err = f.Guard(ctx, []string{entry.Key}, func() error {
		return workspace.Unreadable(recorder.Capture.CaptureReviewed(ctx, store, sess.ID, anchors, entry.RootID(), dir, paths))
	})
	if err != nil {
		return nil, err
	}
	return unlock, nil
}
