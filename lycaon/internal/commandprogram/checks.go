package commandprogram

import (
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
	// Piped checks judge the pipeline stages before them, which hold the
	// statements in judged and end with the stage last.
	Piped  bool
	last   commandsurface.NodeID
	judged map[commandsurface.NodeID]bool
	// quoted reports a place inside backquotes, where the source may spell the
	// checked commands with further backslashes.
	quoted bool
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
	// Directory is where the checks ran, or where the program started when only
	// the whole program says what ran.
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
	// anything it judges starts.
	Reading func(context.Context) SourceReading

	list []*Check
	mu   sync.Mutex
	runs []*CheckRun
	// bookkept are the checks with a run that judged only record changes.
	bookkept []*Check
}

// SourceReading is the host's reading of the source around one check.
type SourceReading interface {
	// Judged marks ctx for the commands that the check judges.
	Judged(ctx context.Context) context.Context
	End(ctx context.Context)
}

// checkRound is one evaluation of a while or until condition, with the round
// of the condition it stands in.
type checkRound struct {
	loop   *commandsurface.WhileLoop
	parent *checkRound
}

// replaces reports that r asks again what earlier asked.
func (r *checkRound) replaces(earlier *checkRound) bool {
	for ; r != nil; r = r.parent {
		for e := earlier; e != nil; e = e.parent {
			if e.loop == r.loop && e != r {
				return true
			}
		}
	}
	return false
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
	// program started with, or a text that stands in backquotes.
	Altered bool
	Status  int
	// Output is what the check's Output opened for this run.
	Output io.Writer
	// Reading is what the program's Checks opened for this run.
	Reading          SourceReading
	origin           string
	round            *checkRound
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

// judged counts the leading stages of this pipeline that a piped check judges.
func (c *Checks) judged(unit string, stages []commandsurface.Statement) int {
	if c == nil || unit != submittedUnit {
		return 0
	}
	for i, last := range stages[:len(stages)-1] {
		if slices.ContainsFunc(c.list, func(check *Check) bool {
			return check.Piped && check.last == last.ID
		}) {
			return i + 1
		}
	}
	return 0
}

// judges reports that a piped check of the submitted source judges a statement.
func (c *Checks) judges(statement commandsurface.NodeID) bool {
	return slices.ContainsFunc(c.All(), func(check *Check) bool { return check.judged[statement] })
}

func (c *Checks) read(ctx context.Context) SourceReading {
	if c.Reading == nil {
		return nil
	}
	return c.Reading(ctx)
}

func judgedContext(ctx context.Context, reading SourceReading) context.Context {
	if reading == nil {
		return ctx
	}
	return reading.Judged(ctx)
}

func endReading(ctx context.Context, reading SourceReading) {
	if reading != nil {
		reading.End(ctx)
	}
}

// begin starts a run. The condition of a while or until loop asks again and
// again, and only its last answer counts, so a run there replaces what earlier
// rounds of the same condition found.
func (c *Checks) begin(run CheckRun) *CheckRun {
	if open := run.Check.Output; open != nil {
		run.Output = open()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runs = slices.DeleteFunc(c.runs, func(earlier *CheckRun) bool { return run.round.replaces(earlier.round) })
	c.runs = append(c.runs, &run)
	return &run
}

// settle ends a run. One whose commands only changed the session's own records
// checked nothing, whether it succeeded or failed, so it does not count.
func (c *Checks) settle(run *CheckRun, status int, stopped, bookkeeping bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run.Status, run.stopped, run.settled = status, stopped, true
	if bookkeeping {
		c.runs = slices.DeleteFunc(c.runs, func(counted *CheckRun) bool { return counted == run })
		c.bookkept = append(c.bookkept, run.Check)
	}
}

// OnlyBookkeeping reports that every check ran and none of them checked
// anything but changes of the session's own records.
func (c *Checks) OnlyBookkeeping() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bookkept) > 0 && len(c.runs) == 0 &&
		!slices.ContainsFunc(c.list, func(check *Check) bool { return check.Runs() && !slices.Contains(c.bookkept, check) })
}

