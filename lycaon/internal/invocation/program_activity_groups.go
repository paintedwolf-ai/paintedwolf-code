package invocation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type activityKey struct {
	node, operation, scope, launch string
}

type activityGroup struct {
	input       activityInput
	rule        activityRule
	key, parent activityKey
	ordinal     int64
	counts      activityCounts
}

func readActivityGroups(ctx context.Context, tx *sql.Tx, program string, declared activityDeclarations, display func(string) string) ([]activityGroup, error) {
	groups, err := readActivityCounts(ctx, tx, program)
	if err != nil {
		return nil, err
	}
	for i := range groups {
		g := &groups[i]
		receipts, _, err := readExecutions(ctx, tx, program, g.ordinal-1, 0, 1, executionSelection{})
		if err != nil {
			return nil, err
		}
		if len(receipts) != 1 {
			return nil, fmt.Errorf("activity representative is unavailable")
		}
		g.input, err = readActivityInput(ctx, tx, receipts[0], declared, display)
		if err != nil {
			return nil, err
		}
		if err := presentDatabaseStep(ctx, tx, program, receipts[0], g); err != nil {
			return nil, err
		}
		if g.counts.total > 1 && g.input.operation != backgroundOperation {
			if err := collectGroupWrites(ctx, tx, program, receipts[0], g, declared, display); err != nil {
				return nil, err
			}
		}
		g.key = activityKey{node: receipts[0].NodeID, operation: g.input.operation, scope: g.input.scope}
		if g.input.operation == backgroundOperation {
			g.key = activityKey{launch: receipts[0].ID}
		}
		var node, operation, scope string
		err = tx.QueryRowContext(ctx, `SELECT node_id,operation_id,scope_json FROM invocation_program_executions WHERE program_id=? AND id=?`, program, receipts[0].ParentExecutionID).Scan(&node, &operation, &scope)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			g.parent = activityKey{node: node, operation: operation, scope: scope}
			if operation == backgroundOperation {
				g.parent = activityKey{launch: receipts[0].ParentExecutionID}
			}
		}
	}
	return groups, nil
}

