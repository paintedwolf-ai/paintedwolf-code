package toolvocab_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

func TestSkillProcedureToolsMustBeReachable(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	sk := skills.Skill{Name: "search", Body: "Use `source_history` to locate the definition."}
	// explore_readonly holds the tool, so the skill is offered and validates.
	if err := toolvocab.ValidateSkills(catalog, []toolvocab.AgentSurface{{AgentID: "reader", ProfileID: "explore_readonly", Skills: skills.Selector{All: true}}}, []skills.Skill{sk}); err != nil {
		t.Fatalf("profile=explore_readonly: %v", err)
	}
	// acme_narrow lacks the tool, so the skill is not offered to that reader
	// at all and validation stays silent — the runtime never renders it there.
	if skillOffered(t, sk, map[string]bool{"recall": true}) {
		t.Fatal("skill naming an unheld tool escaped the offered-tools gate")
	}
	if err := toolvocab.ValidateSkills(catalog, []toolvocab.AgentSurface{{AgentID: "reader", ProfileID: "acme_narrow", Skills: skills.Selector{All: true}}}, []skills.Skill{sk}); err != nil {
		t.Fatalf("unoffered skill must be skipped, not rejected: %v", err)
	}
}

func TestSkillProcedureRejectsRetiredOperationNames(t *testing.T) {
	// Live command-backed operations (retired standalone tools that still run
	// through command) gate off readers without command/mutation and resolve
	// when mutating command is held.
	for _, op := range []string{"list_dir", "grep", "read", "write"} {
		t.Run("live_op/"+op, func(t *testing.T) {
			sk := skills.Skill{Name: "op-" + op, Body: "Run `" + op + "` to inspect or update the tree."}
			if skillOffered(t, sk, map[string]bool{"recall": true, "source_history": true}) {
				t.Fatalf("command operation %q escaped the offered-tools gate", op)
			}
			if !skillOffered(t, sk, map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}) {
				t.Fatalf("command operation %q did not resolve through command", op)
			}
		})
	}
	// Fully retired edit-family tool names are rejected in authored skill
	// any_of_tools via toolvocab.RetiredNames with typed successors, without
	// remaining callable through command.
	for _, retired := range []string{"edit", "replace_lines", "jq_edit", "code_rewrite"} {
		t.Run("retired_any_of_tools/"+retired, func(t *testing.T) {
			sk := skills.Skill{
				Name:     "retired-" + retired,
				Body:     "Apply the change.",
				Metadata: map[string]string{"paintedwolf.any_of_tools": retired},
			}
			err := toolvocab.RetiredNames(nil, nil, []skills.Skill{sk})
			var retErr *toolcontract.RetiredToolError
			if !errors.As(err, &retErr) || retErr.Tool != retired {
				t.Fatalf("RetiredNames(%q) = %v, want *RetiredToolError for %q", retired, err, retired)
			}
			if toolcontract.CommandLanguageReachable(retired, map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}) {
				t.Fatalf("fully retired tool %q must not be command-language reachable", retired)
			}
		})
	}
	// Authored skill bodies using backticked retired forms (including flags and
	// hyphenated spellings) are rejected by ValidateSkills, while ordinary prose
	// mentioning words like "edit" or "replace lines" is not treated as a call.
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "build mutation effects", err)
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{
		{ID: "mutating", Tools: map[string]bool{"command": true}, CommandEffects: mutation},
	}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"edit_flag", "Run `edit --path a.go --old-string a --new-string b`."},
		{"replace_lines_hyphen", "Run `replace-lines --path a.go --start 1 --end 2 --content x`."},
		{"jq_edit_hyphen", "Run `jq-edit --path a.json --query '.a = 1'`."},
		{"code_rewrite_hyphen", "Run `code-rewrite --path a.go --pattern a --rewrite b`."},
		{"code_rewrite_underscore", "Run `code_rewrite` to transform code."},
	} {
		t.Run("retired_body/"+tc.name, func(t *testing.T) {
			sk := skills.Skill{Name: "bad-" + tc.name, Body: tc.body}
			if err := validateWith(t, catalog, "mutating", sk); err == nil {
				t.Fatalf("ValidateSkills accepted retired executable form in body %q", tc.body)
			}
		})
	}
	proseOnly := skills.Skill{
		Name: "prose-only",
		Body: "Edit the file carefully, replace lines when needed, and verify with `sed -i 's/a/b/' FILE`.",
	}
	if err := validateWith(t, catalog, "mutating", proseOnly); err != nil {
		t.Fatalf("ordinary prose was wrongly rejected as a retired invocation: %v", err)
	}
}

