package command

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolcommand"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckObserver answers a check without running a command: it measures the
// declared artifact, or judges an earlier execution.
type CheckObserver interface {
	ObserveCheck(ctx context.Context, tc tools.ToolContext, resolved objective.ResolvedObjective, execution, inspectionNote string) (commandprogram.CheckObservation, error)
}

// programChecks are the verify commands of one submitted program, bound to
// what they check before anything runs.
type programChecks struct {
	stated *commandprogram.Checks
	// bound are the checks that answer the one declared objective.
	bound     []*commandprogram.Check
	objective objective.ResolvedObjective
}

// readSources reads the source around each check, or returns nil for a program
// that is no check.
func (c *programChecks) readSources(tc tools.ToolContext) *checkSources {
	if !tc.Execution.VerificationCheck {
		return nil
	}
	sources := &checkSources{tc: tc, stated: c.stated}
	if c.runs() {
		c.stated.Reading = sources.read
	}
	return sources
}

// readProgram reads the source around a program that is a check itself.
func (c *programChecks) readProgram(ctx context.Context, sources *checkSources) (judged context.Context, ended func(context.Context)) {
	if sources == nil || c.runs() {
		return ctx, func(context.Context) {}
	}
	sources.program = sources.read(ctx)
	return sources.program.Judged(ctx), sources.program.End
}

// runs reports that a check judges commands this program runs.
func (c *programChecks) runs() bool {
	for _, check := range c.stated.All() {
		if check.Runs() {
			return true
		}
	}
	return false
}

// verdict is what the checks found, or nil when the program checked nothing.
func (c *programChecks) verdict() *commandprogram.CheckVerdict {
	if !c.runs() || c.stated.OnlyBookkeeping() {
		return nil
	}
	verdict := c.stated.Verdict()
	return &verdict
}

// checkBinder settles what the verify commands of one call check.
type checkBinder struct {
	tool     string
	tc       tools.ToolContext
	rows     progress.Store
	observer CheckObserver
	// project answers a verify that names nothing.
	project DeclaredVerifyCommand
}

