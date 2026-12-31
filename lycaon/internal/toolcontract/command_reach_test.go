package toolcontract

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHyphenatedCommandFormsInAdmitsDeclaredAliases(t *testing.T) {
	corpus := "Run `repo-map` or its `survey-repo` spelling; `not-a-form` is undeclared."
	got := HyphenatedCommandFormsIn(corpus)
	want := []string{"repo-map", "survey-repo"}
	if len(got) != len(want) {
		t.Fatalf("HyphenatedCommandFormsIn(%q) = %v, want %v", corpus, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("HyphenatedCommandFormsIn(%q) = %v, want %v", corpus, got, want)
		}
	}
}

func TestCommandLanguageReachableResolvesAliasGate(t *testing.T) {
	held := map[string]bool{"command": true, "survey_repo": true}
	if !CommandLanguageReachable("survey-repo", held) {
		t.Fatal("survey-repo should be reachable with command and survey_repo held")
	}
	if CommandLanguageReachable("survey-repo", map[string]bool{"command": true}) {
		t.Fatal("survey-repo must require the survey_repo tool")
	}
	if CommandLanguageReachable("survey-repo", map[string]bool{"survey_repo": true}) {
		t.Fatal("survey-repo must require command")
	}
	if CommandLanguageReachable("repo-map", held) != CommandLanguageReachable("survey-repo", held) {
		t.Fatal("alias and canonical form must agree")
	}

	catalog, err := LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	lang, err := loadCommandReachTables()
	testutil.FailErr(t, "load command reach tables", err)

	baseAdmitted := map[string]bool{
		"command":                        true,
		ReachCommandMutation:             true,
		ReachCommandExternalExec:         true,
		ReachCommandNetworkEgress:        true,
		ReachCommandExternalExecSelector: true,
	}
	if CommandLanguageReachable("undeclared-alias-control", baseAdmitted) {
		t.Fatal("undeclared alias control must not be reachable")
	}

	hyphenated, nonHyphenated := 0, 0
	for _, spec := range catalog.Commands {
		if len(spec.Aliases) == 0 {
			continue
		}
		admitted := maps.Clone(baseAdmitted)
		if tool := CommandFormToolOf(spec.Name); tool != "" {
			admitted[tool] = true
		}
		denied := maps.Clone(admitted)
		for _, id := range lang.identities[spec.Name] {
			denied[ReachCommandDeniedPrefix+id] = true
		}
		noCommand := maps.Clone(admitted)
		delete(noCommand, "command")

		for _, alias := range spec.Aliases {
			if strings.Contains(alias, "-") {
				hyphenated++
			} else {
				nonHyphenated++
			}
			if !CommandLanguageReachable(spec.Name, admitted) || !CommandLanguageReachable(alias, admitted) {
				t.Fatalf("alias %q (canonical %q) must be reachable under admitted tuple", alias, spec.Name)
			}
			if CommandLanguageReachable(spec.Name, denied) || CommandLanguageReachable(alias, denied) {
				t.Fatalf("alias %q (canonical %q) must be excluded when canonical operation is denied", alias, spec.Name)
			}
			if CommandLanguageReachable(spec.Name, noCommand) || CommandLanguageReachable(alias, noCommand) {
				t.Fatalf("alias %q (canonical %q) must not be reachable without command", alias, spec.Name)
			}
			if tool := CommandFormToolOf(spec.Name); tool != "" {
				missingTool := maps.Clone(admitted)
				delete(missingTool, tool)
				if CommandLanguageReachable(alias, missingTool) {
					t.Fatalf("alias %q must require dual-state tool %q", alias, tool)
				}
			}
		}
	}
	if hyphenated == 0 || nonHyphenated == 0 {
		t.Fatalf("expected both hyphenated and non-hyphenated catalog aliases, got hyphenated=%d nonHyphenated=%d", hyphenated, nonHyphenated)
	}
}

func TestCommandFormToolOfResolvesAlias(t *testing.T) {
	if got := CommandFormToolOf("survey-repo"); got != "survey_repo" {
		t.Fatalf("CommandFormToolOf(survey-repo) = %q, want survey_repo", got)
	}
	if got := CommandFormToolOf("repo-map"); got != "survey_repo" {
		t.Fatalf("CommandFormToolOf(repo-map) = %q, want survey_repo", got)
	}
	if got := CommandFormToolOf("not-a-form"); got != "" {
		t.Fatalf("CommandFormToolOf(not-a-form) = %q, want empty", got)
	}
}

func TestCommandLanguageReachableMixedModeAndMutatingForms(t *testing.T) {
	readOnly := map[string]bool{"command": true}
	mutating := map[string]bool{"command": true, ReachCommandMutation: true}
	for _, form := range []string{"find", "sed", "yq"} {
		if !CommandLanguageReachable(form, readOnly) {
			t.Fatalf("%s has a read-only mode and must be reachable on read-only command surfaces", form)
		}
	}
	for _, form := range []string{"edit", "replace-lines", "jq-edit", "rm", "mkdir"} {
		if CommandLanguageReachable(form, readOnly) {
			t.Fatalf("%s requires mutation and must not be reachable on read-only command surfaces", form)
		}
		if !CommandLanguageReachable(form, mutating) {
			t.Fatalf("%s must be reachable when command mutation is held", form)
		}
	}
}

func TestValidateDeclarationsRejectsNegativeWritesOperand(t *testing.T) {
	makeSpec := func(writesOperand *int) CommandSpecification {
		return CommandSpecification{
			Name: "sample",
			Effects: []EffectRequirement{{
				Mode:     "mutate",
				Requires: []string{string(CommandMutation)},
			}},
			OperationModes: []OperationMode{{
				Mode:          "create",
				WritesOperand: writesOperand,
			}},
		}
	}
	if err := makeSpec(nil).validateDeclarations(); err != nil {
		t.Fatalf("optional absent writes_operand refused: %v", err)
	}
	zero := 0
	if err := makeSpec(&zero).validateDeclarations(); err != nil {
		t.Fatalf("writes_operand 0 refused: %v", err)
	}
	negative := -1
	if err := makeSpec(&negative).validateDeclarations(); err == nil {
		t.Fatal("negative writes_operand accepted")
	}
}

// A search capability holds while every command declared in its
// group is reachable, so refusing any one of their policy identities removes it.
func TestSearchGroupsFollowPolicyIdentities(t *testing.T) {
	for _, group := range []string{CapabilityFileSearch, CapabilityProjectTags} {
		t.Run(group, func(t *testing.T) { groupFollowsPolicyIdentities(t, group) })
	}
}

func groupFollowsPolicyIdentities(t *testing.T, group string) {
	t.Helper()
	programs := CapabilityGroupCommands(group)
	if len(programs) == 0 {
		t.Fatal("catalog declares no search command")
	}
	reachable := func(held map[string]bool) bool {
		return !slices.ContainsFunc(programs, func(name string) bool { return !CommandLanguageReachable(name, held) })
	}
	if !reachable(map[string]bool{"command": true}) {
		t.Fatal("read-only command surface should reach every search command")
	}
	identities, err := policyIdentitiesByCommand()
	if err != nil {
		t.Fatalf("policy identities by command: %v", err)
	}
	for _, name := range programs {
		for _, identity := range policyIdentities(identities, name) {
			if reachable(map[string]bool{"command": true, ReachCommandDeniedPrefix + identity: true}) {
				t.Fatalf("denying %s identity %s kept the search reachable", name, identity)
			}
		}
	}
}
