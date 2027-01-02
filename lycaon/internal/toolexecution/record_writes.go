package toolexecution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/rowsecrets"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordWrites is what the calls of an executor make record relations writable with.
type RecordWrites struct {
	Store *recordcommits.Store
	// Preparers make the preparer of a tool call, by service.
	Preparers map[string]func(tools.ToolContext) recordcommits.Preparer
	// Minters allocate the IDs of the relations whose service numbers its own
	// rows. The others get a UUID.
	Minters map[recordrelations.Name]func(ctx context.Context, sessionID string) (int64, error)
	// Existing name the rows that a session has in a relation, for a statement
	// that found none to change.
	Existing map[recordrelations.Name]func(ctx context.Context, sessionID string) (string, error)
	// Profiles says what the call's profile may write.
	Profiles recordaccess.Profiles
	// Current brings a tool call's context to the folders that its project has now.
	Current func(context.Context, tools.ToolContext) (tools.ToolContext, error)
	// Shape refuses a row whose columns do not take what was written in them.
	Shape func(ctx context.Context, sessionID string, r recordrelations.WriteRequest) error
	// Rules asks the rules of the posture, the workflow and the project about one
	// row. Without it no row is written.
	Rules func(ctx context.Context, sessionID string, op recordrelations.WriteOperation, row map[string]any) error
	// Relations replaces the compiled catalog. Production leaves it nil.
	Relations []recordrelations.Relation
	// Settled hears what became of the work that a tool call left for its end.
	Settled func(context.Context, tools.ToolContext, []recordcommits.Record) error
}

// SetWrites makes record relations writable for the calls that run here.
func (r *Records) SetWrites(writes RecordWrites) { r.writes = writes }

// bind gives a call the host of its record writes. A command's program reports
// them in a result of its own, because it can outlast the call.
func (r *Records) bind(tool string, args map[string]any, tc *tools.ToolContext) {
	call := *tc
	tc.Host.RecordRequests = r.serve(tool, args, call)
	tc.Host.RecordRequestsInto = func(out *tools.ToolInvocationOut) *shell.RecordRequestHost {
		program := call
		program.Effects.Out = out
		return r.serve(tool, args, program)
	}
}

// serve is the host of the record writes of a call. What a row still changes in
// files after the command is reviewed as a change of that call.
func (r *Records) serve(tool string, args map[string]any, tc tools.ToolContext) *shell.RecordRequestHost {
	if r.writes.Store == nil {
		return nil
	}
	tc.Files.FileChangeReview, tc.Files.FileChangeAsks = r.Boundary.fileChangeReviews(tool, args, tc)
	return r.requests(tc)
}

// requests is the host of the record writes that one tool call asks for.
// The entry point that runs the SQL adds what kind of execution it is.
func (r *Records) requests(tc tools.ToolContext) *shell.RecordRequestHost {
	session := strings.TrimSpace(tc.Identity.SessionID)
	if r.writes.Store == nil || session == "" {
		return nil
	}
	host := &shell.RecordRequestHost{
		Store: r.writes.Store, Relations: r.writes.Relations, SessionID: session, Principal: session, Mode: writeMode(tc),
		IDMinter: func(ctx context.Context, relation, _ string) (any, error) {
			if mint := r.writes.Minters[recordrelations.Name(relation)]; mint != nil {
				return mint(ctx, session)
			}
			id, err := uuid.NewV7()
			return id.String(), err
		},
		Admission: func() recordcommits.Admission {
			c := &recordCommit{r: r, tc: tc}
			return recordcommits.Admission{Screen: c.screen, Admit: c.admit, Approve: c.approve}
		},
		Applied: func(record recordcommits.Record) { noteWrites(tc.Effects.Out, record) },
		Ended:   func(record recordcommits.Record) { noteEnd(tc.Effects.Out, record) },
		Unmatched: func(ctx context.Context, w shell.UnmatchedWrite) {
			writes := guidance.RowWrites{Relation: w.Relation, Write: w.ID, Unmatched: w.Form}
			if !w.Staged {
				writes.Existing = r.existing(ctx, w.Relation, session)
			}
			noteRowWrites(tc.Effects.Out, writes)
		},
		OnOutcomeNotices: func(res recordcommits.CallOutcomeNoticesResult) {
			attachOutcomeNotices(tc, res)
		},
	}
	if r.writes.Settled != nil {
		host.Settled = func(ctx context.Context, records []recordcommits.Record) error {
			return r.writes.Settled(ctx, tc, records)
		}
	}
	return host
}

