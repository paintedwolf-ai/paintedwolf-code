package commandprogram

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckCommand is the evaluator's name for a command that judges a check.
const CheckCommand = "verify"

// Check is one verify command as the submitted program states it. What it
// checks is known before anything runs, so a run never decides its own subject.
type Check struct {
	node commandsurface.NodeID
	Span toolcontract.SourceSpan
	// Objective is the progress row the check answers, if it names one.
	Objective string
	// Execution is an earlier execution to judge in place of a run.
	Execution, InspectionNote string
	// Piped checks judge the pipeline stages before them, which upstream spans.
	Piped    bool
	upstream toolcontract.SourceSpan
	// Text is the checked command text. The host sets it for a check that
	// reads no pipe and runs a command of its own.
	Text string
	// Observe answers a check that runs no command.
	Observe func(context.Context) (CheckObservation, error)
	// Output opens a second receiver of the checked output for each run,
	// unaffected by later stages.
	Output func() io.Writer
}

// Runs reports that the check judges commands of this program.
func (c *Check) Runs() bool { return c.Observe == nil }

// CheckObservation is the answer of a check that runs no command.
type CheckObservation struct {
	Text string
	// Passed reports that the observation satisfies what it was asked.
	Passed bool
}

// CheckVerdict is what a program's checks found together.
type CheckVerdict struct {
	// Text is the checked command text, one line for each different check.
	Text string
	// Directory is where the checks ran.
	Directory string
	Status    int
	Verdict   string
	// Whole reports that only the whole program says what ran: a check started
	// in another state than the program, or the checks ran in different folders.
	Whole bool
}

// Checks holds the verify commands of one submitted program and their results.
type Checks struct {
	// Reading opens the host's reading of the source for one check, before
	// anything it judges starts. What it returns ends the reading.
	Reading func(context.Context) (ended func(context.Context))

	list []*Check
	mu   sync.Mutex
	runs []*CheckRun
}

// CheckRun is one run of a check. Its check's text says what ran only when it
// is neither Moved nor Altered.
type CheckRun struct {
	Check *Check
	// ExecutionID is the verify command's own recorded execution.
	ExecutionID string
	Directory   string
	// Moved reports another folder than the program started in.
	Moved bool
	// Altered reports other variables, functions, limits or input than the
	// program started with.
	Altered bool
	Status  int
	// Output is what the check's Output opened for this run.
	Output           io.Writer
	settled, stopped bool
}

// Verdict is what this run alone found. One that was stopped or never ended
// passes nothing.
func (r CheckRun) Verdict() string {
	switch {
	case !r.settled || r.stopped:
		return api.SourceVerdictUnverifiable
	case r.Status != 0:
		return api.SourceVerdictFailed
	}
	return api.SourceVerdictPassed
}

// All lists the program's checks in source order.
func (c *Checks) All() []*Check {
	if c == nil {
		return nil
	}
	return c.list
}

func (c *Checks) at(unit string, node commandsurface.NodeID) *Check {
	if c == nil || unit != submittedUnit {
		return nil
	}
	for _, check := range c.list {
		if check.node == node {
			return check
		}
	}
	return nil
}

// judging reports that a piped check judges leading stages of this pipeline.
func (c *Checks) judging(unit string, stages []commandsurface.Statement) bool {
	if c == nil || unit != submittedUnit {
		return false
	}
	return slices.ContainsFunc(c.list, func(check *Check) bool {
		return check.Piped && slices.ContainsFunc(stages[:len(stages)-1], func(last commandsurface.Statement) bool {
			return check.upstream == joinSpans(stages[0].Span, last.Span)
		})
	})
}

func (c *Checks) read(ctx context.Context) func(context.Context) {
	if c.Reading == nil {
		return func(context.Context) {}
	}
	return c.Reading(ctx)
}

func (c *Checks) begin(run CheckRun) *CheckRun {
	if open := run.Check.Output; open != nil {
		run.Output = open()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runs = append(c.runs, &run)
	return &run
}

func (c *Checks) settle(run *CheckRun, status int, stopped bool) {
	c.mu.Lock()
	run.Status, run.stopped, run.settled = status, stopped, true
	c.mu.Unlock()
}

// Ran lists the checks' runs in the order they began.
func (c *Checks) Ran() []CheckRun {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]CheckRun, len(c.runs))
	for i, run := range c.runs {
		out[i] = *run
	}
	return out
}

