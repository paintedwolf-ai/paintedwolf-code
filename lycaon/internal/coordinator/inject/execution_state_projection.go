package inject

import (
	"context"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"

	"github.com/lycaon/lycaon/pkg/api"
)

// MaxRejectedOperationStepAge is the number of subsequent settled assistant
// tool batches after which a reminder leaves the prompt. Rows live at ages 0
// through 3.
const MaxRejectedOperationStepAge = 4

type reminderState uint8

const (
	reminderLive reminderState = iota
	reminderResolved
	reminderExpired
)

// executionStateRow is one receipt as the projection reads it. Path, Command,
// Cwd, Resolvable and the source fields hold rendered values; the raw fields
// carry identity for linkage. SourceVerdict is set only for a stated check,
// ExitStatus only for a command program that ended.
type executionStateRow struct {
	Tool, CallID, Status, ArgsDigest, Code, SourceVerdict string
	Invoked                                               *bool
	ExitStatus                                            *int
	Path, Command, Cwd, Resolvable                        string
	SourceRevision, SourceRootDigest                      string
	RecordAfter, ToolRequestAfter                         bool

	rawPath, rawCommand, rawCwd, rawRoot string
	// editedPaths are the files the call changed, as a later call would name them.
	editedPaths          []string
	startedAt, settledAt time.Time
	// lastFileChangeSettledAt is the latest settled_at of any earlier call in
	// the window that changed files.
	lastFileChangeSettledAt  time.Time
	missingFileChangeTime    bool
	completed, failed, check bool
	Age                      int
	State                    reminderState
}

func (r executionStateRow) wasInvoked() bool {
	return r.Invoked != nil && *r.Invoked
}

// executionStateProjection is what one prompt may say about recent receipts.
// Retired names the reminders that left and why; it never reaches the model.
type executionStateProjection struct {
	Operations, Executions               []executionStateRow
	OperationsOmitted, ExecutionsOmitted int
	Recovery                             bool
	Retired                              []executionStateRow
}

// projectExecutionState is a pure read of a canonical window, so ages depend
// only on durable rows and never on what the prompt history retained.
func projectExecutionState(ctx context.Context, window []api.Message, scope ExecutionStateScope) executionStateProjection {
	messages := window[api.UserIntentBoundary(window):]
	ages := executionBatchAges(messages)
	var operations, executions []executionStateRow
	var retired []executionStateRow
	var latestFileChangeSettledAt time.Time
	missingFileChangeTime := false
	for _, message := range messages {
		result := message.ToolResult
		if message.Role != api.MessageRoleTool || !pairedExecutionReceipt(result) {
			continue
		}
		row := newExecutionStateRow(ctx, result, ages[executionBatchID(result)], scope)
		row.lastFileChangeSettledAt = latestFileChangeSettledAt
		row.missingFileChangeTime = missingFileChangeTime
		if row.completed && row.wasInvoked() {
			notePrerequisite(operations, result)
		}
		// A change that landed counts, also when a later stage of its call failed.
		// One that nobody knows of counts too: a check before it proves nothing.
		if result.MayHaveChangedFiles() {
			if row.settledAt.IsZero() {
				missingFileChangeTime = true
			} else if row.settledAt.After(latestFileChangeSettledAt) {
				latestFileChangeSettledAt = row.settledAt
			}
		}
		var resolved []executionStateRow
		operations, resolved = withoutRetiredOperations(operations, row)
		retired = append(retired, resolved...)
		if rejectedChange(result) {
			operations = append(refreshedOperations(operations, row), row)
		}
		if isExecutionTool(result.Tool) {
			executions = append(refreshedExecutions(executions, row), row)
		}
	}
	retired = append(retired, resolveExecutions(executions)...)

	projection := executionStateProjection{Retired: retired}
	var liveOperations, liveExecutions []executionStateRow
	for _, row := range operations {
		if row.Age >= MaxRejectedOperationStepAge {
			row.State = reminderExpired
			projection.Retired = append(projection.Retired, row)
			continue
		}
		liveOperations = append(liveOperations, row)
	}
	for _, row := range executions {
		if row.Age >= MaxRejectedOperationStepAge {
			if row.failed && row.State == reminderLive {
				row.State = reminderExpired
				projection.Retired = append(projection.Retired, row)
			}
			continue
		}
		liveExecutions = append(liveExecutions, row)
		projection.Recovery = projection.Recovery || row.failed && row.State == reminderLive
	}
	projection.Operations = lastExecutionRows(liveOperations)
	projection.OperationsOmitted = len(liveOperations) - len(projection.Operations)
	projection.Executions = boundedExecutionRows(liveExecutions)
	projection.ExecutionsOmitted = len(liveExecutions) - len(projection.Executions)
	return projection
}