// existing names the rows of a relation. The query for them, which is always
// stated, is enough when they cannot be read.
func (r *Records) existing(ctx context.Context, relation recordrelations.Name, session string) string {
	read := r.writes.Existing[relation]
	if read == nil {
		return ""
	}
	rows, err := read(ctx, session)
	if err != nil {
		slog.WarnContext(ctx, "rows for an unmatched write were not read", "component", "record_writes", "relation", string(relation), "error", err)
		return ""
	}
	return rows
}

// noteWrites states which relations a commit wrote in and what it did for the
// plan.
func noteWrites(out *tools.ToolInvocationOut, record recordcommits.Record) {
	if out == nil {
		return
	}
	for _, req := range record.EndRequests {
		if req.Relation == recordrelations.Landings {
			out.MarkPendingLanding()
			break
		}
	}
	countRows(out, record.Key, "commit", record.CommitOutcome)
	notePlanProgress(out, record)
	if !record.Changed() {
		return
	}
	noteRows(out, record.CommitRequests, record.CommitOutcome)
}

// countRows states how many rows of each relation one part of a commit changed
// and how many already held what was asked for.
func countRows(out *tools.ToolInvocationOut, key recordcommits.Key, half string, part *recordcommits.Outcome) {
	if part == nil || part.Status != recordcommits.StatusApplied && part.Status != recordcommits.StatusUnchanged {
		return
	}
	var counts []guidance.RowWrites
	for _, row := range part.Rows {
		i := slices.IndexFunc(counts, func(c guidance.RowWrites) bool { return c.Relation == row.Relation })
		if i < 0 {
			i = len(counts)
			counts = append(counts, guidance.RowWrites{Relation: row.Relation, Write: fmt.Sprintf("%s/%d/%s", key.OperationID, key.Position, half)})
		}
		if row.Changed {
			counts[i].Changed++
		} else {
			counts[i].Same++
		}
	}
	noteRowWrites(out, counts...)
}

func noteRowWrites(out *tools.ToolInvocationOut, writes ...guidance.RowWrites) {
	if out == nil {
		return
	}
	out.WithLock(func(out *tools.ToolInvocationOut) { out.Facts = out.Facts.WithRowWrites(writes...) })
}

// noteRows states which relations one part of a commit wrote in, and by which
// operations. Apply returns one result for each request, in order.
func noteRows(out *tools.ToolInvocationOut, requests []recordrelations.WriteRequest, part *recordcommits.Outcome) {
	if part == nil || part.Status != recordcommits.StatusApplied {
		return
	}
	for i := range part.Rows {
		if part.Rows[i].Changed {
			out.RecordWritten(string(part.Rows[i].Relation))
			if i < len(requests) {
				out.RecordOperation(requests[i].Operation)
				noteWorkerStart(out, requests[i].Operation, part.Rows[i])
				noteCoordinatorNote(out, part.Rows[i])
			}
			row := part.Rows[i]
			out.WithLock(func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithResultWorkers(row.ResultWorker).WithScratchWorkers(row.ScratchWorker)
			})
		}
	}
}

// noteWorkerStart states the worker that a row gave a round. An instruction to a
// worker that still works joins its round and starts none.
func noteWorkerStart(out *tools.ToolInvocationOut, operation string, row recordcommits.RowResult) {
	op, _ := recordrelations.OperationNamed(operation)
	joins := op.Is(recordrelations.FactContinuesWorker) && row.Outcome != string(recordrelations.InstructStarted)
	if row.JobID == "" || joins || !recordrelations.InvocationClassesOf(operation).StartsRound {
		return
	}
	started := api.WorkerDispatch{WorkerID: row.JobID}
	var facts struct {
		Worker         string `json:"worker"`
		AgentType      string `json:"agent_type"`
		ChildSessionID string `json:"child_session_id"`
		Waiting        bool   `json:"waiting"`
	}
	if json.Unmarshal(row.Facts, &facts) == nil {
		started.Label, started.AgentType, started.ChildSessionID, started.Waiting = facts.Worker, facts.AgentType, facts.ChildSessionID, facts.Waiting
	}
	out.RecordWorkerStart(started)
}

// noteCoordinatorNote states a note that a worker left for its coordinator. One
// to a worker carries no such fact.
func noteCoordinatorNote(out *tools.ToolInvocationOut, row recordcommits.RowResult) {
	var note api.CoordinatorNote
	if row.Relation == recordrelations.Notes && len(row.Facts) > 0 && json.Unmarshal(row.Facts, &note) == nil {
		out.RecordNote(note)
	}
}

