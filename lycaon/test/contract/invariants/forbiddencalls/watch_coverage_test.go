package forbiddencalls

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func parseEpochFuncs(t *testing.T, rel, src string) []*epochFunc {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	var funcs []*epochFunc
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			funcs = append(funcs, inspectEpochFunc(rel, fn))
		}
	}
	return funcs
}

func TestWatchCoverageInvariantEnforcesSeparateCatalogAndCredentialDomains(t *testing.T) {
	const src = `package example

import "github.com/lycaon/lycaon/internal/repochange"

func badCredentialEpochOnly(root string, epoch repochange.Epoch) bool {
	return repochange.CredentialEpochCurrent(root, epoch)
}

func badCredentialSubstitutesCatalogCoverage(root string, epoch repochange.Epoch) bool {
	if !repochange.Coverage(root).Complete {
		return false
	}
	return repochange.CredentialEpochCurrent(root, epoch)
}

func badSharedEpochOnly(root string, epoch repochange.Epoch) bool {
	return repochange.EpochCurrent(root, epoch)
}

func badSharedEpochSubstitutesCredentialCoverage(root string, epoch repochange.Epoch) bool {
	if !repochange.CredentialCoverage(root).Complete {
		return false
	}
	return repochange.EpochCurrent(root, epoch)
}

func badRawEpochSubstitutesCredentialCoverage(root string, aEpoch, bEpoch uint64) bool {
	if !repochange.CredentialCoverage(root).Complete {
		return false
	}
	return aEpoch == bEpoch
}

func badBothEpochsOnlyCatalogCoverage(root string, shared, cred repochange.Epoch) bool {
	if !repochange.Coverage(root).Complete {
		return false
	}
	return repochange.EpochCurrent(root, shared) && repochange.CredentialEpochCurrent(root, cred)
}

func badBothEpochsOnlyCredentialCoverage(root string, shared, cred repochange.Epoch) bool {
	if !repochange.CredentialCoverage(root).Complete {
		return false
	}
	return repochange.EpochCurrent(root, shared) && repochange.CredentialEpochCurrent(root, cred)
}

func goodCredentialDirect(root string, epoch repochange.Epoch) bool {
	if !repochange.CredentialCoverage(root).Complete {
		return false
	}
	return repochange.CredentialEpochCurrent(root, epoch)
}

func readCredCoverage(root string) repochange.CredentialWatchCoverage {
	return repochange.CredentialCoverage(root)
}

func goodCredentialViaHelper(root string, epoch repochange.Epoch) bool {
	if !readCredCoverage(root).Complete {
		return false
	}
	return repochange.CredentialEpochCurrent(root, epoch)
}

func goodSharedWithCatalog(root string, epoch repochange.Epoch) bool {
	if !repochange.Coverage(root).Complete {
		return false
	}
	return repochange.EpochCurrent(root, epoch)
}

func goodBothWithBothCoverages(root string, shared, cred repochange.Epoch) bool {
	if !repochange.Coverage(root).Complete || !repochange.CredentialCoverage(root).Complete {
		return false
	}
	return repochange.EpochCurrent(root, shared) && repochange.CredentialEpochCurrent(root, cred)
}
`
	funcs := parseEpochFuncs(t, "internal/example/consumer.go", src)
	violations := checkWatchCoverageFuncs(funcs, func(string) bool { return false })

	hasViolation := func(key, wantSubstr string) bool {
		for _, v := range violations {
			if strings.HasPrefix(v, key+" ") && strings.Contains(v, wantSubstr) {
				return true
			}
		}
		return false
	}

	// Failing negative controls: unguarded and crossed-domain substitutions.
	for _, tc := range []struct {
		key    string
		substr string
	}{
		{"internal/example/consumer.go:badCredentialEpochOnly", "CredentialCoverage"},
		{"internal/example/consumer.go:badCredentialSubstitutesCatalogCoverage", "CredentialCoverage"},
		{"internal/example/consumer.go:badSharedEpochOnly", "repochange.Coverage or DirWatched"},
		{"internal/example/consumer.go:badSharedEpochSubstitutesCredentialCoverage", "repochange.Coverage or DirWatched"},
		{"internal/example/consumer.go:badRawEpochSubstitutesCredentialCoverage", "repochange.Coverage or DirWatched"},
		{"internal/example/consumer.go:badBothEpochsOnlyCatalogCoverage", "CredentialCoverage"},
		{"internal/example/consumer.go:badBothEpochsOnlyCredentialCoverage", "repochange.Coverage or DirWatched"},
	} {
		if !hasViolation(tc.key, tc.substr) {
			t.Errorf("expected violation for %s containing %q, got violations: %v", tc.key, tc.substr, violations)
		}
	}

	// Passing positive controls: same-domain direct, helper-mediated, and paired.
	for _, wantGood := range []string{
		"internal/example/consumer.go:goodCredentialDirect",
		"internal/example/consumer.go:goodCredentialViaHelper",
		"internal/example/consumer.go:goodSharedWithCatalog",
		"internal/example/consumer.go:goodBothWithBothCoverages",
	} {
		if hasViolation(wantGood, "") {
			t.Errorf("unexpected violation for %s in %v", wantGood, violations)
		}
	}
}

func TestWatchCoverageInvariantDetectsStaleExemptionsAndScopesCatalogExemption(t *testing.T) {
	const src = `package example

import "github.com/lycaon/lycaon/internal/repochange"

// Same-name function that no longer compares epochs: its prior exemption must
// NOT be marked used so Run.Exempt reports it as stale.
func formerEpochCheck(root string) bool {
	return root != ""
}

// Function carrying a catalog-only exemption that later introduces a credential
// epoch check: the catalog exemption must NOT suppress the credential violation.
func catalogExemptAddsCredentialCheck(root string, shared, cred repochange.Epoch) bool {
	return repochange.EpochCurrent(root, shared) && repochange.CredentialEpochCurrent(root, cred)
}
`
	funcs := parseEpochFuncs(t, "internal/example/stale.go", src)
	exemptKeys := map[string]bool{
		"internal/example/stale.go:formerEpochCheck":                 true,
		"internal/example/stale.go:catalogExemptAddsCredentialCheck": true,
	}
	used := map[string]bool{}
	violations := checkWatchCoverageFuncs(funcs, func(key string) bool {
		if exemptKeys[key] {
			used[key] = true
			return true
		}
		return false
	})

	if used["internal/example/stale.go:formerEpochCheck"] {
		t.Fatal("stale exemption for function no longer comparing epochs was marked used")
	}
	if !used["internal/example/stale.go:catalogExemptAddsCredentialCheck"] {
		t.Fatal("active catalog exemption was not consulted for shared epoch comparison")
	}
	if len(violations) != 1 || !strings.Contains(violations[0], "catalogExemptAddsCredentialCheck") || !strings.Contains(violations[0], "CredentialCoverage") {
		t.Fatalf("catalog-only exemption suppressed newly introduced credential epoch check: violations=%v", violations)
	}
}
