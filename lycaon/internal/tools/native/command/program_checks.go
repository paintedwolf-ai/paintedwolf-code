package command

import (
	"context"
	"fmt"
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
	// bound answers the declared objective; at most one check run does.
	bound     *commandprogram.Check
	objective objective.ResolvedObjective
	suite     *objective.SuiteStream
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

func (c *programChecks) verdict() *commandprogram.CheckVerdict {
	if !c.runs() {
		return nil
	}
	verdict := c.stated.Verdict()
	return &verdict
}

// bindProgramChecks reads the program's verify commands and settles what each
// one checks, refusing the program when one of them has no subject.
func (r *ProgramRuntime) bindProgramChecks(ctx context.Context, tool, source string, statements []commandsurface.Statement, tc tools.ToolContext) (*programChecks, error) {
	stated, err := commandprogram.ReadChecks(source, statements)
	if err != nil {
		if reject := toolcommand.ProgramSyntaxObservation(tool, err); reject != nil {
			return nil, reject
		}
		return nil, err
	}
	out := &programChecks{stated: stated}
	for _, check := range stated.All() {
		if check.Objective != "" {
			err = r.bindObjectiveCheck(ctx, tool, check, tc, out)
		} else if !check.Piped {
			check.Text = r.declaredCheck(tc)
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

func (r *ProgramRuntime) declaredCheck(tc tools.ToolContext) string {
	if r.DeclaredCommand == nil {
		return ""
	}
	return strings.TrimSpace(r.DeclaredCommand(tc.ActiveRootPath()))
}

func (r *ProgramRuntime) bindObjectiveCheck(ctx context.Context, tool string, check *commandprogram.Check, tc tools.ToolContext, out *programChecks) error {
	resolved, err := objective.Resolve(ctx, r.ProgressStore, tc, tool, check.Objective)
	if err != nil {
		return err
	}
	predicate := resolved.Objective.Predicate
	switch {
	case check.Piped:
	case check.Execution != "" || predicate.Kind == progress.VerificationPredicatePageCount:
		if r.CheckObserver == nil {
			return fmt.Errorf("check observations are not configured")
		}
		check.Observe = func(ctx context.Context) (commandprogram.CheckObservation, error) {
			return r.CheckObserver.ObserveCheck(ctx, tc, resolved, check.Execution, check.InspectionNote)
		}
		return nil
	case predicate.Checker == "" || resolved.Objective.Artifact.Kind != progress.VerificationArtifactSourceTree:
		return rejectCheck(tool, fmt.Sprintf("%s declares no command to run; judge an execution with verify %s --execution ID", check.Objective, check.Objective))
	default:
		check.Text = predicate.Checker
	}
	if out.bound != nil && out.bound.Objective != check.Objective {
		return rejectCheck(tool, "one program answers one progress row; check the other row in its own call")
	}
	if out.bound != nil {
		return nil
	}
	out.bound, out.objective = check, resolved
	if predicate.Kind == progress.VerificationPredicateSuite && check.Text == predicate.Checker && objective.GoJSONChecker(check.Text) {
		out.suite = objective.NewSuiteStream(predicate.Selector)
		check.Output = out.suite
	}
	return nil
}

func rejectCheck(tool, reason string) error {
	return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"tool": tool, "field": "command", "reason": reason})
}

// objectiveBinding records the declared objective a check run answers.
func (c *programChecks) objectiveBinding(ctx context.Context, tool string, tc tools.ToolContext) *invocation.ProgramObjectiveBinding {
	if c.bound == nil {
		return nil
	}
	return objective.BindAdmission(ctx, c.objective, tc, tool, c.bound.Text)
}

// objectiveOutcome is what the check that answers the objective found.
func (c *programChecks) objectiveOutcome(outcome ProgramOutcome, submitted string) objective.TerminalOutcome {
	out := toObjectiveOutcome(outcome)
	if c.bound == nil {
		return out
	}
	verdict := c.stated.Verdict(c.bound)
	out.Check = objective.CheckRun{
		Text: c.bound.Text, SourceUnitID: commandprogram.CheckUnit(c.bound), UnitText: submitted,
		Status: verdict.Status, Verdict: verdict.Verdict, Suite: c.suite,
	}
	if !c.bound.Piped {
		out.Check.UnitText = c.bound.Text
	}
	return out
}

// verification states the settled verdict in the program's result.
func (c *programChecks) verification(programID, verdict string, decision api.VerificationDecision) *ProgramVerification {
	out := programVerification(programID, verdict)
	if c.runs() {
		out.Scope = verificationScopeCheck
	}
	if c.bound != nil {
		out.ObjectiveID, out.Decision = c.bound.Objective, string(decision)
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
