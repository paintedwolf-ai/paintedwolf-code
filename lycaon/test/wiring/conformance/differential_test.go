package conformance_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/commandconformance"
	"github.com/lycaon/lycaon/test/referenceuserland"
)

// goldenForms are catalog spellings that no reference userland implements, each
// with the golden test of the lane that owns it.
var goldenForms = map[string]string{
	// Only the macOS base64 wraps with -b; its -D decode spelling is tested there too.
	"base64:-b": "internal/tools/native/literal/forms_test.go",

	// Upstream readtags has no source for the workspace's own declarations.
	"readtags:--project-tags": "internal/toolhost/readtags_program_test.go",
	// The recorded upstream runs select a sort method only by its long spelling.
	"readtags:-s": "internal/tools/native/search/readtags_test.go",

	// The syntax override admits intentionally broken source; no reference
	// userland implements it, and the mutation lane's golden tests own it.
	"edit:--syntax-override-reason":          "internal/tools/native/mutation/syntax_override_test.go",
	"replace-lines:--syntax-override-reason": "internal/tools/native/mutation/syntax_override_test.go",
	"tee:--syntax-override-reason":           "internal/tools/native/mutation/syntax_override_test.go",

	// These curl forms are constructed dynamically in Prepare against live local
	// TLS and HTTP servers and exercised by the conformance contract suite.
	"curl:-v":                   "test/wiring/conformance/http_forms_test.go",
	"curl:--fail-with-body":     "test/wiring/conformance/http_forms_test.go",
	"curl:-r":                   "test/wiring/conformance/http_forms_test.go",
	"curl:-T":                   "test/wiring/conformance/http_forms_test.go",
	"curl:--cacert":             "test/wiring/conformance/http_forms_test.go",
	"curl:--capath":             "test/wiring/conformance/http_forms_test.go",
	"curl:-E":                   "test/wiring/conformance/http_forms_test.go",
	"curl:--key":                "test/wiring/conformance/http_forms_test.go",
	"curl:--cert-type":          "test/wiring/conformance/http_forms_test.go",
	"curl:--pass":               "test/wiring/conformance/http_forms_test.go",
	"curl:--resolve":            "test/wiring/conformance/http_forms_test.go",
	"curl:--connect-to":         "test/wiring/conformance/http_forms_test.go",
	"curl:--managed-cookie-jar": "test/wiring/conformance/http_managed_forms_test.go",
	"curl:--managed-token-jar":  "test/wiring/conformance/http_managed_forms_test.go",
	"curl:--capture-token":      "test/wiring/conformance/http_managed_forms_test.go",
	"curl:--review-redaction":   "test/wiring/conformance/http_managed_forms_test.go",
}

func corpus(t *testing.T) []commandconformance.Case {
	t.Helper()
	cases := commandconformance.Cases()
	testutil.FailErr(t, "validate the corpus", commandconformance.Validate(cases))
	return cases
}

func TestCatalogCoverageInConformanceCorpus(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command language v1 catalog", err)

	coveredCommands := map[string]bool{}
	coveredForms := map[string]bool{}
	for form := range goldenForms {
		coveredForms[form] = true
	}
	cases := corpus(t)
	for _, c := range contractCases {
		cases = append(cases, c.Case)
	}
	collectExecutedProgramCoverage(t, catalog, cases, coveredCommands, coveredForms)

	coverPythonForms(t, catalog.Commands, coveredCommands, coveredForms)
	coverUpstreamRecordForms(t, catalog.Commands, coveredCommands, coveredForms)

	var missingCommands, missingForms, staleGapCommands, staleGapForms []string
	for _, spec := range catalog.Commands {
		if !coveredCommands[spec.Name] && !knownUncoveredCommands[spec.Name] {
			missingCommands = append(missingCommands, spec.Name)
		}
		if coveredCommands[spec.Name] && knownUncoveredCommands[spec.Name] {
			staleGapCommands = append(staleGapCommands, spec.Name)
		}
		for _, alias := range spec.Aliases {
			if !coveredCommands[alias] && !knownUncoveredCommands[alias] {
				missingCommands = append(missingCommands, fmt.Sprintf("%s (alias of %s)", alias, spec.Name))
			}
		}
		for _, form := range spec.Forms {
			if len(form.Spellings) == 0 {
				continue
			}
			key := spec.Name + ":" + form.Spellings[0]
			if !coveredForms[key] && !knownUncoveredForms[key] {
				missingForms = append(missingForms, key)
			}
			if coveredForms[key] && knownUncoveredForms[key] {
				staleGapForms = append(staleGapForms, key)
			}
		}
	}
	if len(missingCommands) > 0 || len(missingForms) > 0 {
		t.Fatalf("conformance corpus missing commands=%v; forms=%v", missingCommands, missingForms)
	}
	if len(staleGapCommands) > 0 || len(staleGapForms) > 0 {
		t.Fatalf("conformance known-gap allowlist contains now-covered commands=%v; forms=%v", staleGapCommands, staleGapForms)
	}
}

// TestPortableCommandDifferentialConformance runs every corpus program through the
// command entry and compares it with the stored reference snapshots. A status
// case runs one source of each kind of job owner: the evaluator's table covers
// every source, and TestLiveReferenceDifferential runs the whole corpus here.
//
//nolint:tparallel // The host harness sets a process-wide config directory.
func TestPortableCommandDifferentialConformance(t *testing.T) {
	cases := corpus(t)
	stored, err := commandconformance.LoadSnapshots()
	testutil.FailErr(t, "load reference snapshots", err)
	runner := newConformanceRunner(t, gate.PostureLight, true)
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			t.Parallel()
			refs, err := stored.For(c, runner.seed)
			testutil.FailErr(t, "stored snapshots", err)
			if status, ok := commandconformance.OwnerKindStatusOf(c); ok {
				c = status.Case
				for id, ref := range refs {
					refs[id] = status.Reference(ref)
				}
			}
			assertMatchesReference(t, c, runner.runCase(t, c), refs)
		})
	}
}

// assertMatchesReference fails unless the case ran to completion natively and
// left what one of its reference userlands left.
func assertMatchesReference(t *testing.T, c commandconformance.Case, obs runtimeObservation, refs map[referenceuserland.ID]commandconformance.Snapshot) {
	t.Helper()
	if obs.TopLevelReject != "" {
		t.Fatalf("case %s top-level reject: %s", c.ID, obs.TopLevelReject)
	}
	if obs.Outcome.Refusal != nil {
		t.Fatalf("case %s refused with code=%s feedback=%q (stdout=%q stderr=%q)",
			c.ID, obs.Outcome.Refusal.Code, obs.Outcome.Refusal.Feedback, obs.Outcome.Stdout, obs.Outcome.Stderr)
	}
	if obs.Outcome.NativeGaps > 0 {
		t.Fatalf("case %s fell back to an installed program: native_gaps=%d receipts=%v", c.ID, obs.Outcome.NativeGaps, obs.ChildReceipts)
	}
	if obs.Outcome.State != "completed" {
		t.Fatalf("case %s did not complete: state=%s stdout=%q stderr=%q", c.ID, obs.Outcome.State, obs.Outcome.Stdout, obs.Outcome.Stderr)
	}
	if matched, diffs := commandconformance.Match(obs.streams(), refs); matched == "" {
		t.Fatalf("case %s matches none of %v; receipts=%v stdout=%q stderr=%q%s", c.ID, slices.Sorted(slices.Values(c.References)), obs.ChildReceipts, obs.Outcome.Stdout, obs.Outcome.Stderr, commandconformance.FormatDiffs(diffs))
	}
}