func TestSkillToolsOfferedGatesStockSkillsByRenderedBody(t *testing.T) {
	stock := skills.Skill{
		Name: "review-accessibility",
		Body: "Use `measure_page` and `page_open` to inspect the page, and optionally {% if profile_has_capture_page %}`capture_page`{% endif %}.",
	}
	if skillOffered(t, stock, map[string]bool{"measure_page": true}) {
		t.Fatal("stock skill with missing required tool was accepted")
	}
	if !skillOffered(t, stock, map[string]bool{"measure_page": true, "page_open": true}) {
		t.Fatal("stock skill with all required tools offered was rejected")
	}
	if !skillOffered(t, stock, map[string]bool{"measure_page": true, "page_open": true, "capture_page": true}) {
		t.Fatal("stock skill with the guarded tool offered was rejected")
	}
	// Without the guard the mention is a hard requirement: the retired
	// optional-tool escape hatch is gone, so an unguarded name must gate the skill.
	unguarded := stock
	unguarded.Body = "Use `measure_page` and `page_open` to inspect the page, and optionally `capture_page`."
	if skillOffered(t, unguarded, map[string]bool{"measure_page": true, "page_open": true}) {
		t.Fatal("unguarded tool mention escaped the offered-tools gate")
	}
	userSkill := stock
	userSkill.UserProvided = true
	if !skillOffered(t, userSkill, nil) {
		t.Fatal("user-provided skill was restricted by offered tools")
	}
}

func TestSkillToolsOfferedResolvesCoordinatorBranches(t *testing.T) {
	stock := skills.Skill{
		Name: "split-audit",
		Body: "{% if is_coordinator %}Call `measure_page` for the audit.{% else %}Call `capture_page` to snapshot.{% endif %}",
	}
	if !skillOffered(t, stock, map[string]bool{"task": true, "measure_page": true}) {
		t.Fatal("coordinator branch with offered tools was rejected")
	}
	if skillOffered(t, stock, map[string]bool{"task": true}) {
		t.Fatal("coordinator branch naming an unoffered tool was accepted")
	}
	if !skillOffered(t, stock, map[string]bool{"capture_page": true}) {
		t.Fatal("worker branch with offered tools was rejected")
	}
	if skillOffered(t, stock, map[string]bool{}) {
		t.Fatal("worker branch naming an unoffered tool was accepted")
	}
}

func TestSkillToolsOfferedAnyOfToolsDisjunction(t *testing.T) {
	stock := skills.Skill{
		Name: "mutate-a-tree",
		Body: "Apply the change with `python` or `restore_version`.",
		Metadata: map[string]string{
			"paintedwolf.any_of_tools": "python, restore_version",
		},
	}
	if skillOffered(t, stock, map[string]bool{"command": true}) {
		t.Fatal("disjunctive skill with no any_of member offered was accepted")
	}
	if !skillOffered(t, stock, map[string]bool{"command": true, "restore_version": true}) {
		t.Fatal("disjunctive skill with one any_of member offered was rejected")
	}
	// any_of members are individually optional in the body scan: one offered
	// member admits the skill even though the other is absent.
	if !skillOffered(t, stock, map[string]bool{"python": true}) {
		t.Fatal("disjunctive skill admitted by its only offered member was rejected")
	}
	empty := stock
	empty.Metadata = nil
	if skillOffered(t, empty, map[string]bool{"command": true}) {
		t.Fatal("skill without any_of metadata escaped the body-scan requirement")
	}
	// The disjunction applies even when the body does not name the members.
	unmentioned := skills.Skill{
		Name: "delegate-or-wait",
		Body: "Hand the work off or wait for the person.",
		Metadata: map[string]string{
			"paintedwolf.any_of_tools": "task, wait",
		},
	}
	if skillOffered(t, unmentioned, map[string]bool{"command": true}) {
		t.Fatal("disjunctive requirement was ignored for unmentioned members")
	}
	if !skillOffered(t, unmentioned, map[string]bool{"command": true, "wait": true}) {
		t.Fatal("offered any_of member was not honored for unmentioned members")
	}
}

// skillWithResource binds one references/*.md resource to a stock skill so
// MarkdownResources and ReadResource resolve without a filesystem on disk.
func skillWithResource(body, resource string) skills.Skill {
	fsys := fstest.MapFS{
		"pack/skills/demo/references/usage.md": &fstest.MapFile{Data: []byte(resource)},
	}
	sk := skills.Skill{Name: "demo", Body: body}
	sk.BindResources(fsys, "pack/skills/demo", skills.DiscoverBundledResources(fsys, "pack/skills/demo"), "")
	return sk
}

func validateWith(t *testing.T, catalog *toolvocab.Catalog, profile string, sk skills.Skill) error {
	t.Helper()
	return toolvocab.ValidateSkills(catalog, []toolvocab.AgentSurface{
		{AgentID: "reader", ProfileID: profile, Skills: skills.Selector{All: true}},
	}, []skills.Skill{sk})
}

func TestSkillResourceMentionsMustBeReachable(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	unguarded := skillWithResource(
		"Read the overview first.",
		"Then use `capture_page` to snapshot the page.",
	)
	err = validateWith(t, catalog, "explore_readonly", unguarded)
	if err == nil || !strings.Contains(err.Error(), "capture_page") || !strings.Contains(err.Error(), "references/usage.md") {
		t.Fatalf("unreachable tool in skill resource was not rejected: %v", err)
	}
	guarded := skillWithResource(
		"Read the overview first.",
		"{% if profile_has_capture_page %}Then use `capture_page` to snapshot the page.{% endif %}",
	)
	if err := validateWith(t, catalog, "explore_readonly", guarded); err != nil {
		t.Fatalf("guarded resource mention was rejected: %v", err)
	}
	if err := validateWith(t, catalog, "acme_narrow", guarded); err != nil {
		t.Fatalf("guarded resource mention was rejected for a narrower profile: %v", err)
	}
}

