package vocabtype

import "github.com/lycaon/lycaon/test/contract/invariants"

// Family is the vocabulary-type invariant rule table.
var Family = invariants.Family{
	Name: "vocab-type",
	Invariants: []invariants.Invariant{
		{
			Name:  "vocab-values-use-declared-constants",
			Claim: "Go code names a vocabulary value through its declared constant, so a removed value fails to compile.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("pkg/api", "WorkerStatus"),
				invariants.Decl("pkg/api", "WorkflowRunStatus"),
			},
			Check: checkVocabLiterals,
		},
		{
			Name:  "vocab-switches-and-defaults-are-exhaustive",
			Claim: "A switch on a vocabulary handles every value or refuses the rest, and an unset value never becomes a chosen one.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("pkg/api", "WorkerStatus"),
				invariants.Decl("pkg/api", "WorkflowRunStatus"),
			},
			Check: checkVocabExhaustiveness,
		},
		{
			Name:  "vocab-field-producers-meet-fail-closed-consumers",
			Claim: "A field never receives a vocabulary value that the code reading it refuses.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("internal/session/promptinput", "HostSignal"),
			},
			Check: checkFieldProducersMeetConsumers,
		},
	},
}