// noteEnd states what the end part of a commit wrote and what it did to the turn.
func noteEnd(out *tools.ToolInvocationOut, record recordcommits.Record) {
	part := record.EndOutcome
	if out == nil || part == nil || part.Status != recordcommits.StatusApplied {
		return
	}
	countRows(out, record.Key, "end", part)
	noteRows(out, record.EndRequests, part)
	for i, request := range record.EndRequests {
		if request.Turn == "" || i >= len(part.Rows) {
			continue
		}
		row := part.Rows[i]
		out.SetTurnEffect(tools.TurnEffect{Kind: request.Turn, Operation: request.Operation, RowID: row.RowID, JobID: row.JobID})
	}
}

// notePlanProgress states what a commit did for the plan, for the
// turn that follows.
func notePlanProgress(out *tools.ToolInvocationOut, record recordcommits.Record) {
	part := record.CommitOutcome
	if part == nil || part.Status != recordcommits.StatusApplied && part.Status != recordcommits.StatusUnchanged {
		return
	}
	for _, row := range part.Rows {
		switch row.Relation {
		case recordrelations.Plan, recordrelations.PlanChecks, recordrelations.ResultAcknowledgements:
		default:
			continue
		}
		advanced := false
		switch row.Outcome {
		case string(progress.WriteCompleted):
			out.MarkPlanItemCompleted()
			advanced = true
		case string(progress.WriteStateChanged), string(progress.WriteAccounted):
			advanced = true
		}
		out.WithLock(func(out *tools.ToolInvocationOut) {
			out.Facts = out.Facts.WithWorkflowAdvanced(&advanced)
		})
	}
}

// attachOutcomeNotices records declared relation outcome notices collected at
// the end of a writing call onto the tool result's structured facts.
func attachOutcomeNotices(tc tools.ToolContext, res recordcommits.CallOutcomeNoticesResult) {
	if tc.Effects.Out == nil || res.State == recordcommits.OutcomeNoticesNone {
		return
	}
	notices := make([]guidance.RecordOutcomeNotice, len(res.Notices))
	for i, n := range res.Notices {
		notices[i] = guidance.RecordOutcomeNotice{Relation: n.Relation, RowID: n.RowID, Outcome: n.Outcome, Other: n.Other}
	}
	tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithRecordOutcomeNotices(notices...)
		if res.State == recordcommits.OutcomeNoticesUnknown {
			out.Facts = out.Facts.WithRecordOutcomesUnknown(res.UnknownRelations...)
		}
	})
}

// writeMode is the mode for record writes. A read scope is about files. A worker
// that has one still writes its records.
func writeMode(tc tools.ToolContext) recordrelations.WriteMode {
	return recordrelations.WriteModeFor(tc.Source.AskMode)
}

// recordCommit decides one commit of record writes. It keeps the folders that
// the call has now, and what a person has reviewed.
type recordCommit struct {
	r  *Records
	tc tools.ToolContext
	// requests are the ones that the acts stand for, as last prepared.
	requests []recordrelations.WriteRequest
	acts     []*policyAct
}

// screen replaces the secret values in the requests, for the checks, the card,
// the store and every reader alike, and tells the call where it did.
func (c *recordCommit) screen(ctx context.Context, requests []recordrelations.WriteRequest) error {
	if c.r.Secrets == nil {
		return nil
	}
	attribution := secretmatch.AskAttributionFrom(ctx)
	attribution.ProjectID, attribution.SessionID, attribution.RootSessionID = c.tc.Identity.ProjectID, c.tc.Identity.SessionID, c.tc.ChatSessionID()
	found, err := rowsecrets.Screen(secretmatch.WithAskAttribution(ctx, attribution), c.r.Secrets.secretMatcher, c.r.writes.Relations, requests)
	if out := c.tc.Effects.Out; out != nil && err == nil {
		out.WithLock(func(out *tools.ToolInvocationOut) { out.Facts = out.Facts.WithRowSecrets(found) })
	}
	return err
}