// Verdict folds the runs of every check: one failed run fails them all, and a
// program whose checks never began passes nothing.
func (c *Checks) Verdict() CheckVerdict {
	ran := c.Ran()
	out := CheckVerdict{Verdict: FoldVerdicts(ran)}
	var texts []string
	for i, run := range ran {
		if !slices.Contains(texts, run.Check.Text) {
			texts = append(texts, run.Check.Text)
		}
		out.Whole = out.Whole || run.Altered || i > 0 && run.Directory != out.Directory
		out.Directory = run.Directory
		if run.Verdict() == out.Verdict {
			out.Status = run.Status
		}
	}
	if len(ran) == 0 {
		for _, check := range c.All() {
			if check.Runs() && !slices.Contains(texts, check.Text) {
				texts = append(texts, check.Text)
			}
		}
	}
	out.Text = strings.Join(texts, "\n")
	return out
}

// FoldVerdicts is what runs found together: every one of them must have passed,
// and there must be at least one.
func FoldVerdicts(runs []CheckRun) string {
	verdict := api.SourceVerdictPassed
	if len(runs) == 0 {
		verdict = api.SourceVerdictUnverifiable
	}
	for _, run := range runs {
		if found := run.Verdict(); found == api.SourceVerdictFailed || verdict == api.SourceVerdictPassed {
			verdict = found
		}
	}
	return verdict
}

const submittedUnit = "submitted"

// checkPlace is a part of the source that decides what a verify inside it
// reads: the stages before it, or nothing.
type checkPlace struct {
	span     toolcontract.SourceSpan
	upstream toolcontract.SourceSpan
	refusal  string
}

func spanHolds(outer, inner toolcontract.SourceSpan) bool {
	return outer.StartByte <= inner.StartByte && inner.EndByte <= outer.EndByte
}

// ReadChecks finds the verify commands of a submitted program and refuses the
// forms that cannot state what they check. It returns nil when there are none.
func ReadChecks(source string, statements []commandsurface.Statement) (*Checks, error) {
	var places []checkPlace
	var found []commandsurface.Statement
	var refusal *commandsurface.SyntaxDiagnostic
	refuse := func(span toolcontract.SourceSpan, expected string) {
		if refusal == nil {
			refusal = &commandsurface.SyntaxDiagnostic{Code: policycode.CommandSyntaxUnsupported, Span: span, Expected: expected}
		}
	}
	const outside = "verify outside functions, loops, traps and backquotes"
	commandsurface.WalkPlan(statements, commandsurface.PlanVisitor{
		Statement: func(s commandsurface.Statement) {
			switch c := s.Command.(type) {
			case commandsurface.BinaryCommand:
				if c.Operator != "|" {
					return
				}
				stages := pipelineStages(c)
				for i, stage := range stages[1:] {
					places = append(places, checkPlace{span: stage.Span, upstream: joinSpans(stages[0].Span, stages[i].Span)})
				}
			case commandsurface.FunctionDeclaration:
				places = append(places, checkPlace{span: c.Span, refusal: outside})
			case commandsurface.TrapCommand:
				places = append(places, checkPlace{span: c.Span, refusal: outside})
			case commandsurface.ForLoop:
				places = append(places, checkPlace{span: c.Span, refusal: outside})
			case commandsurface.WhileLoop:
				places = append(places, checkPlace{span: c.Span, refusal: outside})
			case commandsurface.SimpleCommand:
				if checkStatement(c) {
					found = append(found, s)
				}
			}
		},
		Part: func(node commandsurface.WordNode, _ commandsurface.Place) {
			if part, ok := node.(commandsurface.SubstitutionPart); ok {
				place := checkPlace{span: part.Span}
				if part.Backquotes {
					place.refusal = outside
				}
				places = append(places, place)
			}
		},
	})
	if len(found) == 0 {
		return nil, diagnosticError(refusal)
	}
	checks := &Checks{}
	for _, s := range found {
		check, err := readCheck(s)
		if err != nil {
			return nil, err
		}
		if check == nil {
			continue
		}
		for _, place := range places {
			if place.refusal != "" && spanHolds(place.span, s.Span) {
				refuse(s.Span, place.refusal)
			}
		}
		if place := innermost(places, s.Span); place != nil && place.upstream != (toolcontract.SourceSpan{}) {
			check.Piped, check.upstream = true, place.upstream
			if up := place.upstream; up.StartByte >= 0 && up.StartByte <= up.EndByte && up.EndByte <= len(source) {
				check.Text = source[up.StartByte:up.EndByte]
			}
			if slices.ContainsFunc(found, func(other commandsurface.Statement) bool { return spanHolds(place.upstream, other.Span) }) {
				refuse(s.Span, "one verify in a pipeline")
			}
			if check.Execution != "" {
				refuse(s.Span, "verify pN --execution ID without a pipe")
			}
		}
		for _, redirect := range s.Redirects {
			if redirectsInput(redirect) {
				refuse(redirect.Span, "COMMAND | verify, or verify without input")
			}
		}
		checks.list = append(checks.list, check)
	}
	if err := diagnosticError(refusal); err != nil || len(checks.list) == 0 {
		return nil, err
	}
	return checks, nil
}

