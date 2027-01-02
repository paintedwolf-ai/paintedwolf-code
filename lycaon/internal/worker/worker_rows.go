package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// startAdmission is what the queue decides about starts it does not commit
// itself.
type startAdmission interface {
	AdmitSession(ctx context.Context, sessionID string) (leave func(), err error)
	CheckStart(ctx context.Context, task api.WorkerTask, earlier []api.WorkerTask) error
	PublishEnqueued(ctx context.Context, jobID string)
}

// WorkerRows applies writes to the workers and instructions relations. One
// service admits a commit once, whichever of them it writes.
type WorkerRows struct {
	starts *WorkerStarts
	queue  startAdmission
	stops  StopDeps
	rounds *NextRounds
	guard  RowGuard
	// onStart hears about each started worker.
	onStart func(ctx context.Context, sessionID, agentType string)
}

// RowGuard applies what the host checks before a worker gets work.
type RowGuard struct {
	// Start judges a new worker. earlier are the workers that the same commit
	// starts before it.
	Start func(ctx context.Context, sessionID string, args map[string]any, earlier []api.WorkerTask) error
	// Instruct judges an instruction to an existing worker.
	Instruct func(ctx context.Context, sessionID string, args map[string]any) error
	// Rules asks the rules of the posture, the workflow and the project about an
	// operation with these columns.
	Rules func(ctx context.Context, sessionID string, op recordrelations.WriteOperation, row map[string]any) error
}

// NewWorkerRows binds the writes of workers and instructions to the services
// they run on, and to what the host checks before them.
func NewWorkerRows(starts StartDeps, stops StopDeps, queue *SQLQueue, rounds *NextRounds, guard RowGuard) *WorkerRows {
	return &WorkerRows{starts: &WorkerStarts{deps: starts, identity: starts.IdentityResolver()}, stops: stops, queue: queue, rounds: rounds, guard: guard}
}

// OnStart sets what hears about each started worker, by session and agent type.
func (w *WorkerRows) OnStart(notify func(ctx context.Context, sessionID, agentType string)) {
	w.onStart = notify
}

var (
	_ recordcommits.Service  = (*WorkerRows)(nil)
	_ recordcommits.Gated    = (*WorkerRows)(nil)
	_ recordcommits.Notified = (*WorkerRows)(nil)
	_ recordcommits.Preparer = WorkerRowPreparer{}
)

const (
	workerStarted = "started"
	workerQueued  = "queued"
	// workerStopping is a stopped worker whose round has yet to settle.
	workerStopping  = "stopping"
	workerWithdrawn = "withdrawn"

	insertWorkerRow = "workers.insert"
	stopWorkerRow   = "workers.stop"
	setWorkerAhead  = "workers.results_ahead"
)

// WorkerRowPreparer completes the starts that one tool call's rows ask for.
type WorkerRowPreparer struct {
	Rows *WorkerRows
	Tool tools.ToolContext
}

// Prepare completes each start and checks stop reasons before approval.
func (p WorkerRowPreparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	var earlier earlierStarts
	starting := map[string]bool{}
	for i, r := range requests {
		if r.Operation == insertInstructionRow {
			instruction, err := p.instruct(ctx, c, r, starting)
			if err != nil {
				return nil, rowRefusal(r, err)
			}
			if out[i], err = json.Marshal(instruction); err != nil {
				return nil, fmt.Errorf("encode prepared instruction: %w", err)
			}
			continue
		}
		if r.Operation == stopWorkerRow {
			if _, err := workerRowText(r, "stop_reason"); err != nil {
				return nil, rowRefusal(r, err)
			}
		}
		if r.Operation != insertWorkerRow {
			continue
		}
		start, err := p.prepare(ctx, c, r, earlier)
		if err != nil {
			return nil, rowRefusal(r, err)
		}
		if out[i], err = json.Marshal(start); err != nil {
			return nil, fmt.Errorf("encode prepared worker start: %w", err)
		}
		earlier = append(earlier, start)
	}
	return out, nil
}

// withinSpendLimit refuses new work in the last round before the spend limit.
func (p WorkerRowPreparer) withinSpendLimit() error {
	if p.Tool.Turn.SpendWindDown {
		return &toolrejection.ToolReject{Code: policycode.SpendLimitHoldsWorkers}
	}
	return nil
}