func TestSkillDescriptionsNameNoTools(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	body := "Use `source_history` to locate the definition."
	// The reader holds the tool, yet the roster line reaches surfaces that do not.
	named := skills.Skill{Name: "search", Description: "Locate a definition with `source_history`.", Body: body}
	if err := validateWith(t, catalog, "explore_readonly", named); err == nil {
		t.Fatal("a skill description naming a tool was accepted")
	}
	plain := skills.Skill{Name: "search", Description: "Locate a definition through its history.", Body: body}
	if err := validateWith(t, catalog, "explore_readonly", plain); err != nil {
		t.Fatalf("a description naming no tool was rejected: %v", err)
	}
}

func TestSkillGuardedMentionsResolvePerReader(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	guarded := skills.Skill{
		Name: "snapshot",
		Body: "{% if profile_has_capture_page %}Use `capture_page` for the snapshot.{% endif %}",
	}
	if err := validateWith(t, catalog, "explore_readonly", guarded); err != nil {
		t.Fatalf("guarded mention was rejected for a reader without the tool: %v", err)
	}
	unguarded := guarded
	unguarded.Body = "Use `capture_page` for the snapshot."
	// An unguarded mention is a hard requirement, so the skill is not offered
	// to a reader without the tool at all — validation stays silent because
	// the runtime never renders it for that reader.
	if skillOffered(t, unguarded, map[string]bool{"recall": true, "source_history": true}) {
		t.Fatal("unguarded tool mention escaped the offered-tools gate")
	}
	if err := validateWith(t, catalog, "explore_readonly", unguarded); err != nil {
		t.Fatalf("unoffered skill must be skipped, not rejected: %v", err)
	}
}

func TestSkillMutatingCommandFormsNeedCommandMutation(t *testing.T) {
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "build mutation effects", err)
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "build read-only effects", err)
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{
		{ID: "mutating", Tools: map[string]bool{"command": true}, CommandEffects: mutation},
		{ID: "readonly", Tools: map[string]bool{"command": true}, CommandEffects: readOnly},
	}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	// Surviving mixed-mode (`sed -i`, `yq -i`, `patch`) and pure-mutation
	// (`mkdir`, `chmod`, `tee`) command invocations require command mutation:
	// unguarded they are gated off read-only readers, offered to mutation-enabled
	// readers, and guarded on profile_command_mutation they validate for both.
	for _, form := range []struct {
		name string
		cmd  string
	}{
		{"sed-i", "sed -i 's/a/b/' FILE"},
		{"yq-i", "yq -i '.k = 1' FILE"},
		{"patch", "patch -p1 < diff.patch"},
		{"mkdir", "mkdir -p build"},
		{"chmod", "chmod +x script.sh"},
		{"tee", "tee out.txt"},
	} {
		t.Run("unguarded/"+form.name, func(t *testing.T) {
			sk := skills.Skill{Name: "fixer", Body: "Run `" + form.cmd + "` to apply the change."}
			if skillOffered(t, sk, map[string]bool{"command": true}) {
				t.Fatalf("form %s escaped the offered-tools gate", form.name)
			}
			if !skillOffered(t, sk, map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}) {
				t.Fatalf("form %s was not offered when command mutation is granted", form.name)
			}
			if err := validateWith(t, catalog, "readonly", sk); err != nil {
				t.Fatalf("unoffered skill must be skipped, not rejected: %v", err)
			}
		})
		t.Run("guarded/"+form.name, func(t *testing.T) {
			sk := skills.Skill{
				Name: "fixer",
				Body: "{% if profile_command_mutation %}Run `" + form.cmd + "` to apply the change.{% endif %}",
			}
			for _, profile := range []string{"mutating", "readonly"} {
				if err := validateWith(t, catalog, profile, sk); err != nil {
					t.Fatalf("profile=%s form=%s: %v", profile, form.name, err)
				}
			}
		})
	}
	// Read-only patch --dry-run and ordinary prose remain offered to read-only readers.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"patch_dry_run", "Preview with `patch --dry-run -p1 < diff.patch` before applying."},
		{"ordinary_prose", "Do not use mkdir, chmod, tee, or patch directly on read-only surfaces."},
	} {
		t.Run("readonly_control/"+tc.name, func(t *testing.T) {
			sk := skills.Skill{Name: "ctrl-" + tc.name, Body: tc.body}
			if !skillOffered(t, sk, map[string]bool{"command": true}) {
				t.Fatalf("%s was wrongly hidden from a read-only command reader", tc.name)
			}
		})
	}
}

