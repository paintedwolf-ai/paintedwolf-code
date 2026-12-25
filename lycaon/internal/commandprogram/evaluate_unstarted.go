package commandprogram

import (
	"cmp"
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

// statementStarts holds which statements began and which ones a stop left
// behind. A statement a loop or function began earlier is never left behind.
type statementStarts struct {
	mu     sync.Mutex
	begun  map[statementKey]bool
	behind map[statementKey]leftStatement
}

type leftStatement struct {
	UnstartedStatement
	// shared marks function and sourced statements, which a job can still run.
	shared bool
}

func (f *frame) markBegun(s commandsurface.Statement) {
	starts := &f.e.starts
	starts.mu.Lock()
	defer starts.mu.Unlock()
	if starts.begun == nil {
		starts.begun = map[statementKey]bool{}
	}
	starts.begun[statementKey{f.parent.SourceUnitID, s.ID}] = true
}

// halted reports that err ends the foreground program here. A
// background job reports its own end, and a stream its reader closed ends
// without stopping the program.
func (f *frame) halted(err error) bool {
	if err == nil || f.job || f.state.latch.Contained() {
		return false
	}
	_, stopped := f.state.latch.Stop()
	return stopped || !errors.Is(err, ErrConsumerClosed)
}

// leave records statements the halted program does not come to.
func (f *frame) leave(statements ...commandsurface.Statement) {
	starts := &f.e.starts
	starts.mu.Lock()
	defer starts.mu.Unlock()
	if starts.behind == nil {
		starts.behind = map[statementKey]leftStatement{}
	}
	for _, s := range statements {
		starts.behind[statementKey{f.parent.SourceUnitID, s.ID}] = leftStatement{
			UnstartedStatement: UnstartedStatement{SourceUnitID: f.parent.SourceUnitID, Span: s.Span},
			shared:             f.functions > 0 || f.sources > 0,
		}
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
	return slices.ContainsFunc(list, func(v commandsurface.Statement) bool { return s.begun[statementKey{unit, v.ID}] })
}

// unstarted lists what the stop left behind in source order, the submitted
// program first.
func (s *statementStarts) unstarted(program string, jobs bool) []UnstartedStatement {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []UnstartedStatement
	for key, left := range s.behind {
		if !s.begun[key] && (!left.shared || !jobs) {
			out = append(out, left.UnstartedStatement)
		}
	}
	rank := func(v UnstartedStatement) int {
		if v.SourceUnitID == program {
			return 0
		}
		return 1
	}
	slices.SortFunc(out, func(a, b UnstartedStatement) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.SourceUnitID, b.SourceUnitID), cmp.Compare(a.Span.StartByte, b.Span.StartByte))
	})
	return out
}
