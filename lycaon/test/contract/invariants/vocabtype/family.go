package vocabtype

import "github.com/lycaon/lycaon/test/contract/invariants"

// Family is the vocabulary-type invariant rule table.
var Family = invariants.Family{
	Name: "vocab-type",
	Invariants: []invariants.Invariant{
		{
			Name:  "vocab-values-use-declared-constants",
			Claim: "checkVocabLiterals reports non-empty string literals compared with, switched on, used as map keys for, converted to, or listed beside a vocab-typed value.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("pkg/api", "WorkerStatus"),
				invariants.Decl("pkg/api", "WorkflowRunStatus"),
			},
			Check: checkVocabLiterals,
		},
		{
			Name:  "vocab-switches-and-defaults-are-exhaustive",
			Claim: "checkVocabExhaustiveness reports switches over vocab-typed values that neither cover every member nor fail closed on every reachable default path, default clauses that silently return or assign a member of the same vocab, and empty-value checks that silently assign a vocab member.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("pkg/api", "WorkerStatus"),
				invariants.Decl("pkg/api", "WorkflowRunStatus"),
			},
			Check: checkVocabExhaustiveness,
		},
		{
			Name:  "vocab-field-producers-meet-fail-closed-consumers",
			Claim: "checkFieldProducersMeetConsumers reports a constant vocab member written into a struct field when a fail-closed consumer of that field refuses it.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("internal/session/promptinput", "HostSignal"),
			},
			Check: checkFieldProducersMeetConsumers,
		},
	},
}