func TestUnreachableNamesCommandForms(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{{ID: "stock"}}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	corpus := "Run `write` and `capture_page` to update and inspect."
	for _, tc := range []struct {
		name      string
		reachable map[string]bool
		want      []string
	}{
		{"nothing", nil, []string{"capture_page", "write"}},
		{"command only", map[string]bool{"command": true}, []string{"capture_page", "write"}},
		{"command mutation", map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}, []string{"capture_page"}},
		{"mutation and capture", map[string]bool{"command": true, toolcontract.ReachCommandMutation: true, "capture_page": true}, nil},
		{"capture without command", map[string]bool{"capture_page": true}, []string{"write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := toolvocab.UnreachableNames(catalog, corpus, tc.reachable)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("UnreachableNames = %v, want %v", got, tc.want)
			}
		})
	}
	held := toolvocab.UnreachableNames(catalog, "Use `capture_page` when you need a snapshot.", map[string]bool{"capture_page": true})
	if len(held) != 0 {
		t.Fatalf("held tool reported unreachable: %v", held)
	}
	// Live command-backed operations (grep) and aliases (egrep -> grep) stay gated on command reachability.
	search := "Search the tree with `grep` first."
	for _, tc := range []struct {
		reachable map[string]bool
		want      string
	}{
		{map[string]bool{"command": true}, ""},
		{nil, "grep"},
	} {
		if got := toolvocab.UnreachableNames(catalog, search, tc.reachable); strings.Join(got, ",") != tc.want {
			t.Fatalf("grep with %v: UnreachableNames = %v, want %q", tc.reachable, got, tc.want)
		}
	}
	if !toolcontract.CommandLanguageReachable("egrep", map[string]bool{"command": true}) ||
		toolcontract.CommandLanguageReachable("egrep", nil) {
		t.Fatal("egrep alias must follow command reachability")
	}
	// Removed bare external and retired edit-family names must not be reserved as callable native command forms.
	removed := "Run `repo-map`, `survey-repo`, `summarize`, `outline`, `edit`, `replace-lines`, `jq-edit`, or `code-rewrite` if installed."
	if got := toolvocab.UnreachableNames(catalog, removed, nil); len(got) != 0 {
		t.Fatalf("removed names flagged as reserved command forms: %v", got)
	}
	for _, name := range []string{"repo-map", "survey-repo", "summarize", "outline", "edit", "replace-lines", "jq-edit", "code-rewrite"} {
		if toolcontract.CommandLanguageReachable(name, map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}) {
			t.Fatalf("removed name %q still reported command-language reachable", name)
		}
	}
}

func TestUnreachableNamesFlagInvocations(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{{ID: "stock"}}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	corpus := "Write the key with `sed -i 's/OLD/NEW/' FILE`, or `yq -i '.k = \"v\"' FILE` for YAML."
	nothing := toolvocab.UnreachableNames(catalog, corpus, nil)
	if strings.Join(nothing, ",") != "sed,yq" {
		t.Fatalf("nothing held: %v", nothing)
	}
	cmdOnly := toolvocab.UnreachableNames(catalog, corpus, map[string]bool{"command": true})
	if strings.Join(cmdOnly, ",") != "sed,yq" {
		t.Fatalf("command without mutation must reject in-place sed/yq: %v", cmdOnly)
	}
	readOnlyCorpus := "Read with `sed -n '1,5p' FILE` or `yq '.k' FILE`."
	if got := toolvocab.UnreachableNames(catalog, readOnlyCorpus, map[string]bool{"command": true}); len(got) != 0 {
		t.Fatalf("command without mutation must allow read-only sed/yq: %v", got)
	}
	held := toolvocab.UnreachableNames(catalog, corpus, map[string]bool{"command": true, toolcontract.ReachCommandMutation: true})
	if len(held) != 0 {
		t.Fatalf("command mutation held: %v", held)
	}
	if got := toolvocab.UnreachableNames(catalog, "Check state with `git status --short` first.", nil); len(got) != 0 {
		t.Fatalf("unregistered program with flags flagged: %v", got)
	}
}

func TestToolsInDistinguishesHostResourceSectionFromProse(t *testing.T) {
	schemas := &toolschema.Config{
		Tools: map[string]toolschema.Entry{
			"python": {Description: "Run helper scripts."},
		},
	}
	catalog, err := toolvocab.NewCatalog(schemas, []sandbox.ToolProfile{{ID: "stock"}}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)

	// Positive control: plain host-resource IDs emitted by host-resources.md are not tool calls.
	roster := "## Host resources\n\nObserved on this device.\n\n- Runtimes: go allow, python allow\n\n## Invariants\n\nStay grounded.\n"
	if got := toolvocab.UnreachableNames(catalog, roster, nil); len(got) != 0 {
		t.Fatalf("plain host-resource roster line falsely flagged as unreachable tool: %v", got)
	}

	// Negative control: an actual backticked tool mention — even inside a roster bullet —
	// must still be detected as unreachable.
	for _, prose := range []string{
		"Use `python` to run helper scripts.",
		"## Host resources\n\n- Runtimes: call `python` here\n\n## Invariants\n",
		"## Host resources\n\n- Runtimes: python allow\n\n## Invariants\n\nCall `python` directly.\n",
	} {
		got := toolvocab.UnreachableNames(catalog, prose, nil)
		if strings.Join(got, ",") != "python" {
			t.Fatalf("negative control %q: UnreachableNames = %v, want [python]", prose, got)
		}
	}
}

