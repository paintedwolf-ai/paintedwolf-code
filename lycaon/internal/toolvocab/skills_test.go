package toolvocab_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	sk := skills.Skill{Name: "search", Body: "Use `restore_version` to locate the definition."}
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
	for _, retired := range []string{"list_dir", "grep", "read", "write"} {
		t.Run(retired, func(t *testing.T) {
			sk := skills.Skill{Name: "retired-" + retired, Body: "Run `" + retired + "` to inspect the tree."}
			// A reader without command cannot reach the replacing forms, so
			// the retired name gates the skill off that reader.
			if skillOffered(t, sk, map[string]bool{"recall": true, "restore_version": true}) {
				t.Fatalf("retired operation %q escaped the offered-tools gate", retired)
			}
			// Retired names resolve through the forms that replaced them, so
			// a mutating command reader is offered the skill.
			if !skillOffered(t, sk, map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}) {
				t.Fatalf("retired operation %q did not resolve through its replacing forms", retired)
			}
		})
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
		Body: "Apply the change with `restore_version` or `terminal_open`.",
		Metadata: map[string]string{
			"paintedwolf.any_of_tools": "restore_version, terminal_open",
		},
	}
	if skillOffered(t, stock, map[string]bool{"command": true}) {
		t.Fatal("disjunctive skill with no any_of member offered was accepted")
	}
	if !skillOffered(t, stock, map[string]bool{"command": true, "terminal_open": true}) {
		t.Fatal("disjunctive skill with one any_of member offered was rejected")
	}
	// any_of members are individually optional in the body scan: one offered
	// member admits the skill even though the other is absent.
	if !skillOffered(t, stock, map[string]bool{"restore_version": true}) {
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
	body := "Use `restore_version` to locate the definition."
	// The reader holds the tool, yet the roster line reaches surfaces that do not.
	named := skills.Skill{Name: "search", Description: "Locate a definition with `restore_version`.", Body: body}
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
	if skillOffered(t, unguarded, map[string]bool{"recall": true, "restore_version": true}) {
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
	// An unguarded mutating form is a hard requirement no profile's offered
	// set satisfies (the invocation resolves through command mutation, not a tool
	// grant), so the skill is not offered to either reader and validation
	// stays silent.
	for _, form := range []string{"sed -i s/OLD/NEW/ FILE", "yq -i '.key = 1' FILE"} {
		t.Run("unguarded/"+form, func(t *testing.T) {
			sk := skills.Skill{Name: "fixer", Body: "Run `" + form + "` to apply the change."}
			if skillOffered(t, sk, map[string]bool{"command": true}) {
				t.Fatalf("form %s escaped the offered-tools gate", form)
			}
			if err := validateWith(t, catalog, "readonly", sk); err != nil {
				t.Fatalf("unoffered skill must be skipped, not rejected: %v", err)
			}
		})
	}
	// Guarded on profile_command_mutation the skill is offered to both
	// readers: the branch drops for the read-only profile and resolves
	// through command mutation for the mutating one.
	for _, form := range []string{"sed -i s/OLD/NEW/ FILE", "yq -i '.key = 1' FILE"} {
		t.Run("guarded/"+form, func(t *testing.T) {
			sk := skills.Skill{
				Name: "fixer",
				Body: "{% if profile_command_mutation %}Run `" + form + "` to apply the change.{% endif %}",
			}
			for _, profile := range []string{"mutating", "readonly"} {
				if err := validateWith(t, catalog, profile, sk); err != nil {
					t.Fatalf("profile=%s form=%s: %v", profile, form, err)
				}
			}
		})
	}
}

func TestUnreachableNamesCommandForms(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{{ID: "stock"}}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	corpus := "Run `sed -i s/OLD/NEW/ FILE` and `restore_version`."
	for _, tc := range []struct {
		name      string
		reachable map[string]bool
		want      []string
	}{
		{"nothing", nil, []string{"restore_version", "sed"}},
		{"command only", map[string]bool{"command": true}, []string{"restore_version", "sed"}},
		{"command mutation", map[string]bool{"command": true, toolcontract.ReachCommandMutation: true}, []string{"restore_version"}},
		{"restore tool", map[string]bool{"command": true, toolcontract.ReachCommandMutation: true, "restore_version": true}, nil},
		{"restore tool without command", map[string]bool{"restore_version": true}, []string{"sed"}},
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
}

func TestUnreachableNamesFlagInvocations(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{{ID: "stock"}}, toolvocab.Provenance{})
	testutil.FailErr(t, "build tool catalog", err)
	corpus := "Write the key with `yq -i --arg v '<ref>' '.k = $v' FILE`."
	nothing := toolvocab.UnreachableNames(catalog, corpus, nil)
	if strings.Join(nothing, ",") != "yq" {
		t.Fatalf("nothing held: %v", nothing)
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
	unoffered := skills.Skill{Name: "fixer", Body: "Run `sed -i s/OLD/NEW/ FILE` to apply the change."}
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
		Tools: map[string]bool{"secret_generate": true, "terminal_open": true},
	}}
	mintSchema := func(properties map[string]any) map[string]map[string]any {
		return map[string]map[string]any{"secret_generate": {"type": "object", "properties": properties}}
	}
	wideMint, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID:        "worker",
		Offered:          readerDeclaredOffer(profiles, "worker", []string{"secret_generate"}, map[string]bool{"secret_generate": true}),
		ProjectedSchemas: mintSchema(map[string]any{"variable": map[string]any{"type": "string"}}),
		Declared:         true,
	})
	testutil.FailErr(t, "wideMint reader", err)
	narrowMint, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID:        "worker",
		Offered:          readerDeclaredOffer(profiles, "worker", []string{"secret_generate"}, map[string]bool{"secret_generate": true}),
		ProjectedSchemas: mintSchema(map[string]any{}),
		Declared:         true,
	})
	testutil.FailErr(t, "narrowMint reader", err)

	wideTerminal, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   readerDeclaredOffer(profiles, "worker", []string{"terminal_open"}, map[string]bool{"terminal_open": true}),
		ProjectedSchemas: map[string]map[string]any{
			"terminal_open": {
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
	testutil.FailErr(t, "wideTerminal reader", err)
	narrowTerminal, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   readerDeclaredOffer(profiles, "worker", []string{"terminal_open"}, map[string]bool{"terminal_open": true}),
		ProjectedSchemas: map[string]map[string]any{
			"terminal_open": {"type": "object", "properties": map[string]any{"socks_proxy": map[string]any{"type": "boolean"}}},
		},
		Declared: true,
	})
	testutil.FailErr(t, "narrowTerminal reader", err)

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
				Body: "{% if can_name_secret_variable %}Mint it via `secret_generate`.{% else %}Load support via `request_tools`.{% endif %}",
			}
			hostRes := skills.Skill{
				Name:     "host-res-" + order.name,
				Body:     "Run `verify`.",
				Metadata: map[string]string{"host_resources": "cloud-cli"},
			}
			check := func(wide bool) {
				mintReader, verifyReader := narrowMint, narrowTerminal
				if wide {
					mintReader, verifyReader = wideMint, wideTerminal
				}
				if got := toolvocab.SkillToolsOfferedForReader(branched, mintReader); got != wide {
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
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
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
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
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
		Profiles:    profiles,
		RootCount:   1,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      plan,
		Offered:   []string{"command", "request_tools"},
	})
	testutil.FailErr(t, "deferred-with-loader reader", err)
	deferredWithoutLoader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      plan,
		Offered:   []string{"command"},
	})
	testutil.FailErr(t, "deferred-without-loader reader", err)
	afterPromotion, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		SessionMode: "agent",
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

