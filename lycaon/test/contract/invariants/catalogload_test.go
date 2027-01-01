package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const packs = "lycaon/config/packs/painted-wolf/"

var partialTree = map[string]string{
	packs + "platform/agents/prompts/coordinator.md":     "Intro\n{% include \"partials/shared.md\" %}\n",
	packs + "platform/agents/prompts/partials/shared.md": "Shared text\n",
}

func TestReachablePartialsAndYAMLSyntax(t *testing.T) {
	t.Parallel()
	partials := invariantstest.Rule(t, catalogload.Family, "prompt-partials-are-reachable")
	yamlSyntax := invariantstest.Rule(t, catalogload.Family, "config-yaml-is-syntactically-valid")
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {rule: partials, files: partialTree, want: invariantstest.Passes},
		"seeded violation": {rule: partials, files: invariantstest.With(partialTree, map[string]string{
			packs + "platform/agents/prompts/partials/orphan.md": "Nobody includes this\n",
		}), want: invariantstest.Violates},
		"unparsable file": {rule: yamlSyntax, files: invariantstest.With(partialTree, map[string]string{
			packs + "platform/host/broken.yaml": "key: [unclosed\n",
		}), want: invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 0)
		})
	}
}

// Skill frontmatter carries documented keys only, and a skill without
// frontmatter is reported.
func TestSkillFrontmatterRule(t *testing.T) {
	t.Parallel()
	frontmatter := invariantstest.Rule(t, catalogload.Family, "stock-skill-frontmatter-is-documented")
	for name, tc := range map[string]struct {
		body string
		want invariantstest.Outcome
	}{
		"documented keys":  {body: "---\nname: x\ndescription: y\n---\nBody\n", want: invariantstest.Passes},
		"undocumented key": {body: "---\nname: x\noptional-tools: [a]\n---\nBody\n", want: invariantstest.Violates},
		"no frontmatter":   {body: "Body only\n", want: invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{packs + "implement/skills/x/SKILL.md": tc.body}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), frontmatter), tc.want, 1)
		})
	}
}

func TestDetectionPackFileWriteRulesSelectWrittenFile(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, catalogload.Family, "detection-pack-file-write-rules-select-written-file")
	const rulePath = packs + "security/host/detection-packs/demo/rules/sample.yml"
	const floorRulePath = packs + "security/host/detection-packs/credential-stores/rules/sample.yml"
	for name, tc := range map[string]struct {
		path string
		body string
		want invariantstest.Outcome
	}{
		"written file": {
			path: rulePath,
			body: "detection:\n  selection:\n    WrittenFile|re: '^\\.env$'\n  condition: selection\n",
			want: invariantstest.Passes,
		},
		"single tool with target file": {
			path: rulePath,
			body: "detection:\n  selection:\n    Tool: git_restore\n    TargetFile|re: '.+'\n  condition: selection\n",
			want: invariantstest.Passes,
		},
		"tool list with target file": {
			path: rulePath,
			body: "detection:\n  selection:\n    Tool: [file_edit, file_write]\n    TargetFile|re: '^\\.env$'\n  condition: selection\n",
			want: invariantstest.Violates,
		},
		"split tool list and target file": {
			path: rulePath,
			body: "detection:\n  sel_tool:\n    Tool: [file_edit, file_write]\n  sel_path:\n    TargetFile|re: '^\\.env$'\n  condition: sel_tool and sel_path\n",
			want: invariantstest.Violates,
		},
		"floor pack rule with written file": {
			path: floorRulePath,
			body: "detection:\n  selection:\n    WrittenFile|contains: ['~/.aws/']\n  condition: selection\n",
			want: invariantstest.Passes,
		},
		"floor pack rule with target file": {
			path: floorRulePath,
			body: "detection:\n  selection:\n    TargetFile|contains: ['~/.aws/']\n  condition: selection\n",
			want: invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{tc.path: tc.body}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 1)
		})
	}
}
