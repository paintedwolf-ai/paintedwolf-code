// Package errortext holds invariants that forbid branching on error prose
// instead of typed error values, error codes, or sentinel errors.
package errortext

import "github.com/lycaon/lycaon/test/contract/invariants"

// Family is the error-text discriminator rule table.
var Family = invariants.Family{
	Name: "error-text",
	Invariants: []invariants.Invariant{
		{
			Name:  "go-error-text-not-discriminator",
			Claim: "Go code decides on typed errors and codes. The wording of an error never selects a branch.",
			Anchors: []invariants.Anchor{
				invariants.Decl("internal/db", "ErrUniqueConflict"),
			},
			Exempt: goExemptions,
			Check:  checkGoErrorText,
		},
		{
			Name:  "rust-error-text-not-discriminator",
			Claim: "Rust code decides on typed errors. The wording of an error never selects a branch.",
			Anchors: []invariants.Anchor{
				invariants.File("lycaon/internal/generation/native/src/error.rs"),
			},
			Exempt: rustExemptions,
			Check:  checkRustErrorText,
		},
	},
}

var goExemptions = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "lycaon/internal/oar/corpus.go:ConformanceRunner.run",
		Reason: "the OAR conformance grammar defines expected.error as a substring of the load diagnostic",
	},
	{Call: "check", Finding: "violation", Key: "lycaon/internal/toolsecrets/secret_reference_echo.go:ReferenceEchoesInError",
		Reason: "checks whether secret-reference redaction changed formatted error text while preserving wrapped error for classification",
	},
}

var rustExemptions = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "lycaon/internal/generation/native/src/error.rs:mlx_device_error",
		Reason: "pinned mlx-c reports allocator failures only as text at the provider adapter boundary",
	},
}
