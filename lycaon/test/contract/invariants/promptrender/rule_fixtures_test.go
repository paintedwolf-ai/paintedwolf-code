package promptrender_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"

	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"

	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

const guidanceDir = "lycaon/config/packs/painted-wolf/platform/guidance/"

var templateTree = map[string]string{
	guidanceDir + "coordinator-roots-changed.md":                                   "Roots changed: {{ root.label }}.\n",
	guidanceDir + "editor/inline-edit.md":                                          "Editing {{ path }}.\n",
	guidanceDir + "curator/user.md":                                                "Evidence at {{ c.path }}.\n",
	"lycaon/config/packs/painted-wolf/platform/shared/partials/command-surface.md": "{% if session_scratch_dir %}scratch{% endif %}\n",
}

// The family invariantstest.Fails on each kind of drift, shown on the template host-path
// row; the rendering rows read the stock catalog.
func TestPromptRenderFailsClosed(t *testing.T) {
	t.Parallel()
	hostPaths := invariantstest.Rule(t, promptrender.Family, "templates-render-no-host-paths")
	stale := invariantstest.Bare(hostPaths)
	stale.Exempt = []invariants.Exemption{{Call: "check", Finding: "violation", Key: "config/packs/painted-wolf/platform/guidance/retired.md: r.path", Reason: "fixture"}}
	for name, tc := range map[string]struct {
		rule       invariants.Invariant
		files      map[string]string
		want       invariantstest.Outcome
		violations int
	}{
		"clean": {rule: hostPaths, files: templateTree, want: invariantstest.Passes},
		// Every host path variable is caught, and a coordinator kick may not
		// render a bare path.
		"seeded violation": {rule: hostPaths, files: invariantstest.With(templateTree, map[string]string{
			guidanceDir + "coordinator-roots-changed.md": "{{ r.path }} {{ c.old_path }} {{ new_primary.path }} {{ active_root.path }} {{ root.path }} {{ project_dir }} {{ session_scratch_dir }} {{ worker_workspace_path }} {{ path }}\n",
		}), want: invariantstest.Violates, violations: 9},
		"renamed anchor": {rule: hostPaths, files: map[string]string{
			"lycaon/config/packs/painted-wolf/platform/notes/x.md": "{{ path }}\n",
		}, want: invariantstest.MissesAnchor},
		"stale exemption": {rule: stale, files: templateTree, want: invariantstest.StaleExemption},
		"empty corpus": {rule: hostPaths, files: map[string]string{
			guidanceDir + "notes.txt": "not a template\n",
		}, want: invariantstest.Fails},
		"unparsable file": {rule: invariantstest.Rule(t, promptrender.Family, "skills-fit-their-budgets"), files: map[string]string{
			"lycaon/internal/skills/budget.go": "package skills\n\nconst BundledBodyBudget = (\n",
		}, want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, tc.violations)
		})
	}
}

// A skill is admitted only when the tools it names are held, and the
// read-only command projection drops the fields a mutating runner needs.
func TestSkillAdmissionFollowsHeldToolsAndProjectedSchemas(t *testing.T) {
	t.Parallel()
	s, err := promptrender.LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)

	cmdSkill := skills.Parse("command-skill", []byte(
		"---\nname: command-skill\ndescription: Names command.\n---\nRun it in `command`.\n",
	)).Skill
	if skillOffered(t, cmdSkill, map[string]bool{"recall": true}) {
		t.Fatal("skill naming `command` admitted without `command` held")
	}
	readOnlyCommandHeld := map[string]bool{"command": true}
	if toolcontract.CommandLanguageReachable("curl", readOnlyCommandHeld) || toolcontract.CommandLanguageReachable("git commit", readOnlyCommandHeld) {
		t.Fatal("read-only command held set reached curl or git commit")
	}
	cmdMeta, ok := s.Schemas.ToolMeta("command")
	if !ok {
		t.Fatal("missing command schema")
	}
	roCmdSchema := toolschema.PruneCommandReadOnlySchema(cmdMeta.ArgsSchema)
	for _, prunedField := range []string{"capability_request", "capability_request.host_resources", "secret_use", "socks_proxy", "snapshot_capture", "terminal_capture", "verification"} {
		if toolschema.SchemaAcceptsField(roCmdSchema, prunedField) {
			t.Fatalf("read-only projected command schema accepted %q", prunedField)
		}
	}

	verifySkill := skills.Parse("verify-skill", []byte(
		"---\nname: verify-skill\ndescription: Names verify.\n---\nCall `verify`.\n",
	)).Skill
	if skillOffered(t, verifySkill, readOnlyCommandHeld) {
		t.Fatal("skill naming `verify` admitted without `verify` held")
	}
	if !skillOffered(t, verifySkill, map[string]bool{"verify": true}) {
		t.Fatal("skill naming `verify` rejected with `verify` held")
	}
	verifyMeta, ok := s.Schemas.ToolMeta("verify")
	if !ok {
		t.Fatal("missing verify schema")
	}
	projVerify := toolschema.ProjectToolArgsSchema("verify", verifyMeta.ArgsSchema, toolschema.ProjectOptions{})
	for _, keptField := range []string{"capability_request", "capability_request.host_resources", "secret_use", "socks_proxy"} {
		if !toolschema.SchemaAcceptsField(projVerify, keptField) {
			t.Fatalf("projected verify schema missing %q", keptField)
		}
	}
}

// skillOffered reports whether a declared Reader holding held admits sk.
func skillOffered(t *testing.T, sk skills.Skill, held map[string]bool) bool {
	t.Helper()
	reader, err := toolvocabtest.ReaderHolding(held)
	contractcheck.FailErr(t, "reader holding tools", err)
	return toolvocab.SkillToolsOfferedForReader(sk, reader)
}