// A skill about tables is offered while one of its tables can be queried.
func TestSkillAdmissionFollowsReadableTables(t *testing.T) {
	t.Parallel()
	reader := func(folderDatabase bool, records []recordrelations.Kind) prompts.Reader {
		r, err := prompts.NewReader(prompts.HostFacts{
			Profiles:       []sandbox.ToolProfile{{ID: "worker", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), Records: records}},
			RootCount:      1,
			FolderDatabase: folderDatabase,
			SessionMode:    "agent",
		}, prompts.TurnProjection{ProfileID: "worker", Declared: true})
		testutil.FailErr(t, "reader", err)
		return r
	}
	skill := func(tables string) skills.Skill {
		return skills.Skill{Name: "read-records", Description: "Read back", Body: "Read back what was said.",
			Metadata: map[string]string{"paintedwolf.any_of_relations": tables}}
	}
	open := reader(true, nil)
	noFolder := reader(false, nil)
	noSession := reader(true, []recordrelations.Kind{})
	narrow := reader(true, []recordrelations.Kind{recordrelations.SandboxKind})
	for _, tc := range []struct {
		name   string
		reader prompts.Reader
		tables string
		want   bool
	}{
		{"held", open, "messages", true},
		{"empty grant", noSession, "messages", false},
		{"neither left", noSession, "messages, grants", false},
		{"outside the profile", narrow, "messages", false},
		{"inside the profile", narrow, "messages, grants", true},
		{"code of a folder", open, "calls", true},
		{"code of a folder without a database", noFolder, "calls", false},
		{"records beside such a folder", noFolder, "messages, calls", true},
	} {
		if got := toolvocab.SkillToolsOfferedForReader(skill(tc.tables), tc.reader); got != tc.want {
			t.Errorf("%s: offered = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// A skill about a record change is offered exactly where the texts may teach
// that change.
func TestSkillAdmissionFollowsRecordChanges(t *testing.T) {
	t.Parallel()
	var services []string
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			services = append(services, op.Service)
		}
	}
	offered, withheld := 0, 0
	for _, records := range [][]recordrelations.Kind{nil, {}, {recordrelations.SandboxKind}} {
		for _, database := range []string{"", `"$db/records.db"`} {
			for _, bound := range [][]string{nil, services} {
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:        []sandbox.ToolProfile{{ID: "worker", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), Records: records, RecordWriteOperations: recordrelations.WriteOperations()}},
					RootCount:       1,
					RecordsDatabase: database,
					RecordServices:  bound,
					SessionMode:     "agent",
				}, prompts.TurnProjection{ProfileID: "worker", Declared: true})
				testutil.FailErr(t, "reader", err)
				taught, ok := reader.Facts()["can_write"].(map[string]bool)
				if !ok {
					t.Fatal("the reader states no record changes")
				}
				for _, id := range recordrelations.WriteOperations() {
					skill := skills.Skill{Name: "change-records", Description: "Change a record", Body: "Change it.",
						Metadata: map[string]string{"paintedwolf.any_of_operations": id}}
					got, want := toolvocab.SkillToolsOfferedForReader(skill, reader), taught[strings.ReplaceAll(id, ".", "_")]
					if got != want {
						t.Errorf("%s with records %v, database %q and %d services: offered = %t, want %t", id, records, database, len(bound), got, want)
					}
					if want {
						offered++
					} else {
						withheld++
					}
				}
			}
		}
	}
	if offered == 0 || withheld == 0 {
		t.Fatalf("the cases offered %d changes and withheld %d", offered, withheld)
	}
}

