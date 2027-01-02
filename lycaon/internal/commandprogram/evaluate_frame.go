package commandprogram

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// frameState is what statements sharing one frame observe and mutate: braces,
// function bodies and sourced units share it; ( ), $( ), pipeline stages and
// background jobs receive an isolated copy with their own status control.
type declaredFunction struct {
	decl       commandsurface.FunctionDeclaration
	written    ContentOrigins
	unit       string
	sourceUnit string
}

type frameState struct {
	vars      *Variables
	functions map[string]declaredFunction
	latch     *OutcomeLatch
	control   *StatusControl
	dispatch  Dispatch
	expander  *WordExpander
	lastJob   string
	hasJob    bool
	// last is the most recent settled execution in this state; a pipeline
	// stage reports it as the stage producer.
	last             *ChildRecord
	pipeStatus       []int
	singlePipeStatus int
	hasSinglePipe    bool
	options          shellOptions
	directory        string
	exitTrap         exitTrap
	// limits are what ulimit reported or set for later external children.
	limits *childLimits
}

// exitTrap is a trap's body with the source unit it was written in.
type exitTrap struct {
	statements       []commandsurface.Statement
	unit, sourceUnit string
	// shared reports that another run can set the same trap.
	shared bool
}

// shellOptions are the fixed set options: errexit and nounset. Pipelines
// always report the rightmost failure, so pipefail is not a toggle.
type shellOptions struct{ errexit, nounset bool }

// frame is one lexical evaluation context. Values are copied for nested
// contexts; state, publication and the shared evaluation are pointers.
type frame struct {
	e      *evaluation
	wait   *ExecutionWait
	state  *frameState
	parent toolcontract.OperationInvocation
	starts *StatementStarts
	// start is the statement this frame is in.
	start *statementStart
	// rest is what the statement being run could still come to; a conditional
	// or case narrows it as it decides.
	rest       *[]commandsurface.Statement
	unit       string
	io         descriptorFrame
	activeHost *childRun
	publish    *eligibility
	positional []string
	// prefix holds a function call's NAME=value prefixes: visible to the body
	// and exported to its dispatches, never stored in the caller's frame.
	prefix map[string]scalarAssignment
	// given is where the content of positional and prefix came from, and written
	// where the text of the unit being run did.
	given, written    ContentOrigins
	substs            *substitutionStatus
	procSubst         *procSubstScope
	inStatement       bool
	producerPipe      *BytePipe
	pipelineRedirects *[]*descriptorScope
	// pipelinePosition is what a pipe connects this frame's commands to.
	pipelinePosition toolcontract.PipelinePosition
	// times is the account of the innermost time clause this frame runs in.
	times      *ProcessTimes
	loops      int
	functions  int
	sources    int
	returnable bool
	// errexitIgnored marks contexts whose failure never exits: conditions,
	// the non-final side of && and ||, and negated statements.
	errexitIgnored bool
	// resumable marks the submitted list itself, whose commands an interrupted
	// program can continue from.
	resumable bool
	// check notes unhandled failures for a verify that judges this frame, and
	// failureHandled marks where the checked commands handle one themselves.
	check          *checkScope
	failureHandled bool
	// work notes what the commands of this frame do for a verify that judges them.
	work *judgedWork
	// upstream are the pipeline stages before the one this frame runs in.
	upstream *upstreamStages
	// judged marks commands a verify judges, and round the loop condition they
	// stand in.
	judged bool
	round  *checkRound
}

// substitutionStatus retains the ordinary statuses of the substitutions one
// command's expansion reached. The first nonzero one prevents its dispatch.
type substitutionStatus struct {
	mu                  sync.Mutex
	last, failed        int
	lastID, failedID    string
	reached, hasFailure bool
}

func (s *substitutionStatus) record(executionID string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reached, s.last, s.lastID = true, status, executionID
	if status != 0 && !s.hasFailure {
		s.hasFailure, s.failed, s.failedID = true, status, executionID
	}
}

