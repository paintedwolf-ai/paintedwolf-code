// Package gosafety holds typed-AST invariants that prevent silent Go runtime
// hazards: returned closures that recurse through their own named result, and
// structs whose own JSON fields are hidden by an embedded JSON marshaler or
// unmarshaler.
package gosafety

import "github.com/lycaon/lycaon/test/contract/invariants"

// Family is the Go safety rule table.
var Family = invariants.Family{Name: "go-safety", Invariants: []invariants.Invariant{
	{
		Name:    "returned-function-never-calls-its-result",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal")},
		Check:   returnedFunctionNeverCallsItsResult,
	},
	{
		Name:    "embedded-json-marshaler-never-hides-struct-fields",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal")},
		Check:   embeddedJSONMarshalerNeverHidesStructFields,
	},
}}
