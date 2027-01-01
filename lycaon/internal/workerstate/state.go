// Package workerstate derives a worker's roster state and the operations it
// admits from typed host facts. Admission, rejection recovery and orientation
// copy all read this one table, so they cannot disagree about what a worker
// in a given state allows.
package workerstate

import (
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// Reason qualifies a state. Working carries parked, approval and queued
// reasons; the other states carry what put the worker there.
type Reason string

const (
	ReasonNone         Reason = ""
	ReasonQueued       Reason = "queued"
	ReasonParked       Reason = "parked"
	ReasonApprovalWait Reason = "approval_wait"
	ReasonPrerequisite Reason = "prerequisite"
	ReasonRunPaused    Reason = "run_paused"
	ReasonUnaccounted  Reason = "result_unaccounted"
	ReasonChangesOpen  Reason = "changes_unresolved"
	ReasonNoReport     Reason = "no_report"
	ReasonUnreadable   Reason = "instructions_unreadable"
	ReasonResultUnread Reason = "result_unreadable"
	// ReasonRoundUnread is an unfinished round whose record cannot be read. It has no result yet.
	ReasonRoundUnread     Reason = "round_unreadable"
	ReasonRecovery        Reason = "recovery_required"
	ReasonWithdrawn       Reason = "withdrawn"
	ReasonSessionUnusable Reason = "session_unusable"
)

// Role is how a worker is bound. A bound worker's agent and scope are sealed.
type Role string

const (
	RoleUnbound  Role = "unbound"
	RoleReviewer Role = "reviewer"
	RolePlanned  Role = "plan_bound"
)

// Operation is something a coordinator can do to a worker.
type Operation string

const (
	OpStart    Operation = "start"    // task with the planned leg's work identity
	OpWithdraw Operation = "withdraw" // worker_cancel on a planned or waiting worker
	OpInstruct Operation = "instruct"
	OpCancel   Operation = "cancel" // worker_cancel on a running or queued round
	OpAnswer   Operation = "answer"
	OpPreview  Operation = "preview"
	OpPromote  Operation = "promote"
	OpReject   Operation = "reject"
	OpShelve   Operation = "shelve"
	OpReview   Operation = "review" // task with review_of
	OpAccount  Operation = "account"
	OpRecover  Operation = "recover"
	OpHistory  Operation = "history"
)

// Round describes the worker's latest round.
type Round struct {
	Settled bool
	// Held is a round waiting on a prerequisite; it holds no model slot.
	Held bool
	// RunPaused is a round held by the pause of its workflow run. It is open
	// work that holds no model slot.
	RunPaused bool
	// Queued is a round admitted but not yet running.
	Queued          bool
	Parked          bool
	ApprovalWait    bool
	DecisionPending bool
	// Reported is false for a round that ended without an accepted report.
	Reported bool
	// Unaccounted is true when a settled round has a result not yet accounted for.
	Unaccounted bool
}

// RecoveryCause distinguishes a record nobody can read from a known recovery.
type RecoveryCause string

const (
	NoRecovery        RecoveryCause = ""
	RecoveryNeeded    RecoveryCause = "recovering"
	RecordUnavailable RecoveryCause = "unreadable"
)

// Facts are the host facts a worker's state is derived from.
type Facts struct {
	InstructionsUnreadable bool
	// LatestUnreadable is a latest round whose job cannot be read.
	LatestUnreadable bool
	Closed           bool
	SessionUnusable  bool
	// Planned is a plan leg that has not started.
	Planned  bool
	Role     Role
	Recovery RecoveryCause
	Latest   *Round
	// UnaccountedComplete is a complete result the coordinator has not
	// accounted for.
	UnaccountedComplete bool
	// ResultUnreadable is a result nobody accounted for whose job cannot be read.
	ResultUnreadable bool
	// OpenChanges are result changes neither landed, rejected nor shelved.
	OpenChanges bool
	// ShelvedChanges are result changes left unlanded on purpose.
	ShelvedChanges bool
}

// View is a worker's derived state and what it admits.
type View struct {
	// State is what the roster shows for the worker.
	State  api.WorkerState
	Reason Reason
	Ops    []Operation
}

// Admits reports whether the view allows op.
func (v View) Admits(op Operation) bool { return slices.Contains(v.Ops, op) }

// unreadable reports whether damage hides what the worker was told or did last.
func (f Facts) unreadable() bool { return f.InstructionsUnreadable || f.LatestUnreadable }

// Derive maps facts to a view. Precedence follows how binding each fact is:
// a closed worker admits nothing but reading, recovery blocks everything
// else, and a live round outranks what earlier results left behind.
func Derive(f Facts) View {
	switch {
	case f.Closed || f.SessionUnusable && !f.unreadable():
		reason := ReasonWithdrawn
		if f.SessionUnusable {
			reason = ReasonSessionUnusable
		}
		var ops []Operation
		if f.Latest == nil || f.Latest.Settled {
			ops = append(ops, changeOps(f)...)
		}
		ops = append(ops, OpHistory)
		return View{State: api.WorkerStateClosed, Reason: reason, Ops: ops}
	case f.unreadable():
		reason := ReasonUnreadable
		if !f.InstructionsUnreadable {
			reason = ReasonResultUnread
			if f.Latest != nil && !f.Latest.Settled {
				reason = ReasonRoundUnread
			}
		}
		v := View{State: api.WorkerStateRecovering, Reason: reason, Ops: []Operation{OpWithdraw, OpHistory}}
		if r := f.Latest; r != nil && !r.Settled {
			switch {
			case r.DecisionPending:
				v.State = api.WorkerStateAsking
				v.Ops = []Operation{OpAnswer, OpCancel, OpHistory}
			case r.Held, r.RunPaused:
			case r.Queued:
				v.Ops = []Operation{OpCancel, OpHistory}
			default:
				v.State = api.WorkerStateWorking
				v.Ops = []Operation{OpCancel, OpHistory}
			}
		}
		return v
	case f.Recovery != NoRecovery:
		return Recovering()
	case f.Planned:
		return View{State: api.WorkerStatePlanned, Ops: []Operation{OpStart, OpWithdraw, OpHistory}}
	}
	if r := f.Latest; r != nil && !r.Settled {
		switch {
		case r.Held:
			return View{State: api.WorkerStateWaiting, Reason: ReasonPrerequisite, Ops: []Operation{OpWithdraw, OpHistory}}
		case r.RunPaused:
			return View{State: api.WorkerStateWaiting, Reason: ReasonRunPaused, Ops: []Operation{OpWithdraw, OpHistory}}
		case r.DecisionPending:
			return View{State: api.WorkerStateAsking, Ops: []Operation{OpAnswer, OpCancel, OpHistory}}
		}
		reason := ReasonNone
		switch {
		case r.ApprovalWait:
			reason = ReasonApprovalWait
		case r.Parked:
			reason = ReasonParked
		case r.Queued:
			reason = ReasonQueued
		}
		return View{State: api.WorkerStateWorking, Reason: reason, Ops: []Operation{OpInstruct, OpCancel, OpHistory}}
	}
	changes := changeOps(f)
	if r := f.Latest; r != nil && !r.Reported {
		ops := []Operation{OpInstruct}
		ops = append(ops, changes...)
		if r.Unaccounted {
			ops = append(ops, OpAccount)
		}
		return View{State: api.WorkerStateFailed, Reason: ReasonNoReport, Ops: append(ops, OpHistory)}
	}
	if f.UnaccountedComplete || f.OpenChanges {
		reason := ReasonChangesOpen
		if f.UnaccountedComplete {
			reason = ReasonUnaccounted
		}
		ops := []Operation{OpInstruct}
		ops = append(ops, changes...)
		ops = append(ops, OpReview)
		if f.UnaccountedComplete {
			ops = append(ops, OpAccount)
		}
		return View{State: api.WorkerStateDelivered, Reason: reason, Ops: append(ops, OpHistory)}
	}
	if f.ResultUnreadable {
		return View{State: api.WorkerStateRecovering, Reason: ReasonResultUnread, Ops: append(changes, OpAccount, OpWithdraw, OpHistory)}
	}
	return View{State: api.WorkerStateIdle, Ops: append([]Operation{OpInstruct}, append(changes, OpHistory)...)}
}

// ChangeOps are the operations on a worker's unlanded changes.
func ChangeOps() []Operation {
	return []Operation{OpPreview, OpPromote, OpReject, OpShelve}
}

// changeOps are the operations that the worker's own changes admit: open ones
// admit all, shelved ones can still be landed or rejected.
func changeOps(f Facts) []Operation {
	switch {
	case f.OpenChanges:
		return ChangeOps()
	case f.ShelvedChanges:
		return []Operation{OpPreview, OpPromote, OpReject}
	}
	return nil
}

// Recovering is the view of a worker that must be recovered before anything else.
func Recovering() View {
	return View{State: api.WorkerStateRecovering, Reason: ReasonRecovery, Ops: []Operation{OpRecover, OpHistory}}
}

// AgentChange is why an instruction may not change a worker's agent or
// scope; the zero value admits the change.
type AgentChange string

const (
	AgentChangeAdmitted    AgentChange = ""
	AgentChangeBusy        AgentChange = "not_between_rounds"
	AgentChangeSealed      AgentChange = "sealed_role"
	AgentChangeOpenChanges AgentChange = "unresolved_changes"
)

// CheckAgentChange decides whether an instruction may move a worker to
// another agent. A change from write to read leaves no lane for changes that
// are not landed or rejected, shelved ones included.
func CheckAgentChange(v View, f Facts, fromWrite, toWrite bool) AgentChange {
	switch {
	case f.Role == RoleReviewer || f.Role == RolePlanned:
		return AgentChangeSealed
	case v.State == api.WorkerStateWorking || !v.Admits(OpInstruct):
		return AgentChangeBusy
	case fromWrite && !toWrite && (f.OpenChanges || f.ShelvedChanges):
		return AgentChangeOpenChanges
	}
	return AgentChangeAdmitted
}
