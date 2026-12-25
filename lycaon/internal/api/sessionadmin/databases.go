package sessionadmin

import (
	"context"
	"errors"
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
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// databaseGone reports a database, review or worker that the request can no
// longer reach. Any other error means that it was not read.
func databaseGone(err error) bool {
	return workspace.Withdrawn(err) || errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale) || errors.Is(err, workspace.ErrBusy)
}

// databaseRefused reports a decision about the request, against the current
// state of the database, its rights or its sources.
func databaseRefused(err error) bool {
	var rejected *toolrejection.ToolReject
	var changed *native.ExecutionRevisionConflict
	if databaseGone(err) || errors.Is(err, native.ErrDatabaseDestinationScope) || errors.As(err, &rejected) || errors.As(err, &changed) {
		return true
	}
	switch shell.Kind(err) {
	case shell.ReadOnly, shell.Unsupported, shell.Syntax, shell.UnknownObject, shell.UnknownName, shell.AttachRefused, shell.Missing, shell.Stale, shell.ReviewDenied, shell.EditRefused, shell.Admission, shell.AlreadyPublished, shell.BudgetExceeded,
		shell.RecordsReadOnly, shell.RecordsFilterRequired, shell.RecordsNotAvailable, shell.RecordsCopyRefused, shell.RecordsCoded:
		return true
	case shell.Recovery, shell.Execution, shell.Uncertain, shell.Interrupted:
	}
	return false
}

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
	if len(item.Intent.Rename) == 0 {
		op = "retarget"
	}
	return wire.DatabasePlan{ProposalID: item.Intent.PlanID, Digest: item.Digest, Operation: op, State: item.State, Reason: item.Reason, Files: len(item.Bases)}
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

func writePlan(c workspace.WriteChallenge, state string) wire.DatabasePlan {
	plan := wire.DatabasePlan{ProposalID: c.ID, Digest: c.Digest, Operation: "SQL", State: state, Generation: c.Generation, ParameterCount: c.Parameters}
	for _, impact := range c.Impacts {
		plan.Impacts = append(plan.Impacts, wire.DatabaseImpact{
			Table:         impact.Table,
			Effect:        impact.Effect,
			ExistingRows:  impact.Rows,
			ResultingRows: impact.ResultingRows,
		})
	}
	if c.Review != nil {
		plan.Files = len(c.Review.FileChanges)
		plan.Review = stagedReviewPlan(c.Review)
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
	if !ro {
		pending, err := f.PendingWrites(ctx, e, m.Generation, budget)
		if err != nil {
			return row, err
		}
		for _, challenge := range pending {
			row.Plans = append(row.Plans, writePlan(challenge, "approval"))
		}
	}
	reviews, err := f.Reviews(e.Key, budget, nil)
	if err != nil {
		return row, err
	}
	defer reviews.Close()
	items, err := reviews.List(ctx)
	if err != nil {
		return row, err
	}
	for _, item := range items {
		row.Plans = append(row.Plans, databasePlan(item))
	}
	return row, nil
}

func listDatabases(ctx context.Context, f *workspace.Frame, budget projectpaths.DatabaseBudget) ([]wire.SessionDatabase, error) {
	var rows []wire.SessionDatabase
	var keys []string
	for _, e := range f.Entries() {
		row, err := listDatabase(ctx, f, e, budget)
		// A database that left this chat, or whose folder is being moved, has
		// nothing to list. Any other failure would hide what waits for review.
		if workspace.Withdrawn(err) || errors.Is(err, workspace.ErrBusy) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
		keys = append(keys, e.Key)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return rows, f.Guard(ctx, keys, func() error { return nil })
}

func (s *Lifecycle) HandleListSessionDatabases(w http.ResponseWriter, r *http.Request) {
	sess, profile, ok := s.databaseChat(w, r)
	if !ok {
		return
	}
	ctx := sandbox.WithSessionID(r.Context(), sess.ID)
	out := wire.SessionDatabases{}
	w.Header().Set("Cache-Control", "no-store")
	f, err := s.Sessions.Workspace.DatabaseFrame(ctx, sess, profile)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if f == nil {
		httpio.WriteJSON(w, http.StatusOK, out)
		return
	}
	budget, err := databaseBudget()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if out.Entries, err = listDatabases(ctx, f, budget); err != nil {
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
	if databaseRefused(err) {
		s.responses.Fail(w, wire.ApiErrorCodeNotFound, "proposal unavailable or changed")
		return
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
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
	if err := errors.Join(err, tc.Host.DatabasesUnread); err != nil {
		return out, err
	}
	f := tc.Host.Databases
	if f == nil || tc.Source.ReadOnly || tc.Source.AskMode {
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
			return out, err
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
		if len(history.DatabaseCommandAnchors(ctx, s.TranscriptStore, sess.ID, tc.Identity.Agent, origin)) == 0 {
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
			anchors := history.DatabaseCommandAnchors(ctx, s.TranscriptStore, sess.ID, actor, origin)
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
