package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabsets"
)

// The two domains deliberately share all but one member. A total projection
// of one must never discharge a subset of the other. Every language also has
// a positional or instance control paired with a genuine classification.
func TestVocabularyCollectionsFollowUsesAndDomains(t *testing.T) {
	const platform = "lycaon/config/packs/painted-wolf/platform/"
	base := map[string]string{
		"docs/openapi/vocab/Side.yaml":                                                   "name: Side\ntool_schemas: [lycaon/config/tool.yaml]\nvalues: [{id: left}, {id: right}]\n",
		"docs/openapi/vocab/Region.yaml":                                                 "name: Region\nvalues: [{id: left}, {id: right}, {id: center}]\n",
		platform + "tools/native-tools.yaml":                                             "native: {stock: [lookup, scan]}",
		platform + "tools/lycaon-tools.yaml":                                             "{}",
		platform + "policy/second.yaml":                                                  "{}",
		platform + "policy/sample.yaml":                                                  "{}",
		platform + "host/providers.yaml":                                                 "providers: [{kind: built}, {kind: cloud}]",
		platform + "host/coordinator-surfaces.yaml":                                      "{read_only: {}, mutating: {}}",
		platform + "host/session-postures.yaml":                                          "postures: {investigate: {}, execute: {}}",
		platform + "guidance/evidence-kinds.yaml":                                        "evidence_kinds: {found: {}, listed: {}}",
		"lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml": "providers: [{id: library}, {id: online}]",
		"lycaon/pkg/api/types.go": `package api
type Region string
const Left Region = "left"
const Right Region = "right"
`,
		"lycaon/internal/gitexec/run.go": "package gitexec\nfunc Run(ctx, dir string, args []string) {}\n",
		"lycaon/internal/use/run.go": `package use
import "github.com/lycaon/lycaon/internal/gitexec"
func run() { gitexec.Run("", "", []string{"left", "right", "center"}) }
`,
		"scripts/run.py": `import subprocess, json
subprocess.run(["left","right","center"])
json.dumps({"left": 1, "right": 2, "center": 3})
`,
		"lycaon-den/src/view.ts": `import type { Side as S } from "./api/types.ts";
const labels: Record<S, number> = {left: 1, right: 2};
`,
		"lycaon/config/tool.yaml":   "enum: [left, right] # codegen:Side\n",
		"lycaon/config/sample.yaml": "argv: [x, y, z]\n",
	}
	mutations := map[string]string{
		"lycaon/internal/use/roles.go": `package use
import "github.com/lycaon/lycaon/pkg/api"
var roles = []api.Region{api.Left, api.Right}
`,
		"scripts/check.py": `import subprocess
args = ["left","right","center"]
subprocess.run(args)
assert role in args
`,
		"lycaon-den/src/check.ts": `import type { Region } from "./api/types.ts";
const labels: Partial<Record<Region, number>> = {left: 1, right: 2};
`,
		"lycaon-den/src/nested.ts": `import type { Side } from "./api/types.ts";
function demo<Side>() { const labels: Record<Side, number> = {left: 1, right: 2}; }
`,
		"lycaon-den/src/union.ts": `import type { Side, Region } from "./api/types.ts";
const labels: Record<Side, number> | Record<Region, number> = {left: 1, right: 2};
`,
		"lycaon/config/forged.yaml":     "enum: [left, right, center] # codegen:Side\n",
		"lycaon/config/validation.yaml": "argv: [left, right, center]\n",
	}
	for _, changed := range []bool{false, true} {
		files := base
		if changed {
			files = invariantstest.With(base, mutations)
		}
		c := invariantstest.Fixture(t, files)
		defer c.Close()
		for _, rule := range vocabsets.Family.Invariants {
			res := invariants.Evaluate(c, rule)
			if !changed {
				invariantstest.Expect(t, res, invariantstest.Passes, 0)
				continue
			}
			if rule.Name == "literal-sets-do-not-copy-declared-vocabularies" {
				invariantstest.Expect(t, res, invariantstest.Violates, len(mutations)+2)
				for file := range mutations {
					if !strings.Contains(strings.Join(res.Violations, "\n"), file+":") {
						t.Errorf("missing classification in %s: %v", file, res.Violations)
					}
				}
			} else {
				invariantstest.Expect(t, res, invariantstest.Violates, 1)
			}
		}
	}
}
