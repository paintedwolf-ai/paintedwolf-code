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
			Exempt: []invariants.Exemption{
				{Call: "check", Finding: "violation", Key: "internal/scan/ledger.go:ledgerSortOrder", Reason: "a ledger request that names no column is ordered by severity"},
				{Call: "check", Finding: "violation", Key: "internal/scan/ledger_projection.go:ledgerFactsFor", Reason: "unknown is the declared value for a finding without a severity"},
				{Call: "check", Finding: "violation", Key: "internal/worker/sql_insert.go:insertTask", Reason: "a job enters the queue pending unless its writer states another status"},
				{Call: "check", Finding: "violation", Key: "internal/session/decisions/rows.go:RequestPreparer.decision", Reason: "an omitted blocker_class defaults to decision as declared on decision_requests"},
				{Call: "check", Finding: "violation", Key: "internal/session/decisions/store.go:normalizeDecision", Reason: "an omitted blocker_class defaults to decision as declared on decision_requests"},
				{Call: "check", Finding: "violation", Key: "pkg/api/worker_types.go:ResolveExecutionTarget", Reason: "an omitted target is documented as local; an unknown one is refused"},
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
