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
		caps        = "lycaon/internal/summarize/caps.go"
		use         = "lycaon/internal/summarize/use.go"
		topics      = "lycaon/pkg/api/topic.go"
		publish     = "lycaon/internal/events/publish.go"
		packs       = "lycaon/config/packs/painted-wolf/"
		bug         = packs + "bugbash/workflows/bugbash/workflow.yaml"
		registry    = packs + "platform/workflows/registry.yaml"
		extension   = packs + "scan-guidance/extension.yaml"
	)
	for _, tc := range []struct {
		rule            string
		files           map[string]string
		path, bad, good string
		file            string
		line            int
		key             string
	}{
		{
			"harness-scripts-read-typed-closeout-observations",
			map[string]string{
				"lycaon/internal/api/pending.go": "package api\ntype harnessPendingDTO struct { CloseoutObservations any `json:\"closeout_observations\"` }\n",
				"scripts/harness/pending.py":     "def read(pending):\n    return pending[\"source_checks\"], pending[\"closeout_observations\"]\n",
			},
			"scripts/harness/pending.py", `pending["source_checks"], `, "", "scripts/harness/pending.py", 2, "scripts/harness/pending.py:source_checks",
		},
		{
			"capture-scripts-name-only-catalog-files",
			map[string]string{debugPaths: "package debugpaths\nfunc Files() {}\n", "scripts/debug-session.sh": "echo start", capture: "echo start\necho > bogus.log\n"},
			capture, " > bogus.log", "", capture, 2, "bogus.log",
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
			fingerprint, `"scan"`, `"scan", "list"`, evidence, 3, "list",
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
			fingerprint, ", extra", "", "internal/evidence/build.go", 5, "extra",
		},
		{
			"summarize-caps-are-read",
			map[string]string{
				caps: "package summarize\ntype Caps struct {\n Limit int `yaml:\"limit\"`\n}\n",
				use:  "package summarize\nfunc apply(c Caps) int { c.Limit = 3; return 3 }\n",
			},
			use, "return 3", "return c.Limit", "internal/summarize/caps.go", 3, "Limit",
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
			publish, "l.Publish", "h.Publish", "pkg/api/topic.go", 3, "posted",
		},
		{
			"scanner-assets-live-where-the-host-reads-them",
			map[string]string{
				extension:                      "id: scan-guidance\nrequires_scanners: true\n",
				"scripts/check.sh":             "echo ok",
				"lycaon/internal/scan/path.go": "package scan\n",
			},
			extension, "requires_scanners: true", "", extension, 2, "requires_scanners",
		},
		{
			"launch-workflows-are-in-the-product-catalog",
			map[string]string{bug: "id: bugbash\nversion: 1.1.1\ntopology: bugbash\ntrigger: /broken\n"},
			bug, "/broken", "/bugbash", bug, 4, "bugbash@1.1.1",
		},
		{
			"ambient-attach-is-a-bijection",
			map[string]string{
				packs + "implement/workflows/implement/workflow.yaml": "id: implement\nversion: 1.0.0\nattach: {policy: session_create}\n",
				registry: "default_ambient_workflow:\n  id: other\n  version: 1.0.0\n",
			},
			registry, "other", "implement", registry, 2, "other@1.0.0",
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
			count := 1
			if tc.path == registry {
				count = 2
				invariantstest.ExpectSite(t, result.Violations, packs+"implement/workflows/implement/workflow.yaml", 3, "implement@1.0.0")
			}
			invariantstest.Expect(t, result, invariantstest.Violates, count)
			invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, tc.key)
			tc.files[tc.path] = strings.Replace(tc.files[tc.path], tc.bad, tc.good, 1)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), invariantstest.Passes, 0)
		})
	}
}
