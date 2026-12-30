package contribution

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestShellCommandsCompileOnlyDeclaredFactOperandsAndDestinations(t *testing.T) {
	t.Parallel()
	shell := Shell()
	check := func(fact, operand, destination string, accepted bool) {
		t.Helper()
		body := fmt.Sprintf("id: acme/a:x\ntitle: Open\naction: {kind: navigate, destination: %q}\n", destination)
		if fact != "" {
			body += fmt.Sprintf("when: {fact: %q, is: %q}\n", fact, operand)
		}
		in := CompileInput{Units: []Input{input(KindCommand, "acme/a", "x", body)}}
		if !accepted {
			singleFault(t, in, FaultSchema)
			return
		}
		set := compileWith(t, in)
		cmd, ok := set.Command(ID{Provider: "acme/a", Name: "x"})
		if !ok || cmd.Action.Destination != destination || (fact != "" && (cmd.When == nil || cmd.When.Fact != fact || cmd.When.Is != operand)) {
			t.Fatalf("lost %s=%q or destination %q in compiled command %+v", fact, operand, destination, cmd)
		}
	}
	groups := []struct {
		fact  string
		names []string
	}{
		{"active_view", shell.Views},
		{"view_mounted", shell.FocusRegions},
		{"workspace_kind", shell.WorkspaceKinds},
		{"context_feature", shell.ContextFeatures},
		{"line_layout", shell.LineLayouts},
	}
	for _, group := range groups {
		check(group.fact, "unknown-shell-operand", "home", false)
		for _, other := range groups {
			for _, name := range other.names {
				check(group.fact, name, "home", slices.Contains(group.names, name))
			}
		}
	}
	for _, destination := range shell.NavigateDestinations {
		check("", "", destination, true)
	}
	for _, prefix := range []string{"context.", "settings."} {
		domain := shell.ContextFeatures
		if prefix == "settings." {
			domain = shell.SettingsSections
		}
		check("", "", prefix+"unknown-shell-destination", false)
		for _, name := range slices.Concat(shell.ContextFeatures, shell.SettingsSections) {
			check("", "", prefix+name, slices.Contains(domain, name))
		}
	}
}

func TestShippedFixFindingRequiresActiveFindingOnHost(t *testing.T) {
	t.Parallel()
	units, providers := shippedContributionUnits(t)
	set, err := Compile(CompileInput{
		Units: units,
		UnitProvider: func(unitID string) (string, bool) {
			if provider, ok := providers[unitID]; ok {
				return provider, true
			}
			return "painted-wolf/platform", true
		},
		PackPresent:  func(string) bool { return true },
		ProviderRank: func(string) ProviderRank { return RankStock },
	})
	if err != nil {
		t.Fatalf("compile shipped units: %v", err)
	}
	cmd, ok := set.Command(ID{Provider: "painted-wolf/platform", Name: "editor-verb-fix-finding"})
	if !ok {
		t.Fatal("shipped pack is missing painted-wolf/platform:editor-verb-fix-finding")
	}
	noFinding := func(fact, _ string) bool {
		return fact != "editor_has_finding"
	}
	if got := EvaluateHostCondition(cmd.When, noFinding); got != HostFalse {
		t.Fatalf("without a finding, EvaluateHostCondition = %v want %v", got, HostFalse)
	}
	withFinding := func(fact, _ string) bool {
		return fact == "editor_has_finding"
	}
	if got := EvaluateHostCondition(cmd.When, withFinding); got == HostFalse {
		t.Fatalf("with a finding, EvaluateHostCondition = %v want non-HostFalse", got)
	}
}

func TestShellScopesAndChordModifiersRespectTheirPositions(t *testing.T) {
	t.Parallel()
	shell := Shell()
	checkScope := func(scope string, commandOK, bindingOK bool) {
		t.Helper()
		cmd := Command{Title: "Navigate", Scope: scope, Action: Action{Kind: api.ContributionActionNavigate, Destination: "home"}}
		binding := Keybinding{Command: "acme/a:x", Scope: scope, Bindings: map[string][]string{"macos": {"Mod+Alt+E"}}}
		if err := validateCommand(&cmd, false); (err == nil) != commandOK {
			t.Errorf("command scope %q: err=%v, want accepted=%t", scope, err, commandOK)
		}
		if err := validateKeybinding(&binding, false); (err == nil) != bindingOK {
			t.Errorf("binding scope %q: err=%v, want accepted=%t", scope, err, bindingOK)
		}
	}
	for _, scope := range shell.CommandScopes {
		checkScope(scope, true, true)
		checkScope(scope+" ", false, false)
	}
	checkScope("", true, false)
	for _, modifier := range shell.ChordModifiers {
		if err := validateBinding(modifier + "+E"); err != nil {
			t.Errorf("modifier %q not accepted: %v", modifier, err)
		}
		for _, bad := range []string{modifier, modifier + "+" + modifier + "+E", modifier + "?+E"} {
			if validateBinding(bad) == nil {
				t.Errorf("accepted invalid chord %q", bad)
			}
		}
	}
}