// Ran lists the checks' runs that count, in the order they began.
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
	var origin string
	for i, run := range ran {
		if !slices.Contains(texts, run.Check.Text) {
			texts = append(texts, run.Check.Text)
		}
		out.Whole = out.Whole || run.Altered || i > 0 && run.Directory != out.Directory
		out.Directory = run.Directory
		origin = run.origin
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
	if out.Whole {
		out.Directory = origin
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
// reads: the stages before it, or nothing. A function's body reads whatever
// its caller pipes in, which the source does not state.
type checkPlace struct {
	statements []commandsurface.Statement
	before     []commandsurface.Statement
	quoted     bool
}

// statementsIn names the statements at any depth of list.
func statementsIn(list []commandsurface.Statement) map[commandsurface.NodeID]bool {
	out := make(map[commandsurface.NodeID]bool)
	commandsurface.WalkPlan(list, commandsurface.PlanVisitor{Statement: func(s commandsurface.Statement) { out[s.ID] = true }})
	return out
}

// sourceOf is the source text of consecutive pipeline stages, with the
// here-document texts that stand on later lines.
func sourceOf(source string, stages []commandsurface.Statement) string {
	head := stages[0].Head
	head.EndByte = stages[len(stages)-1].Head.EndByte
	texts := []toolcontract.SourceSpan{head}
	for _, stage := range stages {
		for _, document := range stage.Documents {
			if document.StartByte >= head.EndByte {
				texts = append(texts, document)
			}
		}
	}
	out := make([]string, len(texts))
	for i, text := range texts {
		if text.StartByte < 0 || text.StartByte > text.EndByte || text.EndByte > len(source) {
			return ""
		}
		out[i] = source[text.StartByte:text.EndByte]
	}
	return strings.Join(out, "\n")
}

// ReadChecks finds the verify commands of a submitted program and refuses the
// forms that cannot state what they check. It returns nil when there are none.
func ReadChecks(source string, statements []commandsurface.Statement) (*Checks, error) {
	var places []checkPlace
	joined := make(map[commandsurface.NodeID]bool)
	var found []commandsurface.Statement
	var refusal *commandsurface.SyntaxDiagnostic
	refuse := func(span toolcontract.SourceSpan, expected string) {
		if refusal == nil {
			refusal = &commandsurface.SyntaxDiagnostic{Code: policycode.CommandSyntaxUnsupported, Span: span, Expected: expected}
		}
	}
	commandsurface.WalkPlan(statements, commandsurface.PlanVisitor{
		Statement: func(s commandsurface.Statement) {
			switch c := s.Command.(type) {
			case commandsurface.BinaryCommand:
				if c.Operator != "|" || joined[s.ID] {
					return
				}
				stages := pipelineStages(c, func(pipe commandsurface.Statement) { joined[pipe.ID] = true })
				for i := range stages[1:] {
					places = append(places, checkPlace{statements: stages[i+1 : i+2], before: stages[:i+1]})
				}
			case commandsurface.FunctionDeclaration:
				places = append(places, checkPlace{statements: []commandsurface.Statement{c.Body}})
			case commandsurface.SimpleCommand:
				if checkStatement(c) {
					found = append(found, s)
				}
			}
		},
		Part: func(node commandsurface.WordNode, _ commandsurface.Place) {
			if part, ok := node.(commandsurface.SubstitutionPart); ok {
				places = append(places, checkPlace{statements: part.Statements, quoted: part.Backquotes})
			}
		},
	})
	if len(found) == 0 {
		return nil, diagnosticError(refusal)
	}
	checks := &Checks{}
	// A walk comes to a place before the places inside it, so the last place
	// that holds a verify is the innermost.
	innermost := make(map[commandsurface.NodeID]*checkPlace)
	quoted := make(map[commandsurface.NodeID]bool)
	for i, place := range places {
		held := statementsIn(place.statements)
		for _, s := range found {
			if held[s.ID] {
				innermost[s.ID], quoted[s.ID] = &places[i], quoted[s.ID] || place.quoted
			}
		}
	}
	for _, s := range found {
		check, err := readCheck(s)
		if err != nil {
			return nil, err
		}
		if check == nil {
			continue
		}
		check.quoted = quoted[s.ID]
		if place := innermost[s.ID]; place != nil && len(place.before) > 0 {
			// Every part of a trap's text that needs unquoting has the same span.
			if place.before[0].Head == place.statements[0].Head {
				refuse(s.Span, "COMMAND | verify in a trap in plain single quotes")
			}
			check.Piped, check.last, check.judged = true, place.before[len(place.before)-1].ID, statementsIn(place.before)
			check.Text = sourceOf(source, place.before)
			if slices.ContainsFunc(found, func(other commandsurface.Statement) bool { return check.judged[other.ID] }) {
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
