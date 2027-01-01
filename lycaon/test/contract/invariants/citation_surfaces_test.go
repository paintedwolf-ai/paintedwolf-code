package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

var citationSurfaceTree = map[string]string{
	"lycaon/internal/citationmd/present.go":                "package citationmd\nfunc PlainLabel() { Parse() }\n",
	"lycaon/internal/guidance/closeout_read.go":            "package guidance\nimport \"github.com/lycaon/lycaon/internal/citationmd\"\nfunc read() { citationmd.Parse() }\n",
	"lycaon/internal/guidance/mid_turn_note.go":            "package guidance\nimport \"github.com/lycaon/lycaon/internal/citationmd\"\nfunc midTurn() { citationmd.Parse() }\n",
	"lycaon/internal/guidance/closeout_finding_outcome.go": "package guidance\nimport \"github.com/lycaon/lycaon/internal/evidence\"\nfunc barePath() { evidence.Resolve() }\n",
	"lycaon/internal/guidance/finding_grounding.go":        "package guidance\nimport \"github.com/lycaon/lycaon/internal/evidence\"\nfunc finding() { evidence.Resolve() }\n",
	"lycaon/internal/evidence/resolve.go":                  "package evidence\n\nfunc Resolve() {}\nfunc ResolveObservation() {}\n",
	"lycaon/internal/citationmd/parse.go":                  "package citationmd\n\nfunc Parse() {}\n",
	"lycaon/internal/guidance/evaluate_worker_citations.go": "package guidance\n\n" +
		"import \"github.com/lycaon/lycaon/internal/evidence\"\n\n" +
		"func eval() { evidence.Resolve(); evidence.ResolveObservation() }\n",
	"lycaon/internal/guidance/closeout_draft.go": "package guidance\n\n" +
		"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
		"func parse() { citationmd.Parse() }\n",
	"lycaon/internal/llm/curator_impl.go": "package llm\n\n" +
		"import \"github.com/lycaon/lycaon/internal/evidence\"\n\n" +
		"func curate() { evidence.Resolve() }\n",
	"lycaon/internal/guidance/closeout_present_markdown.go": "package guidance\n\n" +
		"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
		"func present() { citationmd.Parse() }\n",
	"lycaon/internal/coordinator/guard/finish_guard.go": "package guard\n\n" +
		"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
		"func guard() { citationmd.Parse() }\n",
	"lycaon/internal/coordinator/promptloop/ledger_closeout_emit.go": "package promptloop\n\n" +
		"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
		"func emit() { citationmd.Parse() }\n",
	"lycaon/internal/coordinator/promptloop/provisional_turn.go": "package promptloop\n\n" +
		"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
		"func project() { citationmd.Parse() }\n",
	"lycaon/internal/session/policyfacts/reproduced_source.go": "package policyfacts\n\n" +
		"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
		"func facts() { citationmd.Parse() }\n",
	"lycaon/cmd/stub/main.go": "package main\n\nfunc main() {}\n",
	"lycaon/pkg/stub/stub.go": "package stub\n",
}

func TestCitationResolutionCallers(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "citation-resolution-callers-are-registered-surfaces")

	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {
			files: citationSurfaceTree,
			want:  invariantstest.Passes,
		},
		"seeded violation Resolve": {
			files: invariantstest.With(citationSurfaceTree, map[string]string{
				"lycaon/internal/unregistered/surface.go": "package unregistered\n\n" +
					"import ev \"github.com/lycaon/lycaon/internal/evidence\"\n\n" +
					"func bypass() { ev.Resolve() }\n",
			}),
			want: invariantstest.Violates,
		},
		"seeded violation ResolveObservation": {
			files: invariantstest.With(citationSurfaceTree, map[string]string{
				"lycaon/internal/unregistered/obs.go": "package unregistered\n\n" +
					"import \"github.com/lycaon/lycaon/internal/evidence\"\n\n" +
					"func bypass() { evidence.ResolveObservation() }\n",
			}),
			want: invariantstest.Violates,
		},
		"seeded violation citationmd.Parse": {
			files: invariantstest.With(citationSurfaceTree, map[string]string{
				"lycaon/internal/unregistered/parse.go": "package unregistered\n\n" +
					"import \"github.com/lycaon/lycaon/internal/citationmd\"\n\n" +
					"func bypass() { citationmd.Parse() }\n",
			}),
			want: invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if name == "seeded violation Resolve" {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/unregistered/surface.go", 5, 20, invariants.ID{Call: "check", Finding: "violation", Key: "internal/unregistered/surface.go"})
			}
		})
	}
}

func TestCitationVerdictsAndRoots(t *testing.T) {
	t.Parallel()
	const evidenceImport = "import \"github.com/lycaon/lycaon/internal/evidence\"\n\n"
	tree := map[string]string{
		"lycaon/internal/evidence/resolve.go": "package evidence\n\ntype Verdict string\n\nconst (\n\tVerdictMatched Verdict = \"matched\"\n\tVerdictTraced Verdict = \"traced\"\n\tVerdictBound Verdict = \"bound\"\n)\n\n" +
			"func (v Verdict) Grounded() bool { return v == VerdictMatched }\n\nfunc Resolve() Verdict { return VerdictTraced }\n",
		"lycaon/internal/evidence/path.go": "package evidence\n\ntype CitationRoots struct {\n\tRoots []string\n\tProjectDir string\n}\n",
		"lycaon/internal/guidance/read.go": "package guidance\n\n" + evidenceImport +
			"func read(v evidence.Verdict) (evidence.CitationRoots, bool) {\n\treturn evidence.CitationRoots{ProjectDir: \"/a\", Roots: []string{\"/a\", \"/b\"}}, v == evidence.VerdictTraced\n}\n",
		"lycaon/cmd/stub/main.go": "package main\n\nfunc main() {}\n",
		"lycaon/pkg/stub/stub.go": "package stub\n",
	}
	for name, tc := range map[string]struct {
		rule, body string
		want       invariantstest.Outcome
		site       string
		column     int
	}{
		"verdict read":     {"citation-verdicts-come-from-the-resolver", "", invariantstest.Passes, "", 0},
		"verdict declared": {"citation-verdicts-come-from-the-resolver", "func accept() evidence.Verdict { return evidence.VerdictTraced }\n", invariantstest.Violates, "accept", 50},
		"every folder":     {"citation-roots-name-every-folder", "", invariantstest.Passes, "", 0},
		"one folder":       {"citation-roots-name-every-folder", "func roots() any { return evidence.CitationRoots{ProjectDir: \"/a\"} }\n", invariantstest.Violates, "roots", 36},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := tree
			if tc.body != "" {
				files = invariantstest.With(tree, map[string]string{"lycaon/internal/guidance/accept.go": "package guidance\n\n" + evidenceImport + tc.body})
			}
			rule := invariantstest.Rule(t, forbiddencalls.Family, tc.rule)
			rule.Exempt = nil
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.site != "" {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/guidance/accept.go", 5, tc.column, invariants.ID{Call: "check", Finding: "violation", Key: "internal/guidance/accept.go:" + tc.site})
			}
		})
	}
}
