package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestClosureInputs(t *testing.T) {
	t.Parallel()
	const (
		capture     = "scripts/debug-capture.sh"
		evidence    = "lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml"
		fingerprint = "lycaon/internal/evidence/build.go"
		settings    = "lycaon/internal/filebriefing/config.go"
		use         = "lycaon/internal/filebriefing/use.go"
		topics      = "lycaon/pkg/api/topic.go"
		publish     = "lycaon/internal/events/publish.go"
		extension   = "lycaon/config/packs/painted-wolf/scan-guidance/extension.yaml"
	)
	for _, tc := range []struct {
		rule            string
		files           map[string]string
		path, bad, good string
		file            string
		line            int
		id              invariants.ID
	}{
		{
			"harness-scripts-read-typed-closeout-observations",
			map[string]string{
				"lycaon/internal/api/pending.go": "package api\ntype harnessPendingDTO struct { CloseoutObservations any `json:\"closeout_observations\"` }\n",
				"scripts/harness/pending.py":     "def read(pending):\n    return pending[\"source_checks\"], pending[\"closeout_observations\"]\n",
			},
			"scripts/harness/pending.py", `pending["source_checks"], `, "", "scripts/harness/pending.py", 2, invariants.ID{Call: "check", Finding: "violation", Key: "source_checks"},
		},
		{
			"capture-scripts-name-only-catalog-files",
			map[string]string{debugPaths: "package debugpaths\nfunc Files() {}\n", "scripts/debug-session.sh": "echo start", capture: "echo start\necho > bogus.log\n"},
			capture, " > bogus.log", "", capture, 2, invariants.ID{Call: "check", Finding: "violation", Key: "bogus.log"},
		},
		{
			"evidence-producers-match-fingerprint-arms",
			map[string]string{
				evidence: "tools:\n  scan: {produces_evidence: {kind: report}}\n  list: {produces_evidence: {kind: report}}\n",
				fingerprint: `package evidence
func buildEvidenceRecord(toolName string) {
	switch toolName {
	case "scan":
	}
}
`,
			},
			fingerprint, `"scan"`, `"scan", "list"`, evidence, 3, invariants.ID{Call: "agree_1", Finding: "only_in_declared", Key: "list"},
		},
		{
			"evidence-producers-match-fingerprint-arms",
			map[string]string{
				evidence: "tools:\n  scan: {produces_evidence: {kind: report}}\n",
				fingerprint: `package evidence
const extra = "extra"
func buildEvidenceRecord(toolName string) {
	switch toolName {
	case "scan", extra:
	}
}
`,
			},
			fingerprint, ", extra", "", "lycaon/internal/evidence/build.go", 5, invariants.ID{Call: "agree_1", Finding: "only_in_registered", Key: "extra"},
		},
		{
			"every-tool-says-what-its-result-proves",
			map[string]string{
				evidence: "tools:\n  scan: {produces_evidence: {kind: report}}\n",
				"lycaon/config/packs/painted-wolf/platform/tools/schemas/scan.yaml": "schema: {}\n",
				"lycaon/config/packs/painted-wolf/platform/tools/schemas/look.yaml": "schema: {}\n",
			},
			evidence, "kind: report}}\n", "kind: report}}\n  look: {without_evidence: why}\n", "lycaon/config/packs/painted-wolf/platform/tools/schemas/look.yaml", 1, invariants.ID{Call: "check", Finding: "violation", Key: "look"},
		},
		{
			"briefing-settings-are-read",
			map[string]string{
				settings: "package filebriefing\ntype Config struct {\n Limit int `yaml:\"limit\"`\n}\n",
				use:      "package filebriefing\nfunc apply(c Config) int { c.Limit = 3; return 3 }\n",
			},
			use, "return 3", "return c.Limit", settings, 3, invariants.ID{Call: "check", Finding: "violation", Key: "Limit"},
		},
		{
			"event-topics-have-publish-sites",
			map[string]string{
				topics: "package api\ntype EventTopic string\nconst Posted EventTopic = \"posted\"\n",
				publish: `package events
import "github.com/lycaon/lycaon/pkg/api"
type Hub interface { Publish(api.EventTopic) }
type Log interface { Publish(any) }
func send(h Hub, l Log) { l.Publish(api.Posted) }
`,
			},
			publish, "l.Publish", "h.Publish", "lycaon/pkg/api/topic.go", 3, invariants.ID{Call: "check", Finding: "violation", Key: "posted"},
		},
		{
			"scanner-assets-live-where-the-host-reads-them",
			map[string]string{
				extension:                      "id: scan-guidance\nrequires_scanners: true\n",
				"scripts/check.sh":             "echo ok",
				"lycaon/internal/scan/path.go": "package scan\n",
			},
			extension, "requires_scanners: true", "", extension, 2, invariants.ID{Call: "check", Finding: "violation", Key: "requires_scanners"},
		},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			if tc.path == extension {
				tc.files["lycaon/config/paths.go"] = "package config\n"
				for _, asset := range []string{"scanners.yaml", "bundled-manifest.yaml", "opengrep-gates.yaml", "rules-provenance.yaml", "rules/lycaon/rule.yaml", "rules/vendor/rule.yaml"} {
					tc.files["lycaon/config/runtime/scanners/"+asset] = "ok"
				}
			}
			rule := invariantstest.Bare(invariantstest.Rule(t, closure.Family, tc.rule))
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			col := 0
			if strings.HasSuffix(tc.file, ".go") {
				col = result.Violations[0].Column
				if col <= 0 {
					t.Fatalf("expected non-zero column for %s:%d", tc.file, tc.line)
				}
			}
			invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, col, tc.id)
			tc.files[tc.path] = strings.Replace(tc.files[tc.path], tc.bad, tc.good, 1)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), invariantstest.Passes, 0)
		})
	}
}