// bind reads the program's verify commands, refusing the program when one of
// them has no subject.
func (b checkBinder) bind(ctx context.Context, source string, statements []commandsurface.Statement) (*programChecks, error) {
	stated, err := commandprogram.ReadChecks(source, statements)
	if err != nil {
		if reject := toolcommand.ProgramSyntaxObservation(b.tool, err); reject != nil {
			return nil, reject
		}
		return nil, err
	}
	out := &programChecks{stated: stated}
	for _, check := range stated.All() {
		if check.Objective != "" {
			err = b.bindObjective(ctx, check, out)
		} else if !check.Piped {
			check.Text = b.projectCheck()
			if check.Text == "" {
				err = undeclaredCheck(ctx)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// undeclaredCheck asks for the command to judge, except where this turn may
// run no check at all.
func undeclaredCheck(ctx context.Context) error {
	if reach := toolreach.FromContext(ctx); reach.Known() && !reach.ProgramMode(commandprogram.CheckCommand, "always") {
		return &toolrejection.ToolReject{Code: policycode.CommandEffectNotAllowed, FailureClass: api.FailureClassPolicyRejection, Data: map[string]any{
			"command": commandprogram.CheckCommand, "native_command": commandprogram.CheckCommand, "class": string(toolcontract.CommandExternalExec),
		}}
	}
	return &toolrejection.ToolReject{Code: policycode.VerifyCommandUndeclared}
}

func (b checkBinder) projectCheck() string {
	if b.project == nil {
		return ""
	}
	return strings.TrimSpace(b.project(b.tc.ActiveRootPath()))
}

func (b checkBinder) bindObjective(ctx context.Context, check *commandprogram.Check, out *programChecks) error {
	resolved, err := objective.Resolve(ctx, b.rows, b.tc, b.tool, check.Objective)
	if err != nil {
		return err
	}
	predicate := resolved.Objective.Predicate
	switch {
	case check.Piped:
	case check.Execution != "" || predicate.Kind == progress.VerificationPredicatePageCount:
		if b.observer == nil {
			return fmt.Errorf("check observations are not configured")
		}
		check.Observe = func(ctx context.Context) (commandprogram.CheckObservation, error) {
			return b.observer.ObserveCheck(ctx, b.tc, resolved, check.Execution, check.InspectionNote)
		}
		return nil
	case predicate.Checker == "" || resolved.Objective.Artifact.Kind != progress.VerificationArtifactSourceTree:
		return rejectCheck(b.tool, fmt.Sprintf("%s declares no command to run; judge an execution with verify %s --execution ID", check.Objective, check.Objective))
	default:
		check.Text = predicate.Checker
	}
	if len(out.bound) > 0 && out.bound[0].Objective != check.Objective {
		return rejectCheck(b.tool, "one program answers one progress row; check the other row in its own call")
	}
	out.bound, out.objective = append(out.bound, check), resolved
	if predicate.Kind == progress.VerificationPredicateSuite && check.Text == predicate.Checker && objective.GoJSONChecker(check.Text) {
		check.Output = func() io.Writer { return objective.NewSuiteStream(predicate.Selector) }
	}
	return nil
}

func rejectCheck(tool, reason string) error {
	return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"tool": tool, "field": "command", "reason": reason})
}

// objectiveBinding records the declared objective the checks answer.
func (c *programChecks) objectiveBinding(ctx context.Context, tool string, tc tools.ToolContext) *invocation.ProgramObjectiveBinding {
	if len(c.bound) == 0 {
		return nil
	}
	checked := c.bound[0]
	if i := slices.IndexFunc(c.bound, c.declared); i >= 0 {
		checked = c.bound[i]
	}
	return objective.BindAdmission(ctx, c.objective, tc, tool, checked.Text)
}

// declared reports that a check's text is the objective's declared checker.
func (c *programChecks) declared(check *commandprogram.Check) bool {
	return objective.ClassifyRunDisposition(c.objective.Objective, check.Text) == api.VerificationRunDispositionExact
}

// objectiveRuns sorts the runs that answer the objective: exact ones ran the
// declared checker from the program's own start, and related ones prove nothing
// about it.
func (c *programChecks) objectiveRuns() (exact, related []commandprogram.CheckRun) {
	for _, run := range c.stated.Ran() {
		switch {
		case !slices.Contains(c.bound, run.Check):
		case c.declared(run.Check) && !run.Moved && !run.Altered:
			exact = append(exact, run)
		default:
			related = append(related, run)
		}
	}
	return exact, related
}

// objectiveOutcome is what the checks that answer the objective found.
func (c *programChecks) objectiveOutcome(outcome ProgramOutcome, hasAdmittedActivity bool) objective.TerminalOutcome {
	out := toObjectiveOutcome(outcome, hasAdmittedActivity)
	exact, related := c.objectiveRuns()
	ran := slices.Concat(exact, related)
	out.Check = objective.CheckRuns{Verdict: commandprogram.FoldVerdicts(ran), Related: c.related()}
	for _, run := range ran {
		if run.Verdict() == out.Check.Verdict {
			out.Check.Status = run.Status
		}
	}
	if out.Check.Related {
		return out
	}
	for _, run := range exact {
		suite, _ := run.Output.(*objective.SuiteStream)
		out.Check.Exact = append(out.Check.Exact, objective.ExactRun{ExecutionID: run.ExecutionID, Suite: suite})
	}
	return out
}

// related reports that the runs decide nothing about the objective: none was
// exact, or only a related one failed.
func (c *programChecks) related() bool {
	exact, related := c.objectiveRuns()
	if c.stated.OnlyBookkeeping() {
		return len(c.bound) > 0 && !slices.ContainsFunc(c.bound, c.declared)
	}
	return len(related) > 0 && (len(exact) == 0 ||
		commandprogram.FoldVerdicts(exact) == api.SourceVerdictPassed && commandprogram.FoldVerdicts(related) != api.SourceVerdictPassed)
}

// stateRelated says that the runs do not decide the row, when the declared
// check could.
func (c *programChecks) stateRelated(out *tools.ToolInvocationOut) {
	if declared := c.objective.Objective.Predicate.Checker; c.related() &&
		objective.ClassifyRunDisposition(c.objective.Objective, declared) == api.VerificationRunDispositionExact {
		out.Facts = out.Facts.WithFeedback(policycode.VerifyRunRelated, map[string]any{"check_row": c.objective.Objective.ItemID}, nil)
	}
}

// verification states the settled verdict in the program's result.
func (c *programChecks) verification(programID, verdict string, decision api.VerificationDecision) *ProgramVerification {
	out := programVerification(programID, verdict)
	if c.runs() {
		out.Scope = verificationScopeCheck
	}
	if len(c.bound) > 0 {
		out.ObjectiveID, out.Decision = c.bound[0].Objective, string(decision)
	}
	out.OnlyChangedRecords = c.stated.OnlyBookkeeping()
	if c.related() {
		out.RunDisposition = string(api.VerificationRunDispositionRelated)
	}
	return out
}

// checkDirectory is a check's folder as the session names it.
func checkDirectory(ctx context.Context, paths *projectpaths.ProgramPaths, directory string) string {
	bound, err := paths.Bind(ctx, directory, false)
	if err != nil {
		return directory
	}
	return bound.Resolved.DisplayPath
}
