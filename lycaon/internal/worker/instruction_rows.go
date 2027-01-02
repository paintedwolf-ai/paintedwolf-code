package worker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const insertInstructionRow = "instructions.insert"

// preparedInstruction is an instruction as a commit record keeps it. Task is
// the job of the round that it starts.
type preparedInstruction struct {
	// Agent is the agent that does the work, which the row may leave out.
	Agent  string                    `json:"agent"`
	Plan   workerops.InstructionPlan `json:"plan"`
	Task   *api.WorkerTask           `json:"task,omitempty"`
	Host   storedTaskHost            `json:"host,omitzero"`
	Review *storedReview             `json:"review,omitempty"`
}

func decodeInstruction(r recordrelations.WriteRequest) (preparedInstruction, error) {
	var p preparedInstruction
	if len(r.Prepared) == 0 {
		return p, fmt.Errorf("%w: instruction %d", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	if err := json.Unmarshal(r.Prepared, &p); err != nil {
		return p, fmt.Errorf("%w: instruction %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	if p.Agent == "" || p.Plan.WorkerID == "" || p.Plan.Starts != (p.Task != nil) {
		return p, fmt.Errorf("%w: instruction %d is incomplete", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	if p.Task != nil {
		task := p.Host.restore(*p.Task)
		p.Task = &task
	}
	return p, nil
}

// instructionArgs states an instruction for the rules that judge it. A column
// left out or NULL is left out.
func instructionArgs(r recordrelations.WriteRequest) (map[string]any, error) {
	args := map[string]any{}
	for _, column := range []string{"worker_id", "text", "goal", "agent_type"} {
		text, err := workerRowText(r, column)
		if err != nil {
			return nil, err
		}
		if text = strings.TrimSpace(text); text != "" {
			args[column] = text
		}
	}
	return args, nil
}

// instruct decides what one instruction does and completes the round it starts.
// starting holds the workers that the same commit gives a new round before it.
func (p WorkerRowPreparer) instruct(ctx context.Context, c recordcommits.Commit, r recordrelations.WriteRequest, starting map[string]bool) (preparedInstruction, error) {
	var out preparedInstruction
	args, err := instructionArgs(r)
	if err != nil {
		return out, err
	}
	for _, column := range []string{"worker_id", "text"} {
		if args[column] == nil {
			return out, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": "missing_required"}}
		}
	}
	if err := p.Rows.guard.Instruct(ctx, c.SessionID, args); err != nil {
		return out, err
	}
	in := workerops.Instruction{
		CallerProfile: p.Tool.ProfileID(), AskMode: p.Tool.Source.AskMode, Observed: observedRound(p.Tool),
		Worker: stringArg(args["worker_id"]), Instructions: stringArg(args["text"]),
		Goal: stringArg(args["goal"]), AgentType: stringArg(args["agent_type"]),
	}
	ops, actor := p.Rows.rounds.Ops, rowActor(c)
	plan, w, err := ops.PlanInstruction(ctx, actor, in)
	if err != nil {
		return out, p.Rows.instructionRefusal(ctx, p.Tool, w.Name, in, err)
	}
	if starting[w.ID] {
		if plan, err = ops.FollowsInstruction(ctx, actor, plan); err != nil {
			return out, p.Rows.instructionRefusal(ctx, p.Tool, w.Name, in, err)
		}
	}
	if plan.Starts {
		if err := p.withinSpendLimit(); err != nil {
			return out, err
		}
	}
	out.Plan, out.Agent = plan, cmp.Or(plan.AgentType, w.AgentType)
	if err := p.judgeInstruction(ctx, c.SessionID, args, out); err != nil {
		return out, err
	}
	if !plan.Starts {
		return out, nil
	}
	row := fmt.Sprintf("%s/%d/%d", c.OperationID, c.Position, r.Position)
	task, review, err := p.Rows.rounds.Prepare(ctx, p.Tool, w, plan, row)
	if err != nil {
		return out, p.Rows.instructionRefusal(ctx, p.Tool, w.Name, in, err)
	}
	starting[w.ID] = true
	out.Task, out.Host = &task, hostOf(task)
	if review != nil {
		out.Review = &storedReview{Binding: review.Binding, RunRevision: review.RunRevision}
	}
	return out, nil
}

// judgeInstruction has the rules judge the instruction by the worker that it is
// for. One that begins a round is also judged as a start of the agent that the
// round has, so it brings about nothing that a start may not.
func (p WorkerRowPreparer) judgeInstruction(ctx context.Context, sessionID string, args map[string]any, in preparedInstruction) error {
	judged := []string{insertInstructionRow}
	if in.Plan.Starts {
		judged = append(judged, insertWorkerRow)
	}
	return p.judge(ctx, sessionID, args, in.Agent, judged...)
}

// judge asks the rules about the operations as acts on a worker of the agent.
func (p WorkerRowPreparer) judge(ctx context.Context, sessionID string, args map[string]any, agent string, operations ...string) error {
	row := maps.Clone(args)
	row["agent_type"] = agent
	for _, id := range operations {
		op, ok := recordrelations.OperationNamed(id)
		if !ok {
			return fmt.Errorf("the operation %s is not declared", id)
		}
		if err := p.Rows.guard.Rules(ctx, sessionID, op, row); err != nil {
			return err
		}
	}
	return nil
}

// observedRound reads the worker roster that the turn was compiled with.
func observedRound(tctx tools.ToolContext) func(string) (workerops.RoundCheck, int64) {
	roster := tctx.Turn.TurnWorkerRoster
	return func(worker string) (workerops.RoundCheck, int64) {
		if roster.Unreadable || !roster.Known {
			return workerops.RoundCheckUnreadable, 0
		}
		if round, ok := roster.Rounds[worker]; ok {
			return workerops.RoundCheckExact, round
		}
		return workerops.RoundCheckAbsent, 0
	}
}

func (w *WorkerRows) instructionRefusal(ctx context.Context, tctx tools.ToolContext, worker string, in workerops.Instruction, err error) error {
	if worker == "" {
		worker = in.Worker
	}
	reject := instructionReject(ctx, worker, in.AgentType, err)
	if w.rounds.Lanes == nil {
		return reject
	}
	return w.rounds.Lanes.nameMismatch(ctx, tctx, err, reject)
}

func instructionReject(ctx context.Context, worker, agent string, err error) error {
	var tooLarge *workerrecords.MessageTooLargeError
	if errors.As(err, &tooLarge) {
		return toolrejection.WorkerMessageTooLarge("text", tooLarge.Bytes, tooLarge.Cap)
	}
	return ToolRejectFromError(ctx, insertInstructionRow, worker, agent, err)
}

// instruct records a prepared instruction.
func (w *WorkerRows) instruct(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, r recordrelations.WriteRequest) (recordcommits.RowResult, error) {
	p, err := decodeInstruction(r)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	id, _ := r.ID.(string)
	var job *workerops.RoundJob
	if p.Task != nil {
		var review *reviewcoverage.Reservation
		if p.Review != nil {
			review = &reviewcoverage.Reservation{Binding: p.Review.Binding, RunRevision: p.Review.RunRevision}
		}
		job = w.rounds.job(*p.Task, review)
	}
	op := workerrecords.Op{ID: fmt.Sprintf("instructions:%s:%s/%d/%d", c.SessionID, c.OperationID, c.Position, r.Position)}
	receipt, err := w.rounds.Ops.InstructTx(ctx, tx, rowActor(c), op, id, p.Plan, job, r.Copied)
	if err != nil {
		return recordcommits.RowResult{}, instructionReject(ctx, p.Plan.Worker, p.Plan.AgentType, err)
	}
	facts, err := literaljson.Marshal(receipt)
	if err != nil {
		return recordcommits.RowResult{}, fmt.Errorf("encode instruction outcome: %w", err)
	}
	return recordcommits.RowResult{RowID: id, Changed: true, Outcome: string(receipt.Outcome), Round: receipt.Round, JobID: receipt.JobID, Facts: facts}, nil
}

// instructed follows up a recorded instruction: the queue runs the new round, or
// the worker reads the message sooner.
func (w *WorkerRows) instructed(ctx context.Context, c recordcommits.Commit, row recordcommits.RowResult) {
	var receipt workerops.Receipt
	if err := json.Unmarshal(row.Facts, &receipt); err != nil {
		slog.WarnContext(ctx, "instruction was not followed up", "component", "worker_rows", "job_id", row.JobID, "error", err)
		return
	}
	if receipt.Outcome == api.WorkerInstructOutcomeStarted {
		w.queue.PublishEnqueued(ctx, receipt.JobID)
	}
	w.rounds.Ops.Instructed(ctx, receipt)
}

func rowDigest(args any, row string) (string, error) {
	raw, err := literaljson.Marshal(args)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(raw, "\x00"+row...))
	return fmt.Sprintf("%x", sum[:]), nil
}
