// Package invariantstest builds fixture repositories and checks rule
// outcomes for invariant family tests.
package invariantstest

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib/snibtest"
)

// FixtureModule is the lycaon/go.mod a fixture gets unless it supplies one.
const FixtureModule = "module github.com/lycaon/lycaon\n\ngo 1.26\n"

// Outcome names what an evaluation found, for table tests.
type Outcome = snibtest.Outcome

const (
	Passes           = snibtest.Passes
	Violates         = snibtest.Violates
	Unresolved       = snibtest.Unresolved
	MissesAnchor     = snibtest.MissesAnchor
	StaleExemption   = snibtest.StaleExemption
	Fails            = snibtest.Fails
	UndeclaredTarget = snibtest.UndeclaredTarget
	UnknownTarget    = snibtest.UnknownTarget
	PromotedTarget   = snibtest.PromotedTarget
)

// Re-exported helpers from github.com/paintedwolf-ai/snib/snibtest.
var (
	With        = snibtest.With
	Rule        = snibtest.Rule
	Bare        = snibtest.Bare
	Check       = snibtest.Check
	Run         = snibtest.Run
	Expect      = snibtest.Expect
	ExpectSite  = snibtest.ExpectSite
	ExpectSites = snibtest.ExpectSites
)

// Fixture writes a repository tree, keyed by repository-relative path, and
// returns a corpus over it with paintedwolf-code's layout.
func Fixture(t *testing.T, files map[string]string) *invariants.Corpus {
	t.Helper()
	return snibtest.Fixture(t, invariants.Layout, FixtureModule, files)
}