func (p WorkerRowPreparer) prepare(ctx context.Context, c recordcommits.Commit, r recordrelations.WriteRequest, earlier earlierStarts) (PreparedStart, error) {
	args, err := startArgs(r)
	if err != nil {
		return PreparedStart{}, err
	}
	if err := p.withinSpendLimit(); err != nil {
		return PreparedStart{}, err
	}
	if err := p.Rows.guard.Start(ctx, c.SessionID, args, earlier.tasks()); err != nil {
		return PreparedStart{}, err
	}
	req, err := newStartRequest(args, p.Tool)
	if err != nil {
		return PreparedStart{}, err
	}
	req.row = fmt.Sprintf("%s/%d/%d", c.OperationID, c.Position, r.Position)
	req.digest = fmt.Sprintf("%x", sha256.Sum256([]byte(req.digest+"\x00"+req.row)))
	req.workerID, _ = r.ID.(string)
	req.earlier = earlier
	if raw, ok := args["results_ahead"]; ok {
		n, ok := raw.(int64)
		if !ok || n < 0 {
			return PreparedStart{}, workerrecords.ErrInvalidResultsAhead
		}
		req.resultsAhead = &n
	}
	start, err := p.Rows.starts.Prepare(ctx, req)
	if err != nil {
		return start, err
	}
	if start.taken != nil {
		// A stored start keeps no view, and a commit that already ran is not prepared again.
		return PreparedStart{}, nameTaken(start.New.Name, start.taken)
	}
	if text, _ := args["agent_type"].(string); strings.TrimSpace(text) == "" {
		// The row named planned work, whose agent the rules have yet to judge.
		return start, p.judge(ctx, c.SessionID, args, start.Task.AgentType, insertWorkerRow)
	}
	return start, nil
}

// workerRowText preserves NULL as absence. A blob must never become an
// omitted argument or a different value after approval.
func workerRowText(r recordrelations.WriteRequest, column string) (string, error) {
	value := r.Values[column]
	if value == nil {
		return "", nil
	}
	text, ok := value.(string)
	if !ok || !utf8.ValidString(text) {
		return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": "expected_text"}}
	}
	return text, nil
}

// startArgs turns a row into the arguments of a start. A column left out
// or NULL is an argument left out.
func startArgs(r recordrelations.WriteRequest) (map[string]any, error) {
	row := r.Values
	args := map[string]any{}
	for _, column := range []string{"name", "agent_type", "shared_context", "workflow_work_id", "review_of"} {
		if row[column] != nil {
			text, err := workerRowText(r, column)
			if err != nil {
				return nil, err
			}
			args[column] = text
		}
	}
	if v := row["results_ahead"]; v != nil {
		args["results_ahead"] = v
	}
	for _, column := range []string{"brief", "scope", "files", "after_workers"} {
		if row[column] == nil {
			continue
		}
		text, err := workerRowText(r, column)
		if err != nil {
			return nil, err
		}
		var value any
		if json.Unmarshal([]byte(text), &value) != nil {
			return nil, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": "expected_json"}}
		}
		args[column] = value
	}
	return args, nil
}

// rowRefusal makes a decision about a start one about its row. An error that
// decides nothing stays as it is.
func rowRefusal(r recordrelations.WriteRequest, err error) error {
	if errors.Is(err, lifecycle.ErrStopping) {
		return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: recordcommits.ReasonStopped}
	}
	if code, data := policyRefusal(err); !code.IsZero() {
		return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: code, Data: data}
	}
	var reason recordrelations.WriteRefusalReason
	switch {
	case errors.Is(err, workerrecords.ErrWorkerNotFound):
		reason = recordrelations.ReasonWorkerNotFound
	case errors.Is(err, workerrecords.ErrInvalidResultsAhead):
		reason = recordrelations.ReasonInvalidResultsAhead
	default:
		return err
	}
	id, _ := r.Before["worker_id"].(string)
	return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: string(reason), RowID: id}
}

// policyRefusal returns the code and facts with which a tool or the policy
// before it refuses, or no code when err decides nothing.
func policyRefusal(err error) (policycode.Code, map[string]any) {
	if refusal, ok := guidance.RefusalFromError(err); ok {
		if len(refusal.Facts.Feedback) == 0 {
			return refusal.Code(), nil
		}
		return refusal.Code(), refusal.Facts.Feedback[0].Details
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Code, reject.Data
	}
	return policycode.Code{}, nil
}

