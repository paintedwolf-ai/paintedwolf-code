package guidance_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	creditedPath   = "src/target.go"
	uncreditedPath = "src/other.go"
)

// pathCreditLedger is one principal's ledger and what it holds for creditedPath:
// whether any record holds the path, and whether read#1 does.
type pathCreditLedger struct {
	ev         evidence.Ledger
	pathHeld   bool
	handleHeld bool
}

func pathCreditRead(t *testing.T, handle, path string) evidence.Record {
	t.Helper()
	obs, err := evidence.ConfirmNumberedWindow(path, "1\tpackage app\n2\tfunc Run() bool { return true }\n3\t", "resp-"+handle, "deliv-"+handle)
	testutil.FailErr(t, "ConfirmNumberedWindow", err)
	rec := obs.Record()
	rec.Handle = handle
	return rec
}

func pathCreditLedgers(t *testing.T) map[string]pathCreditLedger {
	t.Helper()
	return map[string]pathCreditLedger{
		"ledger holds the path": {
			ev:       evidence.AssembleLedger([]evidence.Record{pathCreditRead(t, "read#1", creditedPath)}),
			pathHeld: true, handleHeld: true,
		},
		"ledger lacks the path": {
			ev: evidence.AssembleLedger([]evidence.Record{pathCreditRead(t, "read#1", uncreditedPath)}),
		},
		"empty ledger": {ev: evidence.InitLedger()},
		"another record holds the path": {
			ev: evidence.AssembleLedger([]evidence.Record{
				pathCreditRead(t, "read#1", uncreditedPath),
				pathCreditRead(t, "read#2", creditedPath),
			}),
			pathHeld: true,
		},
	}
}

// pathCreditRoots covers both citation-root shapes: a project folder, and
// attached roots, whose bare tokens are also looked up under every root.
func pathCreditRoots(t *testing.T) map[string]evidence.CitationRoots {
	t.Helper()
	primary, secondary := t.TempDir(), t.TempDir()
	return map[string]evidence.CitationRoots{
		"project folder": {ProjectDir: primary},
		"attached roots": {
			ProjectDir:   primary,
			ActiveRootID: "root-p",
			Roots: []projectroot.RootRef{
				{ID: "root-p", Label: "main", Path: primary, IsPrimary: true},
				{ID: "root-s", Label: "feature", Path: secondary},
			},
		},
	}
}

// TestPathCreditRequiresPrincipalLedger: a check credits a principal with
// having read a path only when that principal's ledger holds it. Coordinator
// and worker credit runs through every registered citation surface, where a
// cited handle is the principal; reviewer credit runs through verdict reviewer
// coverage, where each reviewer's leg ledgers are.
func TestPathCreditRequiresPrincipalLedger(t *testing.T) {
	t.Parallel()
	citations := map[string]struct {
		cite   surfaceCitation
		credit func(pathCreditLedger) bool
	}{
		"path coordinate": {
			cite:   surfaceCitation{Path: creditedPath, Line: 2},
			credit: func(l pathCreditLedger) bool { return l.pathHeld },
		},
		"handle naming the path": {
			cite:   surfaceCitation{Handle: "read#1", Path: creditedPath},
			credit: func(l pathCreditLedger) bool { return l.handleHeld },
		},
	}
	for rootsName, roots := range pathCreditRoots(t) {
		ledgers := pathCreditLedgers(t)
		for ledgerName, ledger := range ledgers {
			for citeName, c := range citations {
				for _, surface := range citationSurfaces() {
					v := surface.EvalCitation(roots, ledger.ev, c.cite)
					if !v.Applicable || v.DeclaredDiffContract != "" {
						continue
					}
					if want := c.credit(ledger); v.Grounded != want {
						t.Errorf("%s, %s, %s via %s: grounded=%v (code %q), want %v",
							rootsName, ledgerName, citeName, surface.Name, v.Grounded, v.Code, want)
					}
				}
			}

			// The verdict cites a path the session read; the reviewer under test
			// holds this ledger and a peer reviewer holds the path.
			union := evidence.AssembleLedger([]evidence.Record{pathCreditRead(t, "read#1", creditedPath)})
			reviewers := []guidance.ReviewerEvidence{
				{Agent: "reviewer", LegIDs: []string{"leg-reviewer"}, Ledgers: []evidence.Ledger{ledger.ev}},
				{Agent: "peer", LegIDs: []string{"leg-peer"}, Ledgers: []evidence.Ledger{union}},
			}
			eval := guidance.EvaluateVerdictGrounding(roots, guidance.CloseoutEvidence{Ledger: union},
				[]api.CitationGroundingCitedEvidence{{Path: creditedPath, Line: 2}}, nil, reviewers)
			var want []string
			if !ledger.pathHeld {
				want = []string{"reviewer"}
			}
			if !slices.Equal(eval.UncitedReviewers, want) {
				t.Errorf("%s, %s via reviewer coverage: uncited reviewers %v (code %q), want %v",
					rootsName, ledgerName, eval.UncitedReviewers, eval.Code, want)
			}
		}
	}
}
