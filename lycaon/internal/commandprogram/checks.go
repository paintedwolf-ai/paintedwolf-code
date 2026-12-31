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
	// Piped checks judge the pipeline stages before them.
	Piped bool
	// Text is the checked command text. The host sets it for a check that
	// reads no pipe and runs a command of its own.
	Text string
	// Observe answers a check that runs no command.
	Observe func(context.Context) (CheckObservation, error)
	// Output also receives the checked output, unaffected by later stages.
	Output io.Writer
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
	// Directory is where the last check ran.
	Directory string
	Status    int
	Verdict   string
}

// Checks holds the verify commands of one submitted program and their results.
type Checks struct {
	list []*Check
	mu   sync.Mutex
	runs []*checkRun
}

type checkRun struct {
	check     *Check
	directory string
	status    int
	settled   bool
	stopped   bool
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

func (c *Checks) begin(check *Check, directory string) *checkRun {
	run := &checkRun{check: check, directory: directory}
	c.mu.Lock()
	c.runs = append(c.runs, run)
	c.mu.Unlock()
	return run
}

func (c *Checks) settle(run *checkRun, status int, stopped bool) {
	c.mu.Lock()
	run.status, run.stopped, run.settled = status, stopped, true
	c.mu.Unlock()
}

// Verdict folds the runs of the named checks, or of every check. One failed run
// fails them all, and a check that was stopped, never ended or never began
// passes nothing.
func (c *Checks) Verdict(of ...*Check) CheckVerdict {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := CheckVerdict{Verdict: api.SourceVerdictPassed}
	var texts []string
	came := false
	for _, run := range c.runs {
		if len(of) > 0 && !slices.Contains(of, run.check) {
			continue
		}
		came = true
		if !slices.Contains(texts, run.check.Text) {
			texts = append(texts, run.check.Text)
		}
		out.Directory = run.directory
		switch {
		case !run.settled || run.stopped:
			if out.Verdict == api.SourceVerdictPassed {
				out.Verdict, out.Status = api.SourceVerdictUnverifiable, run.status
			}
		case run.status != 0:
			out.Verdict, out.Status = api.SourceVerdictFailed, run.status
		}
	}
	if !came {
		out.Verdict = api.SourceVerdictUnverifiable
		for _, check := range c.list {
			if check.Runs() && (len(of) == 0 || slices.Contains(of, check)) && !slices.Contains(texts, check.Text) {
				texts = append(texts, check.Text)
			}
		}
	}
	out.Text = strings.Join(texts, "\n")
	return out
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
	const outside = "verify outside functions, traps and backquotes"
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
				if c.Name == CheckCommand {
					refuse(c.Span, "a function name other than verify")
				}
				places = append(places, checkPlace{span: c.Span, refusal: outside})
			case commandsurface.TrapCommand:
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
		place := innermost(places, s.Span)
		switch {
		case place == nil:
		case place.refusal != "":
			refuse(s.Span, place.refusal)
		case place.upstream != (toolcontract.SourceSpan{}):
			check.Piped = true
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
	return r.HereDocument != nil || strings.HasPrefix(r.Operator, "<") && r.Descriptor == 0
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