// collectGroupWrites gathers distinct write targets across repeated executions
// of the same AST node (for example a loop writing several files), bounded to
// 16 distinct targets so large identical loops decode nothing extra.
func collectGroupWrites(ctx context.Context, tx *sql.Tx, program string, first api.CommandExecutionReceipt, g *activityGroup, declared activityDeclarations, display func(string) string) error {
	var firstCanonical, firstDigest, firstReviewed string
	if err := tx.QueryRowContext(ctx, `SELECT canonical,arguments_digest,reviewed_arguments_ref FROM invocation_program_executions WHERE program_id=? AND id=?`, program, first.ID).Scan(&firstCanonical, &firstDigest, &firstReviewed); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT min(ordinal) FROM invocation_program_executions
 WHERE program_id=? AND node_id=? AND operation_id=? AND scope_json=?
   AND NOT (canonical=? AND arguments_digest=? AND reviewed_arguments_ref=?)
 GROUP BY canonical,arguments_digest,reviewed_arguments_ref
 ORDER BY min(ordinal) LIMIT 16`, program, first.NodeID, g.input.operation, g.input.scope, firstCanonical, firstDigest, firstReviewed)
	if err != nil {
		return err
	}
	var ordinals []int64
	for rows.Next() {
		var ord int64
		if err := rows.Scan(&ord); err != nil {
			_ = rows.Close()
			return err
		}
		ordinals = append(ordinals, ord)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ordinals) == 0 {
		return err
	}
	paths := activityPaths(g.input.arguments)
	writes := append([]string(nil), paths.Writes...)
	for _, ord := range ordinals {
		others, _, err := readExecutions(ctx, tx, program, ord-1, 0, 1, executionSelection{})
		if err != nil {
			return err
		}
		if len(others) != 1 {
			continue
		}
		otherInput, err := readActivityInput(ctx, tx, others[0], declared, display)
		if err != nil {
			return err
		}
		writes = append(writes, activityPaths(otherInput.arguments).Writes...)
	}
	writes = uniqueInOrder(writes)
	if len(writes) > 16 {
		writes = writes[:16]
	}
	if len(writes) > len(paths.Writes) {
		if g.input.arguments == nil {
			g.input.arguments = map[string]any{}
		}
		toolcontract.CommandPaths{Reads: paths.Reads, Writes: writes}.Put(g.input.arguments)
	}
	return nil
}

func groupActivity(g activityGroup) api.CommandActivity {
	rule := g.rule
	state := activityStepState(g.counts)
	outcome := activityStateOutcome(state)
	if g.input.operation == backgroundOperation && state == api.CommandActivityStateCompleted {
		outcome = "Started"
	}
	var processTarget string
	if rule.process {
		processTarget = activityProcessTarget(g.input)
	}
	return api.CommandActivity{ID: g.input.receipt.ID, Group: rule.group, HeadlineTier: rule.headlineTier, Phase: rule.phase, Label: rule.label, Subject: activitySubjectForRule(g.input, rule), ProcessTarget: processTarget, Directory: stringArgument(g.input.arguments, "cwd"), JobHandle: g.input.receipt.JobHandle, State: state, Outcome: outcome, StatusCode: activityStatusCode(g, rule, state), ExecutionIDs: []string{}, Spans: []api.CommandActivitySpan{}, Repetitions: g.counts.total, Found: g.input.found, Steps: []api.CommandActivityStep{}}
}

// activityStatusCode copies a single external process's exit code when it
// describes the row's outcome and was not cut short by an early consumer close.
func activityStatusCode(g activityGroup, rule activityRule, state api.CommandActivityState) *int {
	code := g.input.receipt.StatusCode
	if !rule.process || g.counts.total != 1 || g.counts.closed > 0 || code == nil {
		return nil
	}
	if state != api.CommandActivityStateCompleted && (state != api.CommandActivityStateFailed || *code == 0) {
		return nil
	}
	v := *code
	return &v
}

func activityStateOutcome(state api.CommandActivityState) string {
	switch state {
	case api.CommandActivityStateWaiting:
		return "Waiting"
	case api.CommandActivityStateRunning:
		return "Running"
	case api.CommandActivityStateRefused:
		return "Refused"
	case api.CommandActivityStateInterrupted:
		return "Interrupted"
	case api.CommandActivityStateFailed:
		return "Failed"
	case api.CommandActivityStateCompleted:
		return "Finished"
	case api.CommandActivityStateUnknown:
		return "Outcome unknown"
	default:
		return "Unrecognized activity"
	}
}

func appendActivityStep(a *api.CommandActivity, g activityGroup) {
	c := g.counts
	state := activityStepState(c)
	outcome := activityStateOutcome(state)
	switch {
	case state == api.CommandActivityStateRunning && g.input.receipt.State == api.CommandExecutionStatePrepared:
		outcome = preparingActivityOutcome
	case state == api.CommandActivityStateCompleted, state == api.CommandActivityStateFailed && c.total == 1:
		outcome = activityOutcome(state, g.input.receipt.StatusCode)
	}
	a.ExecutionCount += c.total
	a.FailedCount += c.failed + c.refused + c.interrupted
	a.WaitingCount += c.waiting
	if a.ExecutionCount > 1 {
		// One number cannot speak for several executions.
		a.Found = nil
	}
	a.UncertainEffects += c.uncertain
	a.CompletedEffects += c.effects
	a.ExecutionIDs = append(a.ExecutionIDs, g.input.receipt.ID)
	a.Spans = append(a.Spans, g.input.span)
	a.Steps = append(a.Steps, api.CommandActivityStep{ID: g.input.receipt.ID, Command: activityStepLabel(g), Count: c.total, Running: c.running, Waiting: c.waiting, Failed: c.failed, Refused: c.refused, Interrupted: c.interrupted, State: state, Outcome: outcome})
}

type activityProgramState int

const (
	activityProgramRunning activityProgramState = iota
	activityProgramSettled
	activityProgramSucceeded
)

// Supporting steps follow recorded ancestry; sequential primaries fold by phase.
func composeActivityGroupsWith(declared activityDeclarations, groups []activityGroup, state activityProgramState) []api.CommandActivity {
	groups = append([]activityGroup(nil), groups...)
	byKey := make(map[activityKey]int, len(groups))
	primary := make(map[int]bool)
	for i := range groups {
		groups[i].rule = activityPresentationWith(declared, groups[i].input)
		byKey[groups[i].key] = i
		if groups[i].rule.role == "primary" {
			primary[i] = true
		}
	}
	// A background job's work belongs to the activity that launched it.
	launched := make(map[int]int)
	subjects := make(map[int]string)
	targets := make(map[int]string)
	for i, g := range groups {
		launch, ok := launchOf(g, groups, byKey)
		if !ok && state == activityProgramSucceeded {
			groups[i].counts.recoverUtilityExits()
		}
		if !ok || g.rule.role == "container" {
			continue
		}
		launched[i] = launch
		// The job is named by the first process it runs.
		if _, named := subjects[launch]; !named && primary[i] && g.rule.phase == api.CommandActivityPhaseExecute {
			if subject := activitySubjectForRule(g.input, g.rule); subject != "" {
				subjects[launch] = subject
			}
			if target := activityProcessTarget(g.input); target != "" {
				targets[launch] = target
			}
		}
		delete(primary, i)
	}
	assignments := make(map[int]int, len(groups))
	for i, g := range groups {
		if launch, ok := launched[i]; ok {
			assignments[i] = launch
			continue
		}
		if primary[i] {
			assignments[i] = i
			continue
		}
		if g.rule.role == "container" {
			continue
		}
		// A redirected producer supports the write its own statement made: the
		// redirect whose source span lies within the producer's statement.
		if j := statementRedirect(groups, primary, g); j >= 0 {
			assignments[i] = j
			continue
		}
		parent := g.parent
		seen := map[activityKey]bool{g.key: true}
		for parent != (activityKey{}) && !seen[parent] {
			seen[parent] = true
			p, ok := byKey[parent]
			if !ok {
				break
			}
			if primary[p] {
				assignments[i] = p
				break
			}
			// The first primary in this subtree remains the anchor as work arrives.
			candidate := -1
			for j := range groups {
				if primary[j] && groupDescendsFrom(groups[j], parent, groups, byKey) {
					candidate = j
					break
				}
			}
			if candidate >= 0 {
				assignments[i] = candidate
				break
			}
			parent = groups[p].parent
		}
	}
	assignActivityFallbacks(groups, byKey, primary, assignments)
	var result []api.CommandActivity
	positions := map[int]int{}
	// written collects the write targets of each row's folded primaries.
	written := map[int][]string{}
	// The row sequential primaries fold into, and the group that opened it.
	activeRow, activeGroup := -1, activityGroup{}
	for i, g := range groups {
		if !primary[i] {
			continue
		}
		if activeRow >= 0 && activityFolds(activeGroup, g) {
			positions[i] = activeRow
			written[activeRow] = append(written[activeRow], activityPaths(g.input.arguments).Writes...)
			continue
		}
		positions[i] = len(result)
		written[len(result)] = activityPaths(g.input.arguments).Writes
		activity := groupActivity(g)
		if activity.Subject == "" {
			activity.Subject = subjects[i]
		}
		if activity.ProcessTarget == "" {
			activity.ProcessTarget = targets[i]
		}
		result = append(result, activity)
		activeRow, activeGroup = positions[i], g
	}
	for row, paths := range written {
		// Folded writes name every file they wrote, not only the first.
		if distinct := uniqueInOrder(paths); len(distinct) > 1 {
			result[row].Subject = boundedActivityText(pathSummary(distinct))
		}
	}
	for i, g := range groups {
		if owner, ok := assignments[i]; ok {
			appendActivityStep(&result[positions[owner]], g)
		}
	}
	if len(result) == 0 && state != activityProgramRunning && len(groups) > 0 {
		for _, g := range groups {
			if g.rule.role != "container" {
				a := groupActivity(g)
				appendActivityStep(&a, g)
				result = append(result, a)
			}
		}
	}
	for i := range result {
		a := &result[i]
		counts := activityRowCounts(*a)
		if state := activityStepState(counts); state != a.State {
			a.State, a.Outcome = state, activityStateOutcome(state)
			a.StatusCode = nil
		}
		if a.State == api.CommandActivityStateFailed && counts.refused == 0 {
			a.Outcome = failedActivityOutcome(*a)
		}
	}
	for i, g := range groups {
		if !primary[i] || g.input.operation != backgroundOperation {
			continue
		}
		// A launch whose job already ran reports the job's outcome, not its start.
		if a := &result[positions[i]]; a.State == api.CommandActivityStateCompleted && len(a.Steps) > 1 {
			a.Outcome = activityStateOutcome(a.State)
		}
	}
	return result
}

// Membership is fixed at recording time: same phase, no launches, no external processes.
func activityFolds(active, g activityGroup) bool {
	ar, gr := active.rule, g.rule
	if ar.group != gr.group || ar.process || gr.process || (ar.database || gr.database) && ar.label != gr.label {
		return false
	}
	return active.input.operation != backgroundOperation && g.input.operation != backgroundOperation &&
		active.input.receipt.JobHandle == "" && g.input.receipt.JobHandle == ""
}

// launchOf finds the & launch whose job recorded g.
func launchOf(g activityGroup, groups []activityGroup, byKey map[activityKey]int) (int, bool) {
	seen := map[activityKey]bool{g.key: true}
	for parent := g.parent; parent != (activityKey{}) && !seen[parent]; {
		seen[parent] = true
		p, ok := byKey[parent]
		if !ok {
			return 0, false
		}
		if parent.launch != "" {
			return p, true
		}
		parent = groups[p].parent
	}
	return 0, false
}

func groupDescendsFrom(g activityGroup, parent activityKey, groups []activityGroup, byKey map[activityKey]int) bool {
	seen := map[activityKey]bool{g.key: true}
	for g.parent != (activityKey{}) && !seen[g.parent] {
		if g.parent == parent {
			return true
		}
		seen[g.parent] = true
		p, ok := byKey[g.parent]
		if !ok {
			return false
		}
		g = groups[p]
	}
	return false
}

func uniqueInOrder(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := values[:0:0]
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

// statementRedirect is the anchored redirect inside g's statement, or -1.
func statementRedirect(groups []activityGroup, primary map[int]bool, g activityGroup) int {
	for j, other := range groups {
		if primary[j] && activityRedirect(other.input) && spanWithin(other.input.span, g.input.span) {
			return j
		}
	}
	return -1
}

// spanWithin reports whether inner lies inside outer in the same source.
func spanWithin(inner, outer api.CommandActivitySpan) bool {
	return inner.SourceRef != "" && inner.SourceRef == outer.SourceRef &&
		outer.StartByte <= inner.StartByte && inner.EndByte <= outer.EndByte && outer.StartByte < outer.EndByte
}