// What a project's skill declares it needs decides whether a reader is offered
// it. The tools its text names do not: that check is for stock skills.
func TestProjectSkillAdmissionFollowsDeclaredNeeds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	declared := map[string]string{
		"about-tables":    "  paintedwolf.any_of_relations: messages\n",
		"about-tools":     "  paintedwolf.any_of_tools: capture_page, terminal_open\n",
		"about-resources": "  host_resources: docker\n",
		"about-nothing":   "  author: someone\n",
	}
	for name, metadata := range declared {
		folder := filepath.Join(dir, skills.ProjectSkillDirs()[0], name)
		testutil.FailErr(t, "create "+name, os.MkdirAll(folder, 0o700))
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(folder, "SKILL.md"),
			[]byte("---\nname: "+name+"\ndescription: A procedure of this project.\nmetadata:\n"+metadata+"---\n\nThen call `measure_page`.\n"), 0o600))
	}
	found, notes := skills.DiscoverProject([]string{dir})
	if len(found) != len(declared) || len(notes) > 0 {
		t.Fatalf("discovered %d of %d skills: %v", len(found), len(declared), notes)
	}
	reader := func(tool string, properties map[string]any, records ...recordrelations.Kind) prompts.Reader {
		r, err := prompts.NewReader(prompts.HostFacts{
			Profiles:    []sandbox.ToolProfile{{ID: "worker", Tools: map[string]bool{tool: true}, CommandEffects: toolcontract.AllCommandEffects(), Records: records}},
			RootCount:   1,
			SessionMode: "agent",
		}, prompts.TurnProjection{
			ProfileID: "worker", Declared: true, Offered: []string{tool},
			ProjectedSchemas: map[string]map[string]any{tool: {"type": "object", "properties": properties}},
		})
		testutil.FailErr(t, "reader", err)
		return r
	}
	command := map[string]any{"command": map[string]any{"type": "string"}}
	resources := map[string]any{"capability_request": map[string]any{
		"type": "object", "properties": map[string]any{"host_resources": map[string]any{"type": "array"}},
	}}
	for _, tc := range []struct {
		name    string
		reader  prompts.Reader
		offered []string
	}{
		{"queries messages", reader("command", command), []string{"about-nothing", "about-tables"}},
		{"no command field", reader("command", nil), []string{"about-nothing"}},
		{"messages denied", reader("command", command, recordrelations.SandboxKind), []string{"about-nothing"}},
		{"holds a named tool", reader("terminal_open", nil), []string{"about-nothing", "about-tools"}},
		{"can ask for resources", reader("terminal_open", resources), []string{"about-nothing", "about-resources", "about-tools"}},
	} {
		var got []string
		for _, skill := range found {
			if toolvocab.SkillToolsOfferedForReader(skill, tc.reader) {
				got = append(got, skill.Name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.offered) {
			t.Errorf("%s: offered %v, want %v", tc.name, got, tc.offered)
		}
	}
}