func TestValidateSkillsSkipsUnofferedSkills(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	offered := skills.Skill{Name: "recall-notes", Body: "Use `recall` to find prior notes."}
	if err := validateWith(t, catalog, "explore_readonly", offered); err != nil {
		t.Fatalf("offered skill must validate: %v", err)
	}
	// A skill the reader is not offered (its unguarded mutating invocation
	// names tools the profile cannot supply) is skipped, matching the runtime
	// and contract matrix, which never render it for that reader.
	unoffered := skills.Skill{Name: "fixer", Body: "Run `mkdir -p build` to apply the change."}
	if err := validateWith(t, catalog, "explore_readonly", unoffered); err != nil {
		t.Fatalf("unoffered skill must be skipped, not rejected: %v", err)
	}
	// Vocabulary hygiene still applies to skills no reader is offered.
	bogus := skills.Skill{
		Name: "daydream",
		Body: "Think.",
		Metadata: map[string]string{
			"paintedwolf.any_of_tools": "bogus_tool",
		},
	}
	err = validateWith(t, catalog, "explore_readonly", bogus)
	if err == nil || !strings.Contains(err.Error(), "bogus_tool") {
		t.Fatalf("unknown any_of_tools member was not rejected: %v", err)
	}
}

func TestSkillRejectsUnknownProfileHasIdentifier(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	bogus := skills.Skill{
		Name: "daydream",
		Body: "{% if profile_has_bogus_tool %}Use `recall`.{% endif %}",
	}
	err = validateWith(t, catalog, "explore_readonly", bogus)
	if err == nil || !strings.Contains(err.Error(), "profile_has_bogus_tool") {
		t.Fatalf("unknown profile_has_ identifier was not rejected: %v", err)
	}
	inResource := skillWithResource(
		"Read the overview.",
		"{% if profile_has_bogus_tool %}Then continue.{% endif %}",
	)
	err = validateWith(t, catalog, "explore_readonly", inResource)
	if err == nil || !strings.Contains(err.Error(), "profile_has_bogus_tool") {
		t.Fatalf("unknown identifier in resource was not rejected: %v", err)
	}
	alias := skills.Skill{
		Name: "writer",
		Body: "{% if profile_has_write_tools %}Apply the change with `write`.{% endif %}",
	}
	if err := validateWith(t, catalog, "explore_readonly", alias); err != nil {
		t.Fatalf("write_tools alias was rejected: %v", err)
	}
}

func TestSkillRejectsUnknownAnyOfToolsMember(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, readOnlyProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	bogus := skills.Skill{
		Name: "either",
		Body: "Ask the person or wait.",
		Metadata: map[string]string{
			"paintedwolf.any_of_tools": "bogus_tool, capture_page",
		},
	}
	err = validateWith(t, catalog, "explore_readonly", bogus)
	if err == nil || !strings.Contains(err.Error(), "bogus_tool") {
		t.Fatalf("unknown any_of_tools member was not rejected: %v", err)
	}
	real := bogus
	real.Metadata = map[string]string{"paintedwolf.any_of_tools": "capture_page"}
	if err := validateWith(t, catalog, "explore_readonly", real); err != nil {
		t.Fatalf("registered any_of_tools member was rejected: %v", err)
	}
}

// Identical offered names with different projected schemas must not collide in either order.
func TestSkillToolsOfferedForReaderDistinguishesProjectedSchemasBothOrders(t *testing.T) {
	profiles := []sandbox.ToolProfile{{
		ID:    "worker",
		Tools: map[string]bool{"ask_user": true, "verify": true},
	}}
	makeAskSchema := func(enumVals []any) map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"response_type": map[string]any{"type": "string", "enum": enumVals},
				"secret":        map[string]any{"type": "object"},
			},
		}
	}
	wideAsk, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   readerDeclaredOffer(profiles, "worker", []string{"ask_user"}, map[string]bool{"ask_user": true}),
		ProjectedSchemas: map[string]map[string]any{
			"ask_user": makeAskSchema([]any{"text", "secret"}),
		},
		Declared: true,
	})
	testutil.FailErr(t, "wideAsk reader", err)
	narrowAsk, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   readerDeclaredOffer(profiles, "worker", []string{"ask_user"}, map[string]bool{"ask_user": true}),
		ProjectedSchemas: map[string]map[string]any{
			"ask_user": makeAskSchema([]any{"text", "single_choice"}),
		},
		Declared: true,
	})
	testutil.FailErr(t, "narrowAsk reader", err)

	wideVerify, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   readerDeclaredOffer(profiles, "worker", []string{"verify"}, map[string]bool{"verify": true}),
		ProjectedSchemas: map[string]map[string]any{
			"verify": {
				"type": "object",
				"properties": map[string]any{
					"capability_request": map[string]any{
						"type":       "object",
						"properties": map[string]any{"host_resources": map[string]any{"type": "array"}},
					},
				},
			},
		},
		Declared: true,
	})
	testutil.FailErr(t, "wideVerify reader", err)
	narrowVerify, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   readerDeclaredOffer(profiles, "worker", []string{"verify"}, map[string]bool{"verify": true}),
		ProjectedSchemas: map[string]map[string]any{
			"verify": {"type": "object", "properties": map[string]any{"socks_proxy": map[string]any{"type": "boolean"}}},
		},
		Declared: true,
	})
	testutil.FailErr(t, "narrowVerify reader", err)

	for _, order := range []struct {
		name      string
		wideFirst bool
	}{
		{"wide_then_narrow", true},
		{"narrow_then_wide", false},
	} {
		t.Run(order.name, func(t *testing.T) {
			branched := skills.Skill{
				Name: "secret-branch-" + order.name,
				Body: "{% if can_ask_user_secret %}Collect it via `ask_user`.{% else %}Load support via `request_tools`.{% endif %}",
			}
			hostRes := skills.Skill{
				Name:     "host-res-" + order.name,
				Body:     "Run `verify`.",
				Metadata: map[string]string{"host_resources": "cloud-cli"},
			}
			check := func(wide bool) {
				askReader, verifyReader := narrowAsk, narrowVerify
				if wide {
					askReader, verifyReader = wideAsk, wideVerify
				}
				if got := toolvocab.SkillToolsOfferedForReader(branched, askReader); got != wide {
					t.Fatalf("branched offered(wide=%t) = %t, want %t", wide, got, wide)
				}
				if got := toolvocab.SkillToolsOfferedForReader(hostRes, verifyReader); got != wide {
					t.Fatalf("hostRes offered(wide=%t) = %t, want %t", wide, got, wide)
				}
			}
			check(order.wideFirst)
			check(!order.wideFirst)
		})
	}
}

