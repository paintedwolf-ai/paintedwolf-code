package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
)

// RecordWrites is what the calls of an executor make record relations writable with.
type RecordWrites struct {
	Store *recordcommits.Store
	// Preparers make the preparer of a tool call, by service.
	Preparers map[string]func(tools.ToolContext) recordcommits.Preparer
	// Profiles says what the call's profile may write.
	Profiles recordaccess.Profiles
	// Current brings a tool call's context to the folders that its project has now.
	Current func(context.Context, tools.ToolContext) (tools.ToolContext, error)
	// Relations replaces the compiled catalog. Production leaves it nil.
	Relations []recordrelations.Relation
}

// SetWrites makes record relations writable for the calls that run here.
func (r *Records) SetWrites(writes RecordWrites) { r.writes = writes }

// requests is the host of the record writes that one tool call asks for.
// The entry point that runs the SQL adds what kind of execution it is.
func (r *Records) requests(tc tools.ToolContext) *shell.RecordRequestHost {
	session := strings.TrimSpace(tc.Identity.SessionID)
	if r.writes.Store == nil || session == "" {
		return nil
	}
	host := &shell.RecordRequestHost{
		Store: r.writes.Store, Relations: r.writes.Relations, SessionID: session, Principal: session, Mode: writeMode(tc),
		IDMinter: func(context.Context, string, string) (any, error) {
			id, err := uuid.NewV7()
			return id.String(), err
		},
		Admission: func() recordcommits.Admission {
			c := &recordCommit{r: r, tc: tc}
			return recordcommits.Admission{Admit: c.admit, Approve: c.approve}
		},
	}
	return host
}

// collectOutcomeNotices gathers declared relation outcome notices across all
// record commits settled for this tool call (sqlite3, Python, or End) and
// records them on the tool result's structured facts.
func (r *Records) collectOutcomeNotices(ctx context.Context, tc tools.ToolContext) {
	if r == nil || r.writes.Store == nil || tc.Effects.Out == nil {
		return
	}
	sessionID := strings.TrimSpace(tc.Identity.SessionID)
	toolCallID := strings.TrimSpace(tc.Identity.ToolCallID)
	if sessionID == "" || toolCallID == "" {
		return
	}
	res := r.writes.Store.CallOutcomeNotices(context.WithoutCancel(ctx), sessionID, toolCallID)
	if res.State == recordcommits.OutcomeNoticesNone {
		return
	}
	var facts []guidance.RecordOutcomeNotice
	if len(res.Notices) > 0 {
		facts = make([]guidance.RecordOutcomeNotice, len(res.Notices))
		for i, n := range res.Notices {
			facts[i] = guidance.RecordOutcomeNotice{
				Relation: string(n.Relation),
				RowID:    n.RowID,
				Outcome:  n.Outcome,
			}
		}
	}
	var unknownRels []string
	if res.State == recordcommits.OutcomeNoticesUnknown && len(res.UnknownRelations) > 0 {
		unknownRels = make([]string, len(res.UnknownRelations))
		for i, rel := range res.UnknownRelations {
			unknownRels[i] = string(rel)
		}
	}
	tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		if len(facts) > 0 {
			out.Facts = out.Facts.WithRecordOutcomeNotices(facts...)
		}
		if res.State == recordcommits.OutcomeNoticesUnknown {
			out.Facts = out.Facts.WithRecordOutcomeNoticesUnknown(unknownRels...)
		}
	})
}

// writeMode is the mode for record writes. A read scope is about files. A worker
// that has one still writes its records.
func writeMode(tc tools.ToolContext) recordrelations.WriteMode {
	if tc.Source.AskMode {
		return recordrelations.WriteModeAsk
	}
	return recordrelations.WriteModeNormal
}

// recordCommit decides one commit of record writes. It keeps the folders that
// the call has now, and what a person has reviewed.
type recordCommit struct {
	r    *Records
	tc   tools.ToolContext
	acts []*policyAct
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
	}
	preparers := make(map[string]recordcommits.Preparer, len(r.writes.Preparers))
	for service, preparer := range r.writes.Preparers {
		preparers[service] = preparer(tc)
	}
	return preparers, nil
}

// approve applies the person's approval rules to each request as the tool call
// it stands for. The requests of one commit that need a person are one card,
// which accepts or declines all of them.
func (c *recordCommit) approve(ctx context.Context, requests []recordrelations.WriteRequest, answered func(context.Context, string) error) error {
	r := c.r
	if r.Boundary.Metadata.policy == nil {
		return nil
	}
	if c.acts == nil {
		if err := c.actsOf(requests); err != nil {
			return err
		}
	}
	c.moveActs()
	for _, act := range c.acts {
		if err := r.Boundary.judge(ctx, act); err != nil {
			return err
		}
	}
	return r.Boundary.reviewUntilSettled(ctx, c.acts, func(ctx context.Context, open []*policyAct) error {
		approval, err := r.ask(ctx, c.tc, open)
		if err != nil || approval == "" {
			return err
		}
		if err := answered(ctx, approval); err != nil {
			return err
		}
		c.moveActs()
		return nil
	})
}

// actsOf names the tool call that each request stands for, if any.
func (c *recordCommit) actsOf(requests []recordrelations.WriteRequest) error {
	c.acts = []*policyAct{}
	for _, request := range requests {
		tool, args, err := c.r.writes.Store.Act(request)
		if err != nil {
			return err
		}
		if tool == "" {
			continue
		}
		tc := requestContext(c.tc, tool)
		c.acts = append(c.acts, &policyAct{
			tool: tool, profileID: tc.ProfileID(), args: args, tc: &tc,
			refused: func(err error) error { return refusedRequest(request, err) },
		})
	}
	return nil
}

// moveActs gives the acts the folders that the call has now.
func (c *recordCommit) moveActs() {
	for _, act := range c.acts {
		act.tc.Source = c.tc.Source
	}
}

// requestContext is the tool call's context without what belongs to the command
// that ran the SQL.
func requestContext(tc tools.ToolContext, tool string) tools.ToolContext {
	entry := tc.Invocation.EntryTool
	tc.Invocation, tc.Execution = tools.Invocation{EntryTool: entry}, tools.InvocationExecution{}
	if contract, ok := toolcontract.Lookup(tool); ok {
		tc.Invocation.Contract = contract
	}
	return tc
}

// ask puts the open acts on one card and returns it once a person approved it.
// It returns nothing when no act needed a card.
func (r *Records) ask(ctx context.Context, tc tools.ToolContext, open []*policyAct) (string, error) {
	reviews := make([]*hitl.PreparedApproval, 0, len(open))
	for _, act := range open {
		_, err := r.Approvals.awaitApproval(hitl.WithApprovalPreparation(ctx), act.tool, act.args, act.tc, act.decision.Approval, act.confine)
		var review *hitl.PreparedApproval
		if errors.As(err, &review) {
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
	return approval, open[0].refuse(err)
}

func (r *Records) reviewCommit(ctx context.Context, tc tools.ToolContext, reviews []*hitl.PreparedApproval) (string, error) {
	first := reviews[0].Request.ProposedAction
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: first.Invocation.Tool, ToolCallID: tc.Identity.ToolCallID, ActionID: first.Invocation.ActionID},
		Scope:      first.Scope, Resources: first.Resources,
	}
	acts := make([]any, len(reviews))
	for i, review := range reviews {
		acts[i] = review.Request.ProposedAction.Invocation.Args
	}
	action.Invocation.Args = map[string]any{"requests": acts}
	plan, decision, err := hitl.ComposeActionApprovals(action, reviews)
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