// admit judges the commit by the folders and profile that hold when it is
// asked, and returns preparers that work by the same ones.
func (c *recordCommit) admit(ctx context.Context, requests []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
	r := c.r
	tc, err := r.writes.Current(ctx, c.tc)
	if err != nil {
		return nil, err
	}
	c.tc = tc
	reach, err := recordaccess.Reach(ctx, tc, r.writes.Profiles)
	if err != nil {
		return nil, err
	}
	relations := r.writes.Relations
	if relations == nil {
		relations = recordrelations.All()
	}
	for _, request := range requests {
		i := slices.IndexFunc(relations, func(rel recordrelations.Relation) bool { return rel.Name == request.Relation })
		if i < 0 {
			return nil, fmt.Errorf("record write names unknown relation %q", request.Relation)
		}
		if err := reach.Refuses(relations[i], request, writeMode(tc)); err != nil {
			return nil, err
		}
		if r.writes.Shape != nil {
			if err := r.writes.Shape(ctx, tc.Identity.SessionID, request); err != nil {
				return nil, err
			}
		}
		if err := c.askRules(ctx, request); err != nil {
			return nil, err
		}
	}
	preparers := make(map[string]recordcommits.Preparer, len(r.writes.Preparers))
	for service, preparer := range r.writes.Preparers {
		preparers[service] = preparer(tc)
	}
	return preparers, nil
}

// askRules has the rules judge a request by its operation and its values. It
// runs for every declared operation, whatever its approval says, and before
// anything is prepared or shown to a person.
func (c *recordCommit) askRules(ctx context.Context, request recordrelations.WriteRequest) error {
	_, op, ok := recordrelations.OperationOf(c.r.writes.Relations, request)
	if !ok {
		return fmt.Errorf("record write names unknown operation %q", request.Operation)
	}
	if c.r.writes.Rules == nil {
		return toolpolicy.ErrRulesUnavailable
	}
	row := recordrelations.CloneRow(request.Before)
	if row == nil {
		row = map[string]any{}
	}
	maps.Copy(row, recordrelations.CloneRow(request.Values))
	return refusedRequest(request, c.r.writes.Rules(ctx, c.tc.Identity.SessionID, op, row))
}

// approve applies the person's approval rules to each request. The requests of
// one commit that need a person are one card, which accepts or declines all of
// them.
func (c *recordCommit) approve(ctx context.Context, requests []recordrelations.WriteRequest, answered recordcommits.Answered) error {
	r := c.r
	c.requests = requests
	if r.Boundary.Metadata.policy == nil {
		return nil
	}
	if c.acts == nil {
		if err := c.actsOf(ctx); err != nil {
			return err
		}
		call, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
		for _, approval := range call.wholeCallApprovals() {
			for _, act := range c.acts {
				act.answered = act.tc.Invocation.EntryTool
				r.Boundary.recordApproval(act, approval)
			}
		}
	}
	for _, act := range c.acts {
		if err := r.Boundary.judge(ctx, act); err != nil {
			return err
		}
	}
	return r.Boundary.reviewUntilSettled(ctx, c.acts, func(ctx context.Context, open []*policyAct) (bool, error) {
		approval, err := r.ask(ctx, c.tc, open)
		if err != nil || approval == "" {
			return err == nil, err
		}
		c.requests, err = answered(ctx, approval)
		return true, err
	})
}

// actsOf makes an act of each request that the rules can be about.
func (c *recordCommit) actsOf(ctx context.Context) error {
	r := c.r
	c.acts = []*policyAct{}
	for i, request := range c.requests {
		spec, op, ok := recordrelations.OperationOf(c.r.writes.Relations, request)
		if !ok {
			return fmt.Errorf("record write names unknown operation %q", request.Operation)
		}
		if op.Approval.Unjudged != "" {
			continue
		}
		tc := requestContext(c.tc)
		act := &policyAct{
			tool: op.ID, profileID: tc.ProfileID(), tc: &tc,
			refused: func(err error) error { return refusedRequest(request, err) },
			renew: func(ctx context.Context, act *policyAct) error {
				request := c.requests[i]
				does, err := c.r.writes.Store.Act(request)
				if err != nil {
					return err
				}
				act.args, act.tc.Source = does.Args, c.tc.Source
				act.tc.Invocation.Row = rowOperation(spec, op, request, does)
				return r.Boundary.stateContent(ctx, act, does.Files)
			},
		}
		if err := act.renew(ctx, act); err != nil {
			return err
		}
		c.acts = append(c.acts, act)
	}
	return nil
}

