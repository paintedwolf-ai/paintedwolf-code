package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OperationFact is something an operation does that a rule can be about.
type OperationFact string

const (
	// FactStartsWorker starts a worker on the agent in agent_type.
	FactStartsWorker OperationFact = "starts_worker"
	// FactContinuesWorker starts a further round of a worker. agent_type, if set,
	// is the agent it goes on with.
	FactContinuesWorker OperationFact = "continues_worker"
	// FactDelegates hands planned work to workers.
	FactDelegates OperationFact = "delegates"
	// FactProposesWorkflow puts a workflow in front of the person.
	FactProposesWorkflow OperationFact = "proposes_workflow"
	// FactLeavesPhase takes an exit of a workflow's phase.
	FactLeavesPhase OperationFact = "leaves_phase"
	// FactDefersPhaseExit settles the phase, so the same turn owes no exit.
	FactDefersPhaseExit OperationFact = "defers_phase_exit"
	// FactChangesFiles writes files of the project.
	FactChangesFiles OperationFact = "changes_files"
	// FactNeedsFolder has no meaning without a folder in the project.
	FactNeedsFolder OperationFact = "needs_folder"
)

var validOperationFacts = []OperationFact{
	FactStartsWorker, FactContinuesWorker, FactDelegates, FactProposesWorkflow, FactLeavesPhase, FactDefersPhaseExit,
	FactChangesFiles, FactNeedsFolder,
}

// validateFacts requires a statement of every operation. An operation that says
// nothing would pass each rule about what it does.
func (op *WriteOperation) validateFacts(cols map[string]WriteColumnSpec) error {
	if op.Facts == nil {
		return fmt.Errorf("states no facts; rules know the operation by them: one of %v, or []", validOperationFacts)
	}
	for i, fact := range op.Facts {
		if !slices.Contains(validOperationFacts, fact) || slices.Contains(op.Facts[:i], fact) {
			return fmt.Errorf("fact %q is unknown or repeated", fact)
		}
	}
	if op.Effect == EffectWorkspace && !op.Is(FactChangesFiles) {
		return fmt.Errorf("effect %q needs the fact %q", op.Effect, FactChangesFiles)
	}
	if op.Is(FactStartsWorker) && cols["agent_type"].Authority != ColumnAgent {
		return errors.New("an operation that starts a worker needs the column agent_type")
	}
	return nil
}

// Is reports whether the operation declares the fact.
func (op WriteOperation) Is(fact OperationFact) bool { return slices.Contains(op.Facts, fact) }

var operationsByID = sync.OnceValue(func() map[string]WriteOperation {
	out := map[string]WriteOperation{}
	for _, relation := range compiled {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			out[op.ID] = op
		}
	}
	return out
})

// OperationNamed returns the compiled operation with this lasting name.
func OperationNamed(id string) (WriteOperation, bool) {
	op, ok := operationsByID()[strings.TrimSpace(id)]
	return op, ok
}

// InvocationClassesOf gives what rules read of an act: of an operation from its
// declared facts, and of a tool from its contract.
func InvocationClassesOf(name string) toolcontract.InvocationClasses {
	op, ok := OperationNamed(name)
	if !ok {
		return toolcontract.InvocationClassesOf(name)
	}
	return toolcontract.InvocationClasses{
		Task:          op.Is(FactStartsWorker),
		StartsRound:   op.Is(FactStartsWorker) || op.Is(FactContinuesWorker),
		Delegation:    op.Is(FactDelegates),
		State:         op.Is(FactProposesWorkflow),
		ChangesFiles:  op.Is(FactChangesFiles),
		WritesContent: op.Is(FactChangesFiles),
	}
}
