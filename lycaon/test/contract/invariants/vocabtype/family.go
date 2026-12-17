package vocabtype

import "github.com/lycaon/lycaon/test/contract/invariants"

// Family is the vocabulary-type invariant rule table.
var Family = invariants.Family{
	Name:       "vocab-type",
	NeedsTypes: true,
	Invariants: []invariants.Invariant{
		{
			Name: "vocab-values-use-declared-constants",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("pkg/api", "WorkerStatus"),
				invariants.Decl("pkg/api", "WorkflowRunStatus"),
			},
			Check: checkVocabLiterals,
		},
		{
			Name: "vocab-switches-and-defaults-are-exhaustive",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("pkg/api", "WorkerStatus"),
				invariants.Decl("pkg/api", "WorkflowRunStatus"),
			},
			Check: checkVocabExhaustiveness,
		},
		{
			Name: "vocab-field-producers-meet-fail-closed-consumers",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "MessageKind"),
				invariants.Decl("internal/session/promptinput", "HostSignal"),
			},
			Check: checkFieldProducersMeetConsumers,
		},
	},
}