// skillOffered reports whether a declared Reader holding held admits sk.
func skillOffered(t *testing.T, sk skills.Skill, held map[string]bool) bool {
	t.Helper()
	reader, err := toolvocabtest.ReaderHolding(held)
	testutil.FailErr(t, "reader holding tools", err)
	return toolvocab.SkillToolsOfferedForReader(sk, reader)
}

func TestSkillToolsOfferedCommandSpansWhenCommandDeferred(t *testing.T) {
	allEffects := toolcontract.AllCommandEffects()
	profiles := []sandbox.ToolProfile{
		{
			ID:             "worker",
			Tools:          map[string]bool{"request_tools": true, "command": true},
			StickyTools:    map[string]bool{"request_tools": true},
			CommandEffects: allEffects,
		},
	}
	deferredReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      toolsurface.Compile([]string{"request_tools"}, []string{"command"}),
		Offered:   []string{"request_tools"},
	})
	testutil.FailErr(t, "deferred command reader", err)
	if !slices.Contains(deferredReader.Requestable(), "command") || deferredReader.Held()["command"] {
		t.Fatalf("deferredReader precondition failed: held=%v requestable=%v", deferredReader.Held()["command"], deferredReader.Requestable())
	}
	heldReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      toolsurface.Compile([]string{"request_tools", "command"}, nil),
		Offered:   []string{"request_tools", "command"},
	})
	testutil.FailErr(t, "held command reader", err)

	unsequenced := skills.Skill{
		Name: "third-party-unsequenced-cmd",
		Body: "Check the repository state with `git status` before editing.",
	}
	if toolvocab.SkillToolsOfferedForReader(unsequenced, deferredReader) {
		t.Fatal("skill with unloaded inline command span was admitted when command is deferred")
	}
	if !toolvocab.SkillToolsOfferedForReader(unsequenced, heldReader) {
		t.Fatal("skill with inline command span was rejected when command is held")
	}

	sequenced := skills.Skill{
		Name: "third-party-sequenced-cmd",
		Body: "Call `request_tools(need=\"command\")` first, then run `git status` before editing.",
	}
	if !toolvocab.SkillToolsOfferedForReader(sequenced, deferredReader) {
		t.Fatal("skill loading command before inline command span was rejected when command is deferred")
	}

	crossBlock := skills.Skill{
		Name: "third-party-cross-block-cmd",
		Body: "Load `request_tools(need=\"command\")` upfront.\n\nThen run `git status` to inspect the tree.",
	}
	if toolvocab.SkillToolsOfferedForReader(crossBlock, deferredReader) {
		t.Fatal("skill with request_tools in a different block than its command span was admitted when command is deferred")
	}
}

