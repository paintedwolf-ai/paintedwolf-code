package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/surfacematrix"
)

const profileLoader = "lycaon/internal/sandbox/profiles.go"
const profileDir = toolConfig + "profiles/"
const implementPath = profileDir + "implement.yaml"
const implementBody = `id: implement
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  command: sticky
  source_history: sticky
  restore_version: true
  scan_list: true
  scan_summary: true
  scan_query: true
  scan_pack: true
  scan_compare: true
  command_output: sticky
  command_stop: sticky
  verify: sticky
  complete_leg: sticky
  skills_read: sticky
  terminal_open: sticky
  terminal_close: sticky
  page_open: true
  page_act: true
  page_close: true
  capture_page: true
  secret_generate: true
  secret_list: true
  secret_revoke: true
  handoff_reserve: true
`

var surfaceTree = map[string]string{
	profileLoader: "package sandbox\nfunc LoadToolProfiles() {}\n",
	"lycaon/test/contract/internal/profilematrix/rows.go": "package profilematrix\nvar Rows = []string{}\n",
	implementPath: implementBody,
	profileDir + "explore_readonly.yaml": `id: explore_readonly
command_effects: [read_only]
tools:
  command: sticky
  record_finding: sticky
  complete_leg: sticky
  skills_read: sticky
  page_open: true
  page_act: true
  page_close: true
  capture_page: true
  scan_query: true
  source_history: true
`,
	profileDir + "coordinator.yaml":          "id: coordinator\ntools: {command: sticky, restore_version: true, source_history: true}\n",
	profileDir + "worker_readonly.yaml":      "id: worker_readonly\ntools: {command: sticky}\n",
	profileDir + "plan_review_readonly.yaml": "id: plan_review_readonly\ntools: {command: sticky}\n",
	profileDir + "plan_write_only.yaml":      "id: plan_write_only\ntools: {command: sticky}\n",
}

func TestProfileInputs(t *testing.T) {
	var pairs []inputPair
	for _, edit := range []struct {
		from, to, key string
		line          int
	}{
		{"command: sticky", "command: true", "eager:command", 4},
		{"restore_version: true", "another_tool: true", "grant:restore_version", 4},
		{"scan_pack: true", "scan_pack: sticky", "deferred:scan_pack", 10},
		{"scan_summary: true", "scan_summary: true\n  edit: true", "denied:edit", 9},
		{", network_egress", "", "effects", 2},
	} {
		bad := strings.Replace(implementBody, edit.from, edit.to, 1)
		pairs = append(pairs, catalogPair("tool-profiles-carry-their-tools", implementPath, edit.line, "implement:"+edit.key, bad, implementBody, surfaceTree))
	}
	checkInputs(t, surfacematrix.Family, pairs)
}

func TestSurfaceMatrixFailsClosed(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, surfacematrix.Family, "tool-profiles-carry-their-tools")
	exempted := rule
	exempted.Exempt = []invariants.Exemption{{Key: "implement:eager:command", Reason: "fixture"}}
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean":            {rule: rule, files: surfaceTree, want: invariantstest.Passes},
		"seeded violation": {rule: rule, files: invariantstest.With(surfaceTree, map[string]string{implementPath: strings.Replace(implementBody, "command: sticky", "command: true", 1)}), want: invariantstest.Violates},
		"renamed anchor": {rule: rule, files: invariantstest.With(surfaceTree, map[string]string{
			profileLoader: "package sandbox\n\nfunc Compile() {}\n",
		}), want: invariantstest.MissesAnchor},
		"stale exemption": {rule: exempted, files: surfaceTree, want: invariantstest.StaleExemption},
		"empty corpus":    {rule: rule, files: nil, want: invariantstest.Fails},
		"unparsable file": {rule: rule, files: invariantstest.With(surfaceTree, map[string]string{
			"lycaon/internal/sandbox/broken.go": "package sandbox\n\nfunc broken( {\n",
		}), want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 1)
		})
	}
}
