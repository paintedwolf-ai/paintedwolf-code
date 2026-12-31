package search

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// TestUnresolvedModesAreDeclaredAndTaken ranges over the catalog: every
// unresolved_mode names a declared effect mode, and Prepare on an invocation
// its resolver cannot settle takes that mode.
func TestUnresolvedModesAreDeclaredAndTaken(t *testing.T) {
	h := newHarness(t, nil)
	paths := mustPaths(t, h)
	declared := 0
	for _, command := range h.owners.catalog.Commands {
		if command.UnresolvedMode == "" {
			continue
		}
		declared++
		if !slices.ContainsFunc(command.Effects, func(effect toolcontract.EffectRequirement) bool { return effect.Mode == command.UnresolvedMode }) {
			t.Fatalf("%s unresolved_mode %q is not a declared effect mode", command.Name, command.UnresolvedMode)
		}
		undeclared := h.owners.catalog
		undeclared.Commands = []toolcontract.CommandSpecification{command}
		undeclared.Commands[0].UnresolvedMode = command.UnresolvedMode + "-undeclared"
		if undeclared.ValidateDeclarations() == nil {
			t.Fatalf("%s: loader admitted an undeclared unresolved_mode", command.Name)
		}
		if _, ok := h.owners.spec(command.Name); !ok {
			continue
		}
		// Without an environment the defaults of the command are not known.
		argv := []string{command.Name, "-f", "alpha"}
		req := requestFor(h, argv...)
		req.Environment = nil
		if mode, ok := h.owners.SelectMode(req.Argv); ok {
			t.Fatalf("%v settles to %q; want an unsettled invocation", argv, mode)
		}
		prepared, err := h.owners.Prepare(t.Context(), paths, h.dispatch, req)
		if err != nil {
			t.Fatalf("prepare %v: %v", argv, err)
		}
		if prepared.Mode() != command.UnresolvedMode {
			t.Fatalf("prepare %v mode = %q, want %q", argv, prepared.Mode(), command.UnresolvedMode)
		}
	}
	if declared == 0 {
		t.Fatal("catalog declares no unresolved_mode")
	}
}
