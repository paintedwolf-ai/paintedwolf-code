package commandprogram

import (
	"cmp"
	"context"
	"errors"
	"io"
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
	begun  map[statementKey]bool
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
	return &StatementStarts{unit: unit, origin: statementPlace{unit, origin}, begun: map[statementKey]bool{}, places: map[statementKey]statementPlace{}, handed: map[statementPlace]bool{}, behind: map[statementKey]leftStatement{}}
}

// statementStart is one run's arrival at a statement. The statement begins once
// it is certain that the files around it open: at the arrival if they are open
// already, else when its operation has its streams, when a part of it begins, or
// when it ends without one of them having been refused. Memory and ledger learn
// of it at that point, so neither ever takes it back.
type statementStart struct {
	starts    *StatementStarts
	recorder  ExecutionRecorder
	around    descriptorFrame
	key       statementKey
	place     statementPlace
	enclosing *statementStart
	begun     bool
}

func (f *frame) arrive(ctx context.Context, s commandsurface.Statement) (*statementStart, error) {
	unit := f.parent.SourceUnitID
	start := &statementStart{starts: f.starts, recorder: f.e.ports.Executions, around: f.io, key: statementKey{unit, s.ID}, place: statementPlace{unit, s.Span}, enclosing: f.start}
	if !f.io.settled() {
		return start, nil
	}
	err := start.begin(ctx)
	return start, err
}

// begin records the statement and those around it, once for their run however
// often a loop or a call returns to them.
func (s *statementStart) begin(ctx context.Context) error {
	for ; s != nil; s = s.enclosing {
		s.starts.mu.Lock()
		known, first := s.begun, !s.starts.begun[s.key]
		s.begun, s.starts.begun[s.key], s.starts.places[s.key] = true, true, s.place
		s.starts.mu.Unlock()
		if known {
			return nil
		}
		if !first || s.recorder == nil {
			continue
		}
		if err := s.recorder.ReachNode(ctx, s.key.node); err != nil {
			return err
		}
	}
	return nil
}

// heldBack reports that a file around the statement was refused before the
// statement began.
func (s *statementStart) heldBack() bool {
	if s == nil || !s.around.refused() {
		return false
	}
	s.starts.mu.Lock()
	defer s.starts.mu.Unlock()
	return !s.begun
}

func (s *statementStart) end(ctx context.Context) error {
	if s.heldBack() {
		return nil
	}
	return s.begin(ctx)
}

// reachPart records that the run came to a substitution or a redirection, and
// with it to the statement it is part of.
func (f *frame) reachPart(ctx context.Context, part commandsurface.SyntaxLocation) error {
	if err := f.start.begin(ctx); err != nil {
		return err
	}
	key := statementKey{f.parent.SourceUnitID, part.ID}
	f.starts.mu.Lock()
	first := !f.starts.begun[key]
	f.starts.begun[key] = true
	f.starts.mu.Unlock()
	if !first || f.e.ports.Executions == nil {
		return nil
	}
	return f.e.ports.Executions.ReachNode(ctx, part.ID)
}

// handOver records that a background job runs the statement.
func (s *StatementStarts) handOver(place statementPlace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handed[place] = true
}

func (s *StatementStarts) wasHandedOver(place statementPlace) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handed[place]
}

// operationStreams are the descriptors of one statement's operation.
type operationStreams struct {
	descriptorFrame
	start       *statementStart
	statement   commandsurface.Statement
	prepared    Streams
	hasPrepared bool
}

func (f *frame) streamsFor(s commandsurface.Statement) *operationStreams {
	return &operationStreams{descriptorFrame: f.io, start: f.start, statement: s}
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

func (o *operationStreams) PrepareStreams(ctx context.Context) (Streams, error) {
	if _, err := o.enclosing().PrepareStreams(ctx); err != nil {
		return Streams{}, err
	}
	if err := o.start.begin(ctx); err != nil {
		return Streams{}, err
	}
	streams, err := o.descriptorFrame.PrepareStreams(ctx)
	if err == nil {
		o.prepared = streams
		o.hasPrepared = true
	}
	return streams, err
}

func (o *operationStreams) effectiveInput() io.Reader {
	if o.hasPrepared {
		return o.prepared.Input
	}
	return o.descriptorFrame.streams.Input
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

// leave records statements the halted run does not come to. Those of a statement
// that was held back are left with it.
func (f *frame) leave(statements ...commandsurface.Statement) {
	if f.start.heldBack() {
		return
	}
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
		return caseBodies(c.Items)
	}
	return nil
}

// caseBodies keeps arm order so each miss can drop its body from the front.
func caseBodies(items []commandsurface.CaseItem) []commandsurface.Statement {
	var bodies []commandsurface.Statement
	for _, item := range items {
		bodies = append(bodies, item.Body...)
	}
	return bodies
}

// undecided places each condition before its body so a false branch drops both together.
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
	return s.begun[key]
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
		if s.begun[key] {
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
