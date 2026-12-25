package orchestration

import (
	"fmt"
	"testing"
)

var declaredWorkspaceModes = []WorkspaceMode{WorkspaceShared, WorkspaceIsolated}

// Every declared mode validates; an empty or unknown one is refused.
func TestValidateWorkspaceMode(t *testing.T) {
	for _, mode := range declaredWorkspaceModes {
		if err := validateWorkspaceMode(mode); err != nil {
			t.Errorf("%q: %v", mode, err)
		}
	}
	for _, mode := range []WorkspaceMode{"", "invalid"} {
		if err := validateWorkspaceMode(mode); err == nil {
			t.Errorf("%q validated", mode)
		}
	}
}

// For every pattern, a spec shares a tree when it declares shared, and any
// other mode, declared or not, takes the isolated answer.
func TestTopologyRequiresIsolationOnlyWithoutSharedMode(t *testing.T) {
	for _, pattern := range allTopologyPatterns {
		if TopologyRequiresIsolation(TopologySpec{Pattern: pattern, WorkspaceMode: WorkspaceShared}) {
			t.Errorf("%s shared requires isolation", pattern)
		}
		isolated := TopologyRequiresIsolation(TopologySpec{Pattern: pattern, WorkspaceMode: WorkspaceIsolated})
		for _, mode := range []WorkspaceMode{"", "invalid"} {
			if got := TopologyRequiresIsolation(TopologySpec{Pattern: pattern, WorkspaceMode: mode}); got != isolated {
				t.Errorf("%s %q requires isolation = %v, want %v", pattern, mode, got, isolated)
			}
		}
	}
}

// For every pattern, parsing names the declared default for an omitted mode,
// keeps each declared mode and refuses an unknown one.
func TestParseTopologyDeclaresTheWorkspaceMode(t *testing.T) {
	for _, pattern := range allTopologyPatterns {
		doc := func(mode string) []byte {
			return []byte(fmt.Sprintf("id: t\npattern: %s\n%s", pattern, mode))
		}
		spec, err := ParseTopology(doc(""))
		if err != nil {
			t.Fatalf("%s: %v", pattern, err)
		}
		if spec.WorkspaceMode != DefaultWorkspaceMode {
			t.Errorf("%s omitted mode = %q", pattern, spec.WorkspaceMode)
		}
		for _, mode := range declaredWorkspaceModes {
			spec, err := ParseTopology(doc("workspace_mode: " + string(mode) + "\n"))
			if err != nil || spec.WorkspaceMode != mode {
				t.Errorf("%s %q: spec %+v err %v", pattern, mode, spec, err)
			}
		}
		if _, err := ParseTopology(doc("workspace_mode: invalid\n")); err == nil {
			t.Errorf("%s: unknown mode parsed", pattern)
		}
	}
}
