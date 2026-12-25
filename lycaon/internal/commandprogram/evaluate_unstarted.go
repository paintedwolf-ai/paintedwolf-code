package commandprogram

import (
	"cmp"
	"context"
	"errors"
	"maps"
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

type statementPlace struct {
	unit string
	span toolcontract.SourceSpan
}

func (p statementPlace) holds(inner statementPlace) bool {
	return p.unit == inner.unit && p.span.StartByte <= inner.span.StartByte && inner.span.EndByte <= p.span.EndByte
}

// StatementStarts holds which statements one run began and which ones its stop
// left behind. The foreground program is one run and each background job
// another. Every run's own rest and the rest of a program with its jobs are
// read from these records alone.
type StatementStarts struct {
	unit string
	// origin is the statement a background job runs, zero for the program.
	origin statementPlace
	mu     sync.Mutex
	begun  map[statementKey]int
	places map[statementKey]statementPlace
	// handed holds the statements this run gave to a background job, whose own
	// record says whether they began.
	handed map[statementPlace]bool
	behind map[statementKey]leftStatement
}

type leftStatement struct {
	UnstartedStatement
	// place is the statement's whole span. Statements of an exit trap whose
	// text the source does not hold as it is share one, and are told apart by
	// nothing the agent could read.
	place statementPlace
	// shared marks text any other run of the program can reach too: a function's
	// body or a source unit.
	shared bool
	// atExit marks an exit trap's statement, which follows everything else.
	atExit bool
}

func newStatementStarts(unit string, origin toolcontract.SourceSpan) *StatementStarts {
	return &StatementStarts{unit: unit, origin: statementPlace{unit, origin}, begun: map[statementKey]int{}, places: map[statementKey]statementPlace{}, handed: map[statementPlace]bool{}, behind: map[statementKey]leftStatement{}}
}

// markBegun records the statement once for its run, however often a loop or a
// call returns to it.
func (f *frame) markBegun(ctx context.Context, s commandsurface.Statement) error {
	key, place := statementKey{f.parent.SourceUnitID, s.ID}, statementPlace{f.parent.SourceUnitID, s.Span}
	f.starts.mu.Lock()
	first := f.starts.begun[key] == 0
	if s.Background {
		f.starts.handed[place], first = true, false
	} else {
		f.starts.begun[key]++
		f.starts.places[key] = place
	}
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
	f.leaveAs(leftStatement{shared: f.inSharedText()}, statements)
}

func (f *frame) inSharedText() bool { return f.functions > 0 || f.sources > 0 }

func (f *frame) leaveAs(left leftStatement, statements []commandsurface.Statement) {
	f.starts.mu.Lock()
	defer f.starts.mu.Unlock()
	for _, s := range statements {
		left.place = statementPlace{f.parent.SourceUnitID, s.Span}
		left.UnstartedStatement = UnstartedStatement{SourceUnitID: f.parent.SourceUnitID, Span: s.HeaderSpan()}
		f.starts.behind[statementKey{f.parent.SourceUnitID, s.ID}] = left
	}
}

// within lists the statements directly inside a command that a stop could
// still keep from starting.
func within(command commandsurface.CommandNode) []commandsurface.Statement {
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
		return undecided(&c)
	case commandsurface.CaseStatement:
		var bodies []commandsurface.Statement
		for _, item := range c.Items {
			bodies = append(bodies, item.Body...)
		}
		return bodies
	}
	return nil
}

// undecided lists a conditional's statements from branch on.
func undecided(branch *commandsurface.Conditional) []commandsurface.Statement {
	var out []commandsurface.Statement
	for ; branch != nil; branch = branch.Else {
		out = append(append(out, branch.Condition...), branch.Then...)
	}
	return out
}

func (s *StatementStarts) began(key statementKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.begun[key] > 0
}

// JobStarts is a background job as the program that started it sees it.
type JobStarts struct {
	Starts *StatementStarts
	// Joined reports that the program waited for the job's end.
	Joined bool
	// Ended reports that the job starts nothing more.
	Ended bool
}

// Unstarted lists what this run and the jobs it joined left behind and none of
// them began, each statement once: this run's own source unit first, in source
// order, and exit traps last. What a job still running could begin is not
// listed, and neither is a statement an earlier loop pass or call began.
func (s *StatementStarts) Unstarted(jobs ...JobStarts) []UnstartedStatement {
	if s == nil {
		return nil
	}
	behind, begun := map[statementPlace]leftStatement{}, map[statementPlace]bool{}
	for _, left := range s.read(begun) {
		behind[left.place] = left
	}
	for _, job := range jobs {
		for _, left := range job.Starts.read(begun) {
			if job.Joined {
				behind[left.place] = left
			}
		}
	}
	toCome := func(left leftStatement) bool {
		return slices.ContainsFunc(jobs, func(job JobStarts) bool { return !job.Ended && job.Starts.canReach(left) })
	}
	var out []leftStatement
	for place, left := range behind {
		if !begun[place] && !toCome(left) {
			out = append(out, left)
		}
	}
	slices.SortFunc(out, func(a, b leftStatement) int {
		return cmp.Or(
			compareFalseFirst(a.atExit, b.atExit),
			compareFalseFirst(a.SourceUnitID != s.unit, b.SourceUnitID != s.unit),
			cmp.Compare(a.SourceUnitID, b.SourceUnitID),
			cmp.Compare(a.Span.StartByte, b.Span.StartByte),
		)
	})
	unstarted := make([]UnstartedStatement, len(out))
	for i, left := range out {
		unstarted[i] = left.UnstartedStatement
	}
	return unstarted
}

// canReach reports whether the run could still begin what another left: text
// any run can reach, or a part of its own statement.
func (s *StatementStarts) canReach(left leftStatement) bool {
	return s == nil || left.shared || s.origin.holds(left.place)
}

// read adds the places this run began to begun and returns what it left and
// gave to no job.
func (s *StatementStarts) read(begun map[statementPlace]bool) []leftStatement {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, place := range s.places {
		if s.begun[key] > 0 {
			begun[place] = true
		}
	}
	return slices.DeleteFunc(slices.Collect(maps.Values(s.behind)), func(left leftStatement) bool { return s.handed[left.place] })
}

func compareFalseFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}
