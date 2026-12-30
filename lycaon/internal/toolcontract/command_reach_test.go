package toolcontract

import (
	"maps"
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
	makeCatalog := func(writesOperand *int) LanguageCatalog {
		return LanguageCatalog{
			Commands: []CommandSpecification{{
				Name: "sample",
				Effects: []CommandEffectRequirement{{
					Mode:    "mutate",
					Classes: []CommandEffectClass{CommandMutation},
				}},
				OperationModes: []OperationMode{{
					Mode:          "create",
					WritesOperand: writesOperand,
				}},
			}},
		}
	}
	if err := makeCatalog(nil).ValidateDeclarations(); err != nil {
		t.Fatalf("optional absent writes_operand refused: %v", err)
	}
	zero := 0
	if err := makeCatalog(&zero).ValidateDeclarations(); err != nil {
		t.Fatalf("writes_operand 0 refused: %v", err)
	}
	negative := -1
	if err := makeCatalog(&negative).ValidateDeclarations(); err == nil {
		t.Fatal("negative writes_operand accepted")
	}
}
