package toolcontract

import (
	"slices"
	"testing"
)

func TestCatalogEffectModesHaveClosedAdmissionClasses(t *testing.T) {
	catalog, err := LanguageV1()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}
	child, err := NewCommandEffects(CommandReadOnly)
	if err != nil {
		t.Fatalf("compile child effect set: %v", err)
	}
	for _, command := range catalog.Commands {
		for _, mode := range command.Effects {
			if _, err := mode.CommandEffects(&child); err != nil {
				t.Errorf("%s/%s: %v", command.Name, mode.Mode, err)
			}
		}
	}
}

func TestCommandEffectAdmissionRequiresEveryClassAndBoundChildren(t *testing.T) {
	readonly, _ := NewCommandEffects(CommandReadOnly)
	mutation, _ := NewCommandEffects(CommandMutation)
	all := AllCommandEffects()
	for _, class := range all.Classes() {
		bit, err := NewCommandEffects(class)
		if err != nil || !all.Allows(bit) || (all &^ bit).Allows(all) {
			t.Fatalf("removing %s did not restrict the full effect set: %v", class, err)
		}
	}
	writeNetwork, err := (EffectRequirement{Mode: "request", Requires: []string{"write", "egress", "review"}}).CommandEffects(nil)
	if err != nil {
		t.Fatalf("compile write+egress: %v", err)
	}
	if readonly.Allows(writeNetwork) || mutation.Allows(writeNetwork) || !all.Allows(writeNetwork) {
		t.Fatal("set-valued effects admitted by only one class")
	}
	wrapper := EffectRequirement{Mode: "dispatch", Requires: []string{"bound-child-effect-set"}}
	if _, err := wrapper.CommandEffects(nil); err == nil {
		t.Fatal("unbound child admitted")
	}
	undeclared := (AllCommandEffects() | AllCommandTokens()) + 1
	for _, invalid := range []CommandEffects{0, undeclared} {
		if _, err := wrapper.CommandEffects(&invalid); err == nil {
			t.Fatal("empty or unknown bound child admitted as read-only")
		}
	}
	bound, err := wrapper.CommandEffects(&mutation)
	if err != nil || readonly.Allows(bound) || !all.Allows(bound) {
		t.Fatalf("dynamic mutation effects=%v err=%v", bound.Classes(), err)
	}
	if _, err := (EffectRequirement{Mode: "unknown", Requires: []string{"invented-permission"}}).CommandEffects(nil); err == nil {
		t.Fatal("unknown obligation admitted")
	}
	if readonly.Allows(0) || all.Allows(undeclared) {
		t.Fatal("invalid or empty effect set admitted")
	}
	for _, classes := range [][]CommandEffectClass{{"unknown"}, {CommandReadOnly, CommandReadOnly}} {
		if _, err := NewCommandEffects(classes...); err == nil {
			t.Fatalf("invalid classes admitted %v", classes)
		}
	}
	detached := all.Classes()
	detached[0] = "changed"
	if all.Classes()[0] != CommandReadOnly {
		t.Fatal("class projection mutates authority")
	}
}

// A mode with no declared requirements is unclassified, so a new command or
// mode cannot slip in as read-only by omission.
func TestUndeclaredEffectModeIsRefused(t *testing.T) {
	if _, err := (EffectRequirement{Mode: "always"}).CommandEffects(nil); err == nil {
		t.Fatal("a mode without requirements compiled")
	}
	readonly, _ := NewCommandEffects(CommandReadOnly)
	if got, err := (EffectRequirement{Mode: "always", Requires: []string{"pure"}}).CommandEffects(nil); err != nil || got != readonly {
		t.Fatalf("pure mode = %v, %v", got, err)
	}
}

// Narrowing the classes a reader may use never takes a token from it, unless it
// leaves the reader no command at all.
func TestRestrictingClassesKeepsTokens(t *testing.T) {
	classes, tokens := AllCommandEffects(), AllCommandTokens()
	for held := CommandEffects(0); held <= classes; held++ {
		for allowed := CommandEffects(0); allowed <= classes; allowed++ {
			got := (held | tokens).RestrictClasses(allowed)
			want := held&allowed | tokens
			if allowed == 0 {
				want = 0
			}
			if got != want {
				t.Fatalf("%v restricted to %v = %v, want %v", held.Names(), allowed.Names(), got.Names(), want.Names())
			}
		}
	}
}

// A held set carries every effect and token there and back.
func TestReachMarksRoundTripTheEffectSet(t *testing.T) {
	read := commandEffectBit(CommandReadOnly)
	for effects := CommandEffects(0); effects <= AllCommandEffects()|AllCommandTokens(); effects++ {
		held := ReachMarks(true, effects|read)
		held["command"] = true
		if got := HeldCommandEffects(held); got != effects|read {
			t.Fatalf("round trip of %v = %v", (effects | read).Names(), got.Names())
		}
	}
}

// Holding command or python is a way to change files exactly when the reader's
// commands may change them.
func TestCanChangeFilesFollowsToolsAndEffects(t *testing.T) {
	needs := map[string]CommandEffectClass{
		ToolCommand: CommandMutation, ToolPython: CommandMutation, ToolTerminalOpen: CommandExternalExec,
	}
	tools := []string{ToolCommand, ToolPython, ToolTerminalOpen, ToolRead}
	for held := range 1 << len(tools) {
		holds := func(tool string) bool { return held&(1<<slices.Index(tools, tool)) != 0 }
		for _, granted := range [][]CommandEffectClass{{}, {CommandMutation}, {CommandExternalExec}, {CommandMutation, CommandExternalExec}} {
			effects := commandEffectBit(CommandReadOnly)
			for _, class := range granted {
				effects |= commandEffectBit(class)
			}
			want := false
			for tool, class := range needs {
				want = want || holds(tool) && slices.Contains(granted, class)
			}
			if got := CanChangeFiles(func(tool string) bool { return slices.Contains(tools, tool) && holds(tool) }, effects); got != want {
				t.Errorf("held %b with %v: can change files = %t, want %t", held, granted, got, want)
			}
		}
	}
}