func newExecutionStateRow(ctx context.Context, result *api.ToolResult, age int, scope ExecutionStateScope) executionStateRow {
	receipt := result.Invocation
	row := executionStateRow{
		Tool: receipt.Tool, CallID: receipt.ToolCallID, Status: string(receipt.Status),
		Invoked: receipt.Invoked, ArgsDigest: receipt.ArgsDigest,
		SourceRevision: quotedExecutionValue(receipt.SourceRevision), SourceRootDigest: quotedExecutionValue(receipt.SourceRootDigest),
		rawRoot: receipt.SourceRootDigest, startedAt: receipt.StartedAt, Age: age,
		completed: receipt.Status == api.InvocationStatusCompleted,
	}
	if receipt.SettledAt != nil {
		row.settledAt = *receipt.SettledAt
	}
	if receipt.Failure != nil {
		row.Code = receipt.Failure.Code
	}
	if program := result.CommandProgram; program != nil && program.ParentReceiptID == receipt.ID {
		row.ExitStatus = program.StatusCode
	}
	if program, ok := rejectedCommandProgram(result); ok && receipt.Status == api.InvocationStatusCompleted {
		row.Status = string(api.InvocationStatusRejected)
		row.completed = false
		row.Invoked = new(commandProgramHadEffects(program))
		if row.Code == "" {
			row.Code = program.StopCode
		}
	}
	row.rawPath, _ = result.ToolArgs["path"].(string)
	if row.completed && row.wasInvoked() && toolcontract.ChangesFiles(row.Tool) && row.rawPath != "" {
		row.editedPaths = append(row.editedPaths, path.Clean(row.rawPath))
	}
	for _, edit := range result.FileEdits {
		if edit.RootID == scope.RootID {
			row.editedPaths = append(row.editedPaths, path.Clean(edit.Path))
		}
	}
	row.rawCommand, _ = result.ToolArgs["command"].(string)
	row.rawCwd, _ = result.ToolArgs["cwd"].(string)
	row.Path, row.Command, row.Cwd = quotedExecutionValue(row.rawPath), quotedExecutionValue(row.rawCommand), quotedExecutionValue(row.rawCwd)
	if row.Command == "" && result.CommandProgram != nil {
		row.Command = quotedExecutionValue(commandProgramSubject(result.CommandProgram))
	}
	if text, stated := commandprogram.RecordedCheck(ctx, receipt.Tool, result.ToolArgs, scope.Check); stated {
		row.rawCommand, row.check, row.SourceVerdict = text, true, receipt.SourceVerdict
	}
	for _, feedback := range result.Feedback {
		if feedback.Code == policycode.CommandNotFound.String() {
			value, _ := feedback.Details["resolvable"].(string)
			row.Resolvable = quotedExecutionValue(value)
		}
	}
	row.failed = failedExecution(result)
	return row
}

func isExecutionTool(tool string) bool {
	return toolcontract.IsClass(tool, toolcontract.ClassExecutionReceipt)
}

// failedExecution reads one receipt. A poll without a verdict says nothing about
// the work it polled.
func failedExecution(result *api.ToolResult) bool {
	if _, ok := rejectedCommandProgram(result); ok {
		return true
	}
	receipt := result.Invocation
	if !isExecutionTool(result.Tool) {
		return false
	}
	if isPollTool(result.Tool) && receipt.SourceVerdict == "" {
		return false
	}
	return !receipt.WasInvoked() || receipt.Status != api.InvocationStatusCompleted || receipt.Failure != nil || receipt.SourceVerdict == api.SourceVerdictFailed
}

// notePrerequisite marks rows whose code names what the completed call did as
// the act that clears it.
func notePrerequisite(operations []executionStateRow, result *api.ToolResult) {
	for i := range operations {
		if record := prerequisiteRecord(operations[i].Code); record != "" && slices.Contains(result.RecordsChanged, record) {
			operations[i].RecordAfter = true
		}
		if result.Tool == toolcontract.ToolRequestTools && prerequisiteTool(operations[i].Code) == result.Tool {
			operations[i].ToolRequestAfter = true
		}
	}
}

// refreshedOperations drops the older reminder a repeated rejection replaces.
func refreshedOperations(operations []executionStateRow, repeated executionStateRow) []executionStateRow {
	if repeated.ArgsDigest == "" {
		return operations
	}
	kept := operations[:0]
	for _, row := range operations {
		if row.Tool != repeated.Tool || row.ArgsDigest != repeated.ArgsDigest {
			kept = append(kept, row)
		}
	}
	return kept
}

// withoutRetiredOperations resolves rows that a later call answers: the same
// operation completed, by tool and argument digest, or the same file changed.
func withoutRetiredOperations(operations []executionStateRow, later executionStateRow) (kept, resolved []executionStateRow) {
	completed := later.completed && later.wasInvoked()
	kept = operations[:0]
	for _, row := range operations {
		samePath := toolcontract.ChangesFiles(row.Tool) && row.rawPath != "" && slices.Contains(later.editedPaths, path.Clean(row.rawPath))
		sameOperation := completed && later.ArgsDigest != "" && row.Tool == later.Tool && row.ArgsDigest == later.ArgsDigest
		sameCommand := completed && row.Tool == toolcontract.ToolCommand && later.Tool == toolcontract.ToolCommand && row.rawCwd == later.rawCwd &&
			(row.rawCommand != "" && row.rawCommand == later.rawCommand || resolvesExecution(row, later))
		if samePath || sameOperation || sameCommand {
			row.State = reminderResolved
			resolved = append(resolved, row)
			continue
		}
		kept = append(kept, row)
	}
	return kept, resolved
}

