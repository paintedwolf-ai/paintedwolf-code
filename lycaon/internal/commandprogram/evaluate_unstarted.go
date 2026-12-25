package commandprogram

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// UnstartedStatement is a statement the program's stop left unstarted.
type UnstartedStatement struct {
	SourceUnitID string
	Span         toolcontract.SourceSpan
}

type statementKey struct {
	unit string
	node commandsurface.NodeID
}

// statementStarts holds which statements one run began and which ones its stop
// left behind. The foreground program is one run and each background job
// another, so a function both call belongs to each on its own.
type statementStarts struct {
	mu     sync.Mutex
	begun  map[statementKey]int
	behind map[statementKey]UnstartedStatement
}

func newStatementStarts() *statementStarts {
	return &statementStarts{begun: map[statementKey]int{}, behind: map[statementKey]UnstartedStatement{}}
}

// markBegun records the statement once for its run, however often a loop or a
// call returns to it.
func (f *frame) markBegun(ctx context.Context, s commandsurface.Statement) error {
	key := statementKey{f.parent.SourceUnitID, s.ID}
	f.starts.mu.Lock()
	first := f.starts.begun[key] == 0
	f.starts.begun[key]++
	f.starts.mu.Unlock()
	if !first || f.e.ports.Executions == nil {
		return nil
	}
	return f.e.ports.Executions.BeginStatement(ctx, s.ID)
}

// operationStreams are the descriptors of one statement's operation.
type operationStreams struct {
	descriptorFrame
	frame     *frame
	statement commandsurface.Statement
	held      sync.Once
}

func (f *frame) streamsFor(s commandsurface.Statement) *operationStreams {
	return &operationStreams{descriptorFrame: f.io, frame: f, statement: s}
}

// enclosing is the descriptors without the statement's own redirects, whose
// failure is the statement's own.
func (o *operationStreams) enclosing() descriptorFrame {
	d := o.descriptorFrame
	if len(o.statement.Redirects) > 0 && d.scope != nil {
		d.scope = d.scope.base.scope
	}
	return d
}

// holdBack takes back that the statement began: its operation needed a file an
// enclosing group could not open. If a substitution of it already ran, it did
// begin.
func (o *operationStreams) holdBack() {
	starts, unit := o.frame.starts, o.frame.parent.SourceUnitID
	starts.mu.Lock()
	defer starts.mu.Unlock()
	for _, inner := range commandsurface.ExecutionLocations([]commandsurface.Statement{o.statement}) {
		if inner.ID != o.statement.ID && starts.begun[statementKey{unit, inner.ID}] > 0 {
			return
		}
	}
	starts.begun[statementKey{unit, o.statement.ID}]--
}

func (o *operationStreams) CheckOutputAdmission(ctx context.Context) error {
	if err := o.enclosing().CheckOutputAdmission(ctx); err != nil {
		o.held.Do(o.holdBack)
		return err
	}
	return o.descriptorFrame.CheckOutputAdmission(ctx)
}

func (o *operationStreams) PrepareStreams(ctx context.Context) (Streams, error) {
	if _, err := o.enclosing().PrepareStreams(ctx); err != nil {
		o.held.Do(o.holdBack)
		return Streams{}, err
	}
	return o.descriptorFrame.PrepareStreams(ctx)
}

// halted reports that err ends this run here. A stream its reader closed ends
// without stopping the run.
func (f *frame) halted(err error) bool {
	if err == nil || f.state.latch.Contained() {
		return false
	}
	_, stopped := f.state.latch.Stop()
	return stopped || !errors.Is(err, ErrConsumerClosed)
}

// leave records statements the halted run does not come to.
func (f *frame) leave(statements ...commandsurface.Statement) {
	f.starts.mu.Lock()
	defer f.starts.mu.Unlock()
	for _, s := range statements {
		f.starts.behind[statementKey{f.parent.SourceUnitID, s.ID}] = UnstartedStatement{SourceUnitID: f.parent.SourceUnitID, Span: s.HeaderSpan()}
	}
}

// inside lists the statements directly within a halted command, without the
// branches it had already decided against.
func (s *statementStarts) inside(unit string, command commandsurface.CommandNode) []commandsurface.Statement {
	switch c := command.(type) {
	case commandsurface.StatementGroup:
		return c.Statements
	case commandsurface.TimedCommand:
		return c.Pipeline
	case commandsurface.BinaryCommand:
		if c.Operator == "|" {
			return pipelineStages(c)
		}
		return []commandsurface.Statement{c.Left, c.Right}
	case commandsurface.ForLoop:
		return c.Body
	case commandsurface.WhileLoop:
		return slices.Concat(c.Condition, c.Body)
	case commandsurface.Conditional:
		return s.undecidedBranches(unit, &c)
	case commandsurface.CaseStatement:
		var bodies []commandsurface.Statement
		for _, item := range c.Items {
			if s.began(unit, item.Body) {
				return nil
			}
			bodies = append(bodies, item.Body...)
		}
		return bodies
	}
	return nil
}

func (s *statementStarts) undecidedBranches(unit string, branch *commandsurface.Conditional) []commandsurface.Statement {
	var out []commandsurface.Statement
	for ; branch != nil; branch = branch.Else {
		if s.began(unit, branch.Then) {
			return nil
		}
		if s.began(unit, branch.Condition) {
			out = nil
		}
		out = append(append(out, branch.Condition...), branch.Then...)
	}
	return out
}

func (s *statementStarts) began(unit string, list []commandsurface.Statement) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(list, func(v commandsurface.Statement) bool { return s.begun[statementKey{unit, v.ID}] > 0 })
}

// unstarted lists what the run left behind in source order, the statements of
// its own source unit first. A statement an earlier loop pass or call began is
// not among them.
func (s *statementStarts) unstarted(unit string) []UnstartedStatement {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []UnstartedStatement
	for key, left := range s.behind {
		if s.begun[key] == 0 {
			out = append(out, left)
		}
	}
	slices.SortFunc(out, func(a, b UnstartedStatement) int {
		if (a.SourceUnitID == unit) != (b.SourceUnitID == unit) {
			if a.SourceUnitID == unit {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.SourceUnitID, b.SourceUnitID), cmp.Compare(a.Span.StartByte, b.Span.StartByte))
	})
	return out
}

// StoppedJobError is a background job's stop with the statements it left
// unstarted.
type StoppedJobError struct {
	Unstarted []UnstartedStatement
	Err       error
}

func (e *StoppedJobError) Error() string { return e.Err.Error() }
func (e *StoppedJobError) Unwrap() error { return e.Err }