// eligibility collects whether every producer under a redirected statement was
// typed publication eligible. Pipeline stages may report concurrently.
type eligibility struct {
	mu     sync.Mutex
	ok     bool
	reason string
}

func newEligibility() *eligibility { return &eligibility{ok: true} }
func (p *eligibility) mark(eligible bool) {
	p.markWithReason(eligible, "")
}
func (p *eligibility) markWithReason(eligible bool, reason string) {
	p.mu.Lock()
	if !eligible {
		p.ok = false
		if p.reason == "" && reason != "" {
			p.reason = reason
		}
	}
	p.mu.Unlock()
}
func (p *eligibility) eligible() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ok
}
func (p *eligibility) ineligibilityReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reason
}

func ineligibilityReason(command string, result toolcontract.ProducerResult) string {
	if command == "" {
		command = "a command"
	}
	return fmt.Sprintf("%s ended with %d", visibleDiagnosticText(command), result.Status)
}

func visibleDiagnosticText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
				if r <= 0xff {
					_, _ = fmt.Fprintf(&b, `\x%02x`, r)
				} else {
					_, _ = fmt.Fprintf(&b, `\u%04x`, r)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// rootVariables are the variables a program of this call starts with.
func (e *evaluation) rootVariables(ctx context.Context) (*Variables, error) {
	vars, err := NewVariables(ctx, e.ports.Memory, e.programName, e.ports.Environment, nil)
	if err != nil {
		return nil, err
	}
	if len(e.ports.SecretBindings) > 0 {
		if err := vars.SeedSecrets(ctx, e.ports.SecretMarks.bindings(e.ports.SecretBindings)); err != nil {
			vars.Close()
			return nil, err
		}
	} else if e.ports.SecretBindingLoader != nil {
		vars.SetSecretBindingLoader(func() (map[string]string, error) {
			loaded, err := e.ports.SecretBindingLoader()
			return e.ports.SecretMarks.bindings(loaded), err
		})
	}
	return vars, nil
}

func (e *evaluation) rootFrame(ctx context.Context) (*frame, func(), error) {
	latch := &OutcomeLatch{}
	control, err := NewStatusControl(latch)
	if err != nil {
		return nil, nil, err
	}
	expander, err := NewWordExpander(ExpanderPorts{Substitutions: e, Files: e.ports.Dispatch.Files().Globs, Memory: e.ports.Memory})
	if err != nil {
		return nil, nil, err
	}
	vars, err := e.rootVariables(ctx)
	if err != nil {
		return nil, nil, err
	}
	state := &frameState{vars: vars, functions: map[string]declaredFunction{}, latch: latch, control: control, dispatch: e.ports.Dispatch, expander: expander, limits: &childLimits{}}
	f := &frame{e: e, state: state, parent: e.ports.Invocation, starts: newStatementStarts(e.ports.Invocation.SourceUnitID, toolcontract.SourceSpan{}), unit: e.programName, io: descriptorFrame{streams: e.ports.Streams.withDefaults()}, publish: newEligibility()}
	if dir, ok := e.ports.Dispatch.(DirectoryFrame); ok {
		state.directory = dir.Directory()
		if err := f.exportVariable(ctx, "PWD", state.directory); err != nil {
			vars.Close()
			return nil, nil, err
		}
	}
	activity := e.waits.start()
	e.waits.foreground = activity
	f.wait = activity
	f.io.wait = activity
	return f, func() { activity.finish(); vars.Close() }, nil
}

// isolate copies variables and functions into a new state with its own status
// control and a forked directory. A nil latch shares the parent's host stops.
func (f *frame) isolate(ctx context.Context, latch *OutcomeLatch) (*frame, func(), error) {
	if latch == nil {
		latch = f.state.latch
	}
	control, err := NewStatusControl(latch)
	if err != nil {
		return nil, nil, err
	}
	if f.state.control != nil {
		control.status = f.state.control.Status()
		control.comparison = f.state.control.comparison
	}
	vars, err := f.state.vars.Clone(ctx)
	if err != nil {
		return nil, nil, err
	}
	for name, a := range f.prefix {
		err := a.apply(ctx, vars, name, false)
		if err == nil {
			err = vars.Export(ctx, name)
		}
		if err == nil {
			err = vars.describe(ctx, name, a.text)
		}
		if err != nil {
			vars.Close()
			return nil, nil, err
		}
	}
	dispatch, releaseDispatch, err := f.state.dispatch.Fork(ctx)
	if err != nil {
		vars.Close()
		return nil, nil, err
	}
	functions := make(map[string]declaredFunction, len(f.state.functions))
	for name, decl := range f.state.functions {
		functions[name] = decl
	}
	expander := *f.state.expander
	expander.files = dispatch.Files().Globs
	g := *f
	g.state = &frameState{vars: vars, functions: functions, latch: latch, control: control, dispatch: dispatch, expander: &expander, lastJob: f.state.lastJob, hasJob: f.state.hasJob, pipeStatus: append([]int(nil), f.state.pipeStatus...), singlePipeStatus: f.state.singlePipeStatus, hasSinglePipe: f.state.hasSinglePipe, options: f.state.options, directory: f.state.directory, limits: f.state.limits.clone()}
	g.publish, g.prefix, g.substs, g.procSubst, g.inStatement, g.producerPipe, g.pipelineRedirects = newEligibility(), nil, nil, nil, false, nil, nil
	return &g, func() { releaseDispatch(); vars.Close() }, nil
}

// syncDirectory records a directory change of the frame's dispatch the way
// cd does in a shell: OLDPWD takes the old directory and PWD the new one,
// both exported. An assignment to PWD stays until the next change.
func (f *frame) syncDirectory(ctx context.Context, moved bool) error {
	dir, ok := f.state.dispatch.(DirectoryFrame)
	if !ok {
		return nil
	}
	current := dir.Directory()
	if !moved && current == f.state.directory {
		return nil
	}
	previous := f.state.directory
	f.state.directory = current
	if err := f.exportVariable(ctx, "OLDPWD", previous); err != nil {
		return err
	}
	return f.exportVariable(ctx, "PWD", current)
}

func (f *frame) exportVariable(ctx context.Context, name, value string) error {
	if err := f.state.vars.Assign(ctx, name, value); err != nil {
		return err
	}
	return f.state.vars.Export(ctx, name)
}

// DirectoryFrame is implemented by a Dispatch frame with a working
// directory: the absolute path PWD holds after each cd.
type DirectoryFrame interface {
	Directory() string
}

// environment is the exported NAME=value list for one dispatch, with this
// frame's function prefixes and the statement's own prefixes applied to that
// dispatch only.
func (f *frame) environment(ctx context.Context, prefix []assignment) ([]string, []string, func(), error) {
	release, err := f.e.ports.Memory.Reserve(ctx, int64(len(f.prefix)+len(prefix))*64)
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	overrides := make(map[string]scalarAssignment, len(f.prefix)+len(prefix))
	for name, value := range f.prefix {
		overrides[name] = value
	}
	for _, a := range prefix {
		overrides[a.name] = a.scalar()
	}
	return f.state.vars.Environment(ctx, overrides)
}

type assignment struct {
	missingFolder string
	loc           commandsurface.SyntaxLocation
	name, value   string
	// text is the assignment's source text.
	text       string
	unset      []UnsetExpansion
	index      int64
	hasIndex   bool
	appendMode bool
	array      bool
	items      []scalarAssignment
}

// syncWriter serializes concurrent stage writes to one shared stream.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// Beneath is the stream that the writes go to.
func (s *syncWriter) Beneath() io.Writer { return s.w }

func (s *syncWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}