// rowOperation is the declared operation filled with the values of the request.
func rowOperation(spec *recordrelations.WriteSpec, op recordrelations.WriteOperation, request recordrelations.WriteRequest, act recordcommits.Act) *hitl.RowOperation {
	row := &hitl.RowOperation{
		Tier: op.Approval.Tier, Title: op.Approval.Title, Text: op.Approval.Describe(spec.Columns, request), IfWrong: op.Approval.IfWrong,
		ReleasedTools: op.ReleasedTools,
	}
	for _, file := range act.Files {
		row.Files = append(row.Files, hitl.NativePathTarget{Path: file.Path, Write: file.Write})
	}
	return row
}

// stateContent adds to an act what it does to the content of its files, and
// whether the running workflow or a review rule wants a person to see that.
func (b *Boundary) stateContent(ctx context.Context, act *policyAct, files []recordcommits.ActFile) error {
	files = slices.DeleteFunc(slices.Clone(files), func(file recordcommits.ActFile) bool { return file.Change == nil })
	if len(files) == 0 {
		return nil
	}
	row := act.tc.Invocation.Row
	placer := tools.NewFilePlacer(*act.tc)
	var changes []tools.FileChange
	var places []projectroot.FilePlaces
	for _, file := range files {
		before := tools.FileBefore{Exists: file.Change.Exists, Size: file.Change.Size, SHA256: file.Change.SHA256}
		if before.SHA256 == "" {
			before = tools.FileBeforeBytes(file.Change.Before, file.Change.Exists)
		}
		change := tools.ContentChange(*act.tc, file.Path, before, file.Change.After)
		changes, places = append(changes, change), append(places, placer.OfChange(ctx, change, file.Path))
		row.Content.FileChanges = append(row.Content.FileChanges, change.Preview)
	}
	if b.Approvals.contentReview == nil {
		return nil
	}
	action := proposedActionFromPolicy(b.preInvokePolicyContext(act.tool, act.profileID, act.args, *act.tc, act.confine))
	action.Invocation.Places = places
	// A review rule that names a tool holds for the rows that stand for it.
	for _, name := range append([]string{act.tool}, row.ReleasedTools...) {
		workflow, required, err := b.Approvals.contentReview.ReviewNeedForChanges(ctx, name, action, changes)
		if err != nil {
			return act.refuse(err)
		}
		if required {
			row.Content.ContentReview, row.Content.WorkflowReview = true, workflow
			break
		}
	}
	return nil
}

// requestContext is the tool call's context without what belongs to the command
// that ran the SQL.
func requestContext(tc tools.ToolContext) tools.ToolContext {
	tc.Invocation = tools.Invocation{ActionEntry: tc.Invocation.ActionEntry}
	tc.Execution = tools.InvocationExecution{}
	return tc
}

// ask puts the open acts on one card and returns it once a person approved it.
// It returns nothing when no act needed a card.
func (r *Records) ask(ctx context.Context, tc tools.ToolContext, open []*policyAct) (string, error) {
	reviews := make([]*hitl.PreparedApproval, 0, len(open))
	var first *policyAct
	for _, act := range open {
		_, err := r.Approvals.awaitApproval(hitl.WithApprovalPreparation(ctx), act.tool, act.args, act.tc, act.decision.Approval, act.confine)
		var review *hitl.PreparedApproval
		if errors.As(err, &review) {
			if first == nil {
				first = act
			}
			reviews = append(reviews, review)
			continue
		}
		if err != nil {
			return "", act.refuse(err)
		}
	}
	if len(reviews) == 0 {
		return "", nil
	}
	approval, err := r.reviewCommit(ctx, tc, reviews)
	return approval, first.refuse(err)
}

func (r *Records) reviewCommit(ctx context.Context, tc tools.ToolContext, reviews []*hitl.PreparedApproval) (string, error) {
	action, plan, decision, err := hitl.ComposeRowApprovals(tc.Identity.ToolCallID, reviews)
	if err != nil {
		return "", fmt.Errorf("compose the approval of a record commit: %w", err)
	}
	final, err := r.Approvals.raiseAndWaitToolApproval(ctx, buildComposedApprovalRaise(action, plan, decision, preparedPreInvokeCollection{reviews: reviews}, tc))
	if err != nil {
		return "", err
	}
	if !hitl.CheckpointAuthorizes(final) {
		return "", r.Approvals.declineErr(final)
	}
	for _, review := range reviews {
		recordAuthorizedCheckpoint(ctx, *review.Request.ProposedAction, final)
	}
	return final.CheckpointID, nil
}

// refusedRequest makes a decision of the approval one about the request. An
// error that decides nothing stays as it is.
func refusedRequest(r recordrelations.WriteRequest, err error) error {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return err
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data}
}