func diagnosticError(refusal *commandsurface.SyntaxDiagnostic) error {
	if refusal == nil {
		return nil
	}
	return refusal
}

func joinSpans(first, last toolcontract.SourceSpan) toolcontract.SourceSpan {
	first.EndByte = last.EndByte
	return first
}

func innermost(places []checkPlace, span toolcontract.SourceSpan) *checkPlace {
	holding := slices.DeleteFunc(slices.Clone(places), func(p checkPlace) bool { return !spanHolds(p.span, span) })
	if len(holding) == 0 {
		return nil
	}
	place := slices.MinFunc(holding, func(a, b checkPlace) int {
		return cmp.Compare(a.span.EndByte-a.span.StartByte, b.span.EndByte-b.span.StartByte)
	})
	return &place
}

func checkStatement(c commandsurface.SimpleCommand) bool {
	if len(c.Words) == 0 {
		return false
	}
	name, ok := commandsurface.StaticWordText(c.Words[0])
	return ok && name == CheckCommand
}

func redirectsInput(r commandsurface.ProgramRedirect) bool {
	return r.HereDocument != nil || strings.HasPrefix(r.Operator, "<") && redirectDescriptor(r) == 0
}

// readCheck binds a verify command's own words. It returns nil for its help.
func readCheck(s commandsurface.Statement) (*Check, error) {
	command, _ := s.Command.(commandsurface.SimpleCommand)
	fields := make(Fields, 0, len(command.Words))
	for _, word := range command.Words {
		text, ok := commandsurface.StaticWordText(word)
		if !ok {
			return nil, &commandsurface.SyntaxDiagnostic{Code: policycode.CommandSyntaxUnsupported, Span: word.Span, Expected: "literal verify operands"}
		}
		fields = append(fields, Field{Value: text, Span: word.Span})
	}
	spec, _, err := ResolveCommand(fields)
	if err != nil {
		return nil, err
	}
	invalid := func(span toolcontract.SourceSpan, expected string) error {
		return &commandsurface.SyntaxDiagnostic{Code: policycode.CommandOperandInvalid, Span: span, Expected: expected}
	}
	bound, err := CatalogBinder{}.Bind(spec, fields)
	if err != nil {
		var argv *ArgvError
		if errors.As(err, &argv) {
			return nil, invalid(argv.Span, argv.Expected)
		}
		return nil, err
	}
	if bound.Help {
		return nil, nil
	}
	check := &Check{node: s.ID, Span: s.Span}
	operands := bound.Operands()
	if len(operands) > 1 {
		return nil, invalid(operands[1].Span, spec.Argv)
	}
	if len(operands) == 1 {
		check.Objective = operands[0].Value
	}
	if option, ok := bound.Last("--execution"); ok {
		check.Execution = option.Values[0].Value
		if check.Execution == "" || check.Objective == "" {
			return nil, invalid(s.Span, "verify pN --execution ID")
		}
	}
	if option, ok := bound.Last("--inspection-note"); ok {
		check.InspectionNote = strings.TrimSpace(option.Values[0].Value)
		if check.InspectionNote == "" || check.Execution == "" {
			return nil, invalid(s.Span, "verify pN --execution ID --inspection-note TEXT")
		}
	}
	return check, nil
}
