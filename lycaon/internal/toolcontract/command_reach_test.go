package toolcontract

import (
	"slices"
	"testing"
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
		denied := identities[name]
		if len(denied) == 0 {
			denied = []string{name}
		}
		for _, identity := range denied {
			if reachable(map[string]bool{"command": true, ReachCommandDeniedPrefix + identity: true}) {
				t.Fatalf("denying %s identity %s kept the search reachable", name, identity)
			}
		}
	}
}
