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
			Claim: "checkGoErrorText reports any function where a value from err.Error() flows directly (or through a same-function assignment) into ==, !=, switch, or strings.Contains/HasPrefix/HasSuffix/EqualFold.",
			Anchors: []invariants.Anchor{
				invariants.Decl("internal/db", "ErrUniqueConflict"),
			},
			Exempt: goExemptions,
			Check:  checkGoErrorText,
		},
		{
			Name:  "rust-error-text-not-discriminator",
			Claim: "checkRustErrorText parses production Rust files with tree-sitter and reports any function where error text derived from actual error-provenance bindings (error-typed parameters, Err(x) patterns, or map_err/or_else closure parameters) flows into .contains, .starts_with, .strip_prefix, .ends_with, .strip_suffix, ==, !=, or match within the same function.",
			Anchors: []invariants.Anchor{
				invariants.File("lycaon/internal/generation/native/src/error.rs"),
			},
			Exempt: rustExemptions,
			Check:  checkRustErrorText,
		},
	},
}

var goExemptions = []invariants.Exemption{
	{
		Call: "check", Finding: "violation", Key: "lycaon/internal/oar/corpus.go:ConformanceRunner.run",
		Reason: "the OAR conformance grammar defines expected.error as a substring of the load diagnostic",
	},
	{
		Call: "check", Finding: "violation", Key: "lycaon/internal/toolsecrets/secret_reference_echo.go:ReferenceEchoesInError",
		Reason: "checks whether secret-reference redaction changed formatted error text while preserving wrapped error for classification",
	},
}

var rustExemptions = []invariants.Exemption{
	{
		Call: "check", Finding: "violation", Key: "lycaon/internal/generation/native/src/error.rs:mlx_device_error",
		Reason: "pinned mlx-c reports allocator failures only as text at the provider adapter boundary",
	},
}