func TestSkillAdmissionFollowsCapabilityAndMetadataChanges(t *testing.T) {
	t.Parallel()
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "command effects", err)
	profiles := []sandbox.ToolProfile{{
		ID:             "worker",
		Tools:          map[string]bool{"command": true, "secret_generate": true, "request_tools": true},
		CommandEffects: effects,
	}}
	// Use the same deferred plan across readers: deferred with loader offered
	// (reachable via request_tools), deferred without loader (unreachable until
	// promoted), and promoted to offered, while secret_revoke stays absent.
	plan := toolsurface.Compile([]string{"command", "request_tools"}, []string{"secret_generate"})
	deferredWithLoader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      plan,
		Offered:   []string{"command", "request_tools"},
	})
	testutil.FailErr(t, "deferred-with-loader reader", err)
	deferredWithoutLoader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      plan,
		Offered:   []string{"command"},
	})
	testutil.FailErr(t, "deferred-without-loader reader", err)
	afterPromotion, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      plan.Promote("secret_generate"),
		Offered:   []string{"command", "secret_generate"},
	})
	testutil.FailErr(t, "after-promotion reader", err)
	if !deferredWithLoader.Held()["request_tools"] || deferredWithLoader.Held()["secret_generate"] || !slices.Contains(deferredWithLoader.Requestable(), "secret_generate") {
		t.Fatalf("deferredWithLoader precondition failed: held=%v requestable=%v", deferredWithLoader.Held(), deferredWithLoader.Requestable())
	}
	if deferredWithoutLoader.Held()["request_tools"] || deferredWithoutLoader.Held()["secret_generate"] || !slices.Contains(deferredWithoutLoader.Requestable(), "secret_generate") {
		t.Fatalf("deferredWithoutLoader precondition failed: held=%v requestable=%v", deferredWithoutLoader.Held(), deferredWithoutLoader.Requestable())
	}
	if !afterPromotion.Held()["secret_generate"] || slices.Contains(afterPromotion.Requestable(), "secret_generate") {
		t.Fatalf("afterPromotion precondition failed: held=%v requestable=%v", afterPromotion.Held(), afterPromotion.Requestable())
	}

	makeSkill := func(name, anyOf string) skills.Skill {
		return skills.Skill{
			Name:        name,
			Description: "Capability-gated procedure",
			Metadata:    map[string]string{"paintedwolf.any_of_tools": anyOf},
		}
	}

	type admissionStep struct {
		anyOf  string
		reader prompts.Reader
		want   bool
	}
	orders := []struct {
		name  string
		steps []admissionStep
	}{
		{
			name: "offered_then_deferred_then_absent_then_promoted",
			steps: []admissionStep{
				{anyOf: "command", reader: deferredWithLoader, want: true},
				{anyOf: "secret_generate", reader: deferredWithLoader, want: false},
				{anyOf: "secret_revoke", reader: deferredWithLoader, want: false},
				{anyOf: "secret_revoke, command", reader: deferredWithLoader, want: true},
				{anyOf: "secret_revoke, secret_generate", reader: deferredWithLoader, want: false},
				{anyOf: "command", reader: deferredWithoutLoader, want: true},
				{anyOf: "secret_generate", reader: deferredWithoutLoader, want: false},
				{anyOf: "secret_revoke, command", reader: deferredWithoutLoader, want: true},
				{anyOf: "secret_revoke, secret_generate", reader: deferredWithoutLoader, want: false},
				{anyOf: "secret_generate", reader: afterPromotion, want: true},
				{anyOf: "secret_revoke, secret_generate", reader: afterPromotion, want: true},
				{anyOf: "secret_revoke", reader: afterPromotion, want: false},
			},
		},
		{
			name: "absent_then_deferred_then_offered_then_promoted",
			steps: []admissionStep{
				{anyOf: "secret_revoke", reader: deferredWithoutLoader, want: false},
				{anyOf: "secret_generate", reader: deferredWithoutLoader, want: false},
				{anyOf: "secret_revoke, secret_generate", reader: deferredWithoutLoader, want: false},
				{anyOf: "command", reader: deferredWithoutLoader, want: true},
				{anyOf: "secret_revoke, command", reader: deferredWithoutLoader, want: true},
				{anyOf: "secret_revoke", reader: deferredWithLoader, want: false},
				{anyOf: "secret_generate", reader: deferredWithLoader, want: false},
				{anyOf: "secret_revoke, secret_generate", reader: deferredWithLoader, want: false},
				{anyOf: "secret_revoke", reader: afterPromotion, want: false},
				{anyOf: "secret_generate", reader: afterPromotion, want: true},
				{anyOf: "secret_revoke, secret_generate", reader: afterPromotion, want: true},
			},
		},
	}

	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			skillName := "capability-matrix-" + tc.name
			for i, step := range tc.steps {
				got := toolvocab.SkillToolsOfferedForReader(makeSkill(skillName, step.anyOf), step.reader)
				if got != step.want {
					t.Fatalf("step %d (any_of=%q): admitted = %t, want %t", i, step.anyOf, got, step.want)
				}
			}
		})
	}
}