// Act states the start or stop that a request stands for. Changing
// how far a worker runs ahead stands for neither.
func (w *WorkerRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	switch r.Operation {
	case insertInstructionRow:
		args, err := instructionArgs(r)
		if err != nil {
			return recordcommits.Act{}, rowRefusal(r, err)
		}
		if len(r.Prepared) > 0 {
			p, err := decodeInstruction(r)
			if err != nil {
				return recordcommits.Act{}, err
			}
			args["agent_type"] = p.Agent
		}
		return recordcommits.Act{Args: args}, nil
	case insertWorkerRow:
		args, err := startArgs(r)
		if err != nil {
			return recordcommits.Act{}, rowRefusal(r, err)
		}
		return recordcommits.Act{Args: args}, nil
	case stopWorkerRow:
		reason, err := workerRowText(r, "stop_reason")
		if err != nil {
			return recordcommits.Act{}, rowRefusal(r, err)
		}
		args := map[string]any{"worker": r.Before["name"]}
		if reason != "" {
			args["reason"] = reason
		}
		return recordcommits.Act{Args: args}, nil
	default:
		return recordcommits.Act{}, unknownWorkerOperation(r)
	}
}

func unknownWorkerOperation(r recordrelations.WriteRequest) error {
	return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: string(recordrelations.ReasonUnknownOperation)}
}

// Enter admits the commit against a stop of the session, and checks what the
// queue decides about each start. It waits for a landing that still changes the
// folder of an instructed worker. Copies for the new workers are made here,
// outside the transaction.
func (w *WorkerRows) Enter(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) (func(), error) {
	var instructed []string
	for _, r := range requests {
		if r.Operation != insertInstructionRow {
			continue
		}
		instruction, err := decodeInstruction(r)
		if err != nil {
			return nil, err
		}
		instructed = append(instructed, instruction.Plan.WorkerID)
	}
	release := func() {}
	if len(instructed) > 0 {
		release = w.rounds.Ops.HoldWorkers(instructed...)
	}
	admitted, err := w.queue.AdmitSession(ctx, c.SessionID)
	if err != nil {
		release()
		return nil, rowRefusal(requests[0], err)
	}
	var staged []PreparedStart
	var earlier []api.WorkerTask
	leave := func() {
		w.discardUnstarted(context.WithoutCancel(ctx), staged)
		admitted()
		release()
	}
	for _, r := range requests {
		task, err := preparedJob(r)
		if err == nil && task != nil {
			err = runstate.RefuseToolCall(toolcontract.ToolCommand, w.queue.CheckStart(ctx, *task, earlier))
			earlier = append(earlier, *task)
		}
		if err == nil && r.Operation == insertWorkerRow {
			var start PreparedStart
			if start, err = decodeStart(r); err == nil {
				err = w.stageHandover(ctx, start)
			}
			if err == nil {
				staged = append(staged, start)
			}
		}
		if err != nil {
			leave()
			return nil, rowRefusal(r, err)
		}
	}
	return leave, nil
}

// stageHandover makes the copies of a start, unless an earlier delivery of the
// commit already started it.
func (w *WorkerRows) stageHandover(ctx context.Context, start PreparedStart) error {
	if len(start.Handover) == 0 {
		return nil
	}
	if _, started, err := w.starts.deps.Tasks.ReadTask(ctx, start.Task.ID); err != nil || started {
		return err
	}
	return w.starts.stageHandover(ctx, start)
}

// discardUnstarted removes the copies of starts that were not committed.
func (w *WorkerRows) discardUnstarted(ctx context.Context, staged []PreparedStart) {
	for _, start := range staged {
		if len(start.Handover) == 0 {
			continue
		}
		if _, started, err := w.starts.deps.Tasks.ReadTask(ctx, start.Task.ID); err == nil && !started {
			w.starts.discardHandover(start)
		}
	}
}

// preparedJob is the job that a request adds, or nil when it adds none.
func preparedJob(r recordrelations.WriteRequest) (*api.WorkerTask, error) {
	switch r.Operation {
	case insertWorkerRow:
		start, err := decodeStart(r)
		return &start.Task, err
	case insertInstructionRow:
		instruction, err := decodeInstruction(r)
		return instruction.Task, err
	default:
		return nil, nil
	}
}