// resolveExecutions marks failed rows answered by an identical successful retry
// or by a passing verification of the same check, folder, and root that started
// after the failed run settled and after the last successful file change before
// it in the window settled. The decision reads only stamped values, so a later
// change or restart cannot bring the reminder back.
func resolveExecutions(executions []executionStateRow) (resolved []executionStateRow) {
	for i := range executions {
		row := &executions[i]
		if !row.failed {
			continue
		}
		for _, later := range executions[i+1:] {
			if resolvesExecution(*row, later) {
				row.State = reminderResolved
				resolved = append(resolved, *row)
				break
			}
		}
	}
	return resolved
}

// refreshedExecutions drops an older rejected execution when a newer rejection
// repeats the same command in the same working directory.
func refreshedExecutions(executions []executionStateRow, repeated executionStateRow) []executionStateRow {
	if repeated.Status != string(api.InvocationStatusRejected) || repeated.rawCommand == "" {
		return executions
	}
	kept := executions[:0]
	for _, row := range executions {
		if row.Status == string(api.InvocationStatusRejected) && row.Tool == repeated.Tool && row.rawCwd == repeated.rawCwd && row.rawCommand == repeated.rawCommand {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

func resolvesExecution(failed, later executionStateRow) bool {
	if later.failed || !later.completed || !later.wasInvoked() {
		return false
	}
	if failed.check {
		if !later.check || later.SourceVerdict != api.SourceVerdictPassed {
			return false
		}
		if later.rawCommand == "" || later.rawCommand != failed.rawCommand || later.rawCwd != failed.rawCwd {
			return false
		}
		if later.rawRoot == "" || (failed.rawRoot != "" && later.rawRoot != failed.rawRoot) {
			return false
		}
		if failed.settledAt.IsZero() || later.startedAt.IsZero() || !later.startedAt.After(failed.settledAt) {
			return false
		}
		if later.missingFileChangeTime {
			return false
		}
		if !later.lastFileChangeSettledAt.IsZero() && !later.startedAt.After(later.lastFileChangeSettledAt) {
			return false
		}
		return true
	}
	if failed.ArgsDigest != "" && later.Tool == failed.Tool && later.ArgsDigest == failed.ArgsDigest {
		return true
	}
	if failed.Status == string(api.InvocationStatusRejected) && later.Tool == failed.Tool && later.rawCwd == failed.rawCwd &&
		failed.rawCommand != "" && later.rawCommand == failed.rawCommand {
		return true
	}
	return false
}

// boundedExecutionRows keeps the row cap, preferring live failures so a burst
// of later receipts cannot hide a reminder before it ages out.
func boundedExecutionRows(rows []executionStateRow) []executionStateRow {
	if len(rows) <= maxExecutionStateRows {
		return rows
	}
	keep := make([]bool, len(rows))
	kept := 0
	for _, reminders := range []bool{true, false} {
		for i := len(rows) - 1; i >= 0 && kept < maxExecutionStateRows; i-- {
			if !keep[i] && (!reminders || rows[i].failed && rows[i].State == reminderLive) {
				keep[i] = true
				kept++
			}
		}
	}
	out := make([]executionStateRow, 0, kept)
	for i, row := range rows {
		if keep[i] {
			out = append(out, row)
		}
	}
	return out
}

// isPollTool identifies calls that wait on or read back work already started.
func isPollTool(tool string) bool {
	return toolcontract.IsClass(tool, toolcontract.ClassPollsWork)
}

func executionBatchID(result *api.ToolResult) string {
	if id := strings.TrimSpace(result.AssistantMessageID); id != "" {
		return id
	}
	return result.ToolCallID
}

// agingExecutionBatches lists batch IDs oldest first with whether each advances
// age: at least one call that is not a poll, and nothing still running.
func agingExecutionBatches(messages []api.Message) (order []string, aging map[string]bool) {
	acted, running := map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	for _, message := range messages {
		result := message.ToolResult
		if message.Role != api.MessageRoleTool || result == nil {
			continue
		}
		id := executionBatchID(result)
		if id == "" {
			continue
		}
		if !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
		acted[id] = acted[id] || !isPollTool(result.Tool)
		running[id] = running[id] || result.Process != nil && result.Process.Running ||
			result.Invocation != nil && result.Invocation.Status == api.InvocationStatusRunning
	}
	aging = make(map[string]bool, len(order))
	for _, id := range order {
		aging[id] = acted[id] && !running[id]
	}
	return order, aging
}

// executionBatchAges counts, for each batch, the aging batches after it.
func executionBatchAges(messages []api.Message) map[string]int {
	order, aging := agingExecutionBatches(messages)
	ages := make(map[string]int, len(order))
	later := 0
	for i := len(order) - 1; i >= 0; i-- {
		ages[order[i]] = later
		if aging[order[i]] {
			later++
		}
	}
	return ages
}