func TestApplyStructuralCodemodDeferredMutationReaders(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "skills", "apply-a-structural-codemod", "SKILL.md"))
	testutil.FailErr(t, "read stock apply-a-structural-codemod skill", err)
	parsed := skills.Parse("apply-a-structural-codemod", raw)
	if len(parsed.Notes) != 0 || parsed.Skill.Name == "" {
		t.Fatalf("parse stock skill: notes=%v name=%q", parsed.Notes, parsed.Skill.Name)
	}
	codemod := parsed.Skill

	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "build read-only effects", err)
	allEffects := toolcontract.AllCommandEffects()

	buildReader := func(t *testing.T, effects toolcontract.CommandEffects, immediate, deferred, deny []string) prompts.Reader {
		t.Helper()
		tools := map[string]bool{}
		sticky := map[string]bool{}
		for _, name := range immediate {
			tools[name] = true
			sticky[name] = true
		}
		for _, name := range deferred {
			tools[name] = true
		}
		prof := sandbox.ToolProfile{
			ID:             "worker",
			Tools:          tools,
			StickyTools:    sticky,
			CommandEffects: effects,
			DenyTools:      deny,
		}
		plan := toolsurface.Compile(immediate, deferred)
		r, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{prof},
			RootCount: 1,
			HasGit:    true,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID: "worker",
			Plan:      plan,
			Offered:   plan.ImmediateNames(),
		})
		testutil.FailErr(t, "build reader", err)
		return r
	}

	cases := []struct {
		name      string
		effects   toolcontract.CommandEffects
		immediate []string
		deferred  []string
		deny      []string
		want      bool
	}{
		{"loaded_mutating", allEffects, []string{"command", "python", "source_history"}, nil, nil, true},
		{"deferred_mutating", allEffects, []string{"request_tools", "python", "source_history"}, []string{"command"}, nil, true},
		{"deferred_readonly", readOnly, []string{"request_tools", "python", "source_history"}, []string{"command"}, nil, false},
		{"deferred_mutating_deny_patch", allEffects, []string{"request_tools", "python", "source_history"}, []string{"command"}, []string{"patch"}, false},
		{"no_loader_deferred_mutating", allEffects, []string{"python", "source_history"}, []string{"command"}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := buildReader(t, tc.effects, tc.immediate, tc.deferred, tc.deny)
			if tc.name == "deferred_mutating" {
				if r.Held()["command"] || r.Held()[toolcontract.ReachCommandMutation] {
					t.Fatalf("deferred reader must not mark command or mutation as held: %v", r.Held())
				}
			}
			if got := toolvocab.SkillToolsOfferedForReader(codemod, r); got != tc.want {
				t.Fatalf("SkillToolsOfferedForReader(apply-a-structural-codemod) = %v, want %v", got, tc.want)
			}
		})
	}

	// Contrast: a non-command deferred any_of_tools skill that calls the deferred
	// tool directly without loading it first must be rejected, while sequencing
	// request_tools(need="web_search") before the call admits it.
	t.Run("deferred_non_command_direct_call_rejected", func(t *testing.T) {
		r := buildReader(t, allEffects, []string{"request_tools"}, []string{"web_search"}, nil)
		direct := skills.Skill{
			Name:     "direct-web",
			Body:     "Run `web_search(query=\"docs\")` to inspect documentation.",
			Metadata: map[string]string{"paintedwolf.any_of_tools": "web_search"},
		}
		if toolvocab.SkillToolsOfferedForReader(direct, r) {
			t.Fatal("deferred non-command direct call without load-before-use was wrongly admitted")
		}
		sequenced := skills.Skill{
			Name:     "sequenced-web",
			Body:     "Call `request_tools(need=\"web_search\")`, then run `web_search(query=\"docs\")`.",
			Metadata: map[string]string{"paintedwolf.any_of_tools": "web_search"},
		}
		if !toolvocab.SkillToolsOfferedForReader(sequenced, r) {
			t.Fatal("deferred non-command skill with explicit load-before-use was wrongly rejected")
		}
	})

	// Contrast: a deferred command skill whose mutating command span appears
	// before request_tools(need="command") must be rejected, while loading
	// command before the span admits it.
	t.Run("deferred_command_span_before_load_rejected", func(t *testing.T) {
		r := buildReader(t, allEffects, []string{"request_tools"}, []string{"command"}, nil)
		reversed := skills.Skill{
			Name:     "reversed-cmd",
			Body:     "1. Run `sed -i 's/old/new/' app.go`.\n\n2. Later call `request_tools(need=\"command\")`.",
			Metadata: map[string]string{"paintedwolf.any_of_tools": "command"},
		}
		if toolvocab.SkillToolsOfferedForReader(reversed, r) {
			t.Fatal("deferred command skill with mutating span before load was wrongly admitted")
		}
		ordered := skills.Skill{
			Name:     "ordered-cmd",
			Body:     "1. Call `request_tools(need=\"command\")`.\n\n2. Run `sed -i 's/old/new/' app.go`.",
			Metadata: map[string]string{"paintedwolf.any_of_tools": "command"},
		}
		if !toolvocab.SkillToolsOfferedForReader(ordered, r) {
			t.Fatal("deferred command skill loading command before span was wrongly rejected")
		}
	})

	// Cache key isolation: two otherwise identical skills differing only in
	// paintedwolf.any_of_tools must not reuse a cached admission result.
	t.Run("cache_key_isolates_paintedwolf_any_of_tools", func(t *testing.T) {
		r := buildReader(t, allEffects, []string{"command"}, nil, nil)
		allowed := skills.Skill{
			Name:        "shared-cache-skill",
			Description: "Shared description.",
			Body:        "Inspect the workspace.",
			Metadata:    map[string]string{"paintedwolf.any_of_tools": "command"},
		}
		disallowed := skills.Skill{
			Name:        "shared-cache-skill",
			Description: "Shared description.",
			Body:        "Inspect the workspace.",
			Metadata:    map[string]string{"paintedwolf.any_of_tools": "web_search"},
		}
		if !toolvocab.SkillToolsOfferedForReader(allowed, r) {
			t.Fatal("offered any_of_tools skill was rejected")
		}
		if toolvocab.SkillToolsOfferedForReader(disallowed, r) {
			t.Fatal("different paintedwolf.any_of_tools reused cached admission")
		}
	})
}