// Validate refuses a start that was never completed. What the records decide is
// decided when the rows are applied.
func (w *WorkerRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := preparedJob(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply starts the prepared workers and changes the updated ones.
func (w *WorkerRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		var err error
		switch r.Operation {
		case insertWorkerRow:
			out[i], err = w.start(ctx, tx, r)
		case insertInstructionRow:
			out[i], err = w.instruct(ctx, tx, c, r)
		case setWorkerAhead, stopWorkerRow:
			out[i], err = w.update(ctx, tx, c, r)
		default:
			err = unknownWorkerOperation(r)
		}
		if err != nil {
			return nil, rowRefusal(r, err)
		}
	}
	return out, nil
}

func (w *WorkerRows) start(ctx context.Context, tx *sql.Tx, r recordrelations.WriteRequest) (recordcommits.RowResult, error) {
	start, err := decodeStart(r)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	start.Copied = r.Copied
	round, err := w.starts.StartTx(ctx, tx, start)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	out := startOutcome(start, round)
	facts, err := json.Marshal(out)
	if err != nil {
		return recordcommits.RowResult{}, fmt.Errorf("encode worker start outcome: %w", err)
	}
	result := recordcommits.RowResult{RowID: out.WorkerID, Changed: true, Outcome: out.Outcome, Round: out.Round, JobID: out.JobID, Facts: facts, ResultWorker: start.Reviewed}
	if scope := start.Task.EffectiveScope(); scope.IsWrite() && projectroot.OnlyScratch(scope.Paths) {
		result.ScratchWorker = out.Worker
	}
	return result, nil
}

// update carries out the one operation that the statement was authorized for.
func (w *WorkerRows) update(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, r recordrelations.WriteRequest) (recordcommits.RowResult, error) {
	id, _ := r.Before["worker_id"].(string)
	op := workerrecords.Op{ID: fmt.Sprintf("workers:%s:%s/%d/%d", c.SessionID, c.OperationID, c.Position, r.Position)}
	out := recordcommits.RowResult{RowID: id}
	if r.Operation == setWorkerAhead {
		value := r.Values["results_ahead"]
		if value == r.Before["results_ahead"] {
			return out, nil
		}
		ahead, ok := value.(int64)
		if !ok {
			return out, workerrecords.ErrInvalidResultsAhead
		}
		if _, err := w.starts.deps.WorkerRecords.Within(tx).SetResultsAhead(ctx, rowActor(c), op, id, ahead); err != nil {
			return out, err
		}
		out.Changed = true
		return out, nil
	}
	reason, err := workerRowText(r, "stop_reason")
	if err != nil {
		return out, err
	}
	stop, err := w.stops.Workers.StopTx(ctx, tx, rowActor(c), op, id, reason)
	if err != nil {
		name, _ := r.Before["name"].(string)
		return out, ToolRejectFromError(ctx, stopWorkerRow, name, "", err)
	}
	if r.Copied && reason != "" {
		if err := w.starts.deps.WorkerRecords.Within(tx).MarkTextCopied(ctx, id); err != nil {
			return out, err
		}
	}
	out.Changed, out.JobID, out.Outcome = true, stop.JobID, workerStopping
	if stop.Withdrawn {
		out.Outcome = workerWithdrawn
	}
	return out, nil
}

// rowActor is the coordinator whose command made the commit.
func rowActor(c recordcommits.Commit) workerrecords.Actor {
	return sessionCoordinator(c.SessionID)
}

// Committed carries out what the rows recorded. Whatever it does not reach is
// found by itself: a claimer looks for pending jobs, a running worker reads its
// stop, and recovery settles a stopped round that nobody runs.
func (w *WorkerRows) Committed(ctx context.Context, c recordcommits.Commit, rows []recordcommits.RowResult) {
	for _, row := range rows {
		if row.Relation == recordrelations.Instructions {
			w.instructed(ctx, c, row)
			continue
		}
		if row.JobID == "" {
			continue
		}
		var err error
		if row.Outcome == workerStopping || row.Outcome == workerWithdrawn {
			err = w.cancelStopped(ctx, c, row)
		} else {
			err = w.announceStarted(ctx, c, row)
		}
		if err != nil {
			slog.WarnContext(ctx, "worker row was not followed up", "component", "worker_rows", "job_id", row.JobID, "outcome", row.Outcome, "error", err)
		}
	}
}

func (w *WorkerRows) cancelStopped(ctx context.Context, c recordcommits.Commit, row recordcommits.RowResult) error {
	stop, err := w.starts.deps.WorkerRecords.JobStop(ctx, row.JobID)
	if err != nil {
		return err
	}
	if stop == nil {
		return nil
	}
	_, err = w.stops.Cancel.CancelForSession(ctx, c.SessionID, row.JobID, stop.Reason)
	return err
}

func (w *WorkerRows) announceStarted(ctx context.Context, c recordcommits.Commit, row recordcommits.RowResult) error {
	w.queue.PublishEnqueued(ctx, row.JobID)
	if w.onStart == nil {
		return nil
	}
	task, ok, err := w.starts.deps.Tasks.ReadTask(ctx, row.JobID)
	if err != nil || !ok {
		return err
	}
	w.onStart(ctx, c.SessionID, task.AgentType)
	return nil
}

func decodeStart(r recordrelations.WriteRequest) (PreparedStart, error) {
	var p PreparedStart
	if len(r.Prepared) == 0 {
		return p, fmt.Errorf("%w: worker start %d", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	if err := json.Unmarshal(r.Prepared, &p); err != nil {
		return p, fmt.Errorf("%w: worker start %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return p, nil
}

// storedStart is a prepared start as a record keeps it. The API's worker task
// leaves out what clients may not see, so those fields stand beside it.
type storedStart struct {
	Task    api.WorkerTask           `json:"task"`
	Host    storedTaskHost           `json:"host"`
	Planned *PlannedWorker           `json:"planned,omitempty"`
	New     workerrecords.WorkerSpec `json:"new"`

	Subject  *workerrecords.ReviewSubject `json:"subject,omitempty"`
	Reviewed api.ResultWorkerState        `json:"reviewed,omitzero"`
	Review   *storedReview                `json:"review,omitempty"`
	Handover []scratch.HandoverEntry      `json:"handover,omitempty"`
	OpID     string                       `json:"op_id"`
}

type storedTaskHost struct {
	Prompt       string `json:"prompt"`
	ToolCallID   string `json:"tool_call_id"`
	ArgsDigest   string `json:"args_digest"`
	Root         string `json:"root,omitempty"`
	BaselinePath string `json:"baseline_path,omitempty"`
	OverlayPath  string `json:"overlay_path,omitempty"`

	WorkspaceRoots []api.WorkerJobRoot `json:"workspace_roots,omitempty"`
}

func hostOf(t api.WorkerTask) storedTaskHost {
	return storedTaskHost{
		Prompt: t.Prompt, ToolCallID: t.SourceCall.ID, ArgsDigest: t.SourceCall.ArgsDigest,
		Root: t.WorkspaceRoot, BaselinePath: t.WorkspaceBaselinePath, OverlayPath: t.WorkspaceOverlayPath,
		WorkspaceRoots: t.WorkspaceRoots,
	}
}

func (h storedTaskHost) restore(t api.WorkerTask) api.WorkerTask {
	t.Prompt, t.SourceCall.ID, t.SourceCall.ArgsDigest = h.Prompt, h.ToolCallID, h.ArgsDigest
	t.WorkspaceRoot, t.WorkspaceBaselinePath, t.WorkspaceOverlayPath = h.Root, h.BaselinePath, h.OverlayPath
	t.WorkspaceRoots = h.WorkspaceRoots
	return t
}

type storedReview struct {
	Binding     reviewcoverage.Binding `json:"binding"`
	RunRevision int64                  `json:"run_revision"`
}

// MarshalJSON stores the complete start.
func (p PreparedStart) MarshalJSON() ([]byte, error) {
	t := p.Task
	out := storedStart{
		Task: t, Planned: p.Planned, New: p.New, Subject: p.Subject, Reviewed: p.Reviewed, Handover: p.Handover, OpID: p.opID,
		Host: hostOf(t),
	}
	if p.Review != nil {
		out.Review = &storedReview{Binding: p.Review.Binding, RunRevision: p.Review.RunRevision}
	}
	return json.Marshal(out)
}

// UnmarshalJSON restores a start and refuses a field it does not know, so no
// part of an approved start is dropped.
func (p *PreparedStart) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var in storedStart
	if err := dec.Decode(&in); err != nil {
		return err
	}
	if in.Task.ID == "" || strings.TrimSpace(in.OpID) == "" {
		return errors.New("prepared worker start is incomplete")
	}
	*p = PreparedStart{
		Task: in.Host.restore(in.Task), Planned: in.Planned, New: in.New, Subject: in.Subject, Reviewed: in.Reviewed, Handover: in.Handover, opID: in.OpID,
	}
	if in.Review != nil {
		p.Review = &reviewcoverage.Reservation{Binding: in.Review.Binding, RunRevision: in.Review.RunRevision}
	}
	return nil
}
