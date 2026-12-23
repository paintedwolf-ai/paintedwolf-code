package browser

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParseChordReadsModifiersThenOneKey(t *testing.T) {
	mod, ok := modifierFor(string(hostKeyboard.ShortcutModifier))
	if !ok {
		t.Fatal("shortcut modifier unavailable")
	}
	cases := []struct {
		chord     string
		modifiers []string
		key, code string
	}{
		{"Enter", nil, "\r", "Enter"},
		{"a", nil, "a", "KeyA"},
		{"Shift+Tab", []string{"Shift"}, "\t", "Tab"},
		{"Mod+Shift+K", []string{string(mod.name), "Shift"}, "K", "KeyK"},
		{"ctrl+ArrowDown", []string{"Control"}, "ArrowDown", "ArrowDown"},
		{"Cmd++", []string{"Meta"}, "+", "NumpadAdd"},
		{" Cmd++ ", []string{"Meta"}, "+", "NumpadAdd"},
		{"+", nil, "+", "NumpadAdd"},
		{"F5", nil, "F5", "F5"},
		{"é", nil, "é", ""},
	}
	for _, tc := range cases {
		stroke, err := parseChord(tc.chord)
		if err != nil {
			t.Fatalf("parseChord(%q): %v", tc.chord, err)
		}
		var names []string
		for _, m := range stroke.modifiers {
			names = append(names, string(m.name))
		}
		if len(names) != len(tc.modifiers) || stroke.key.Key != tc.key || stroke.key.Code != tc.code {
			t.Fatalf("parseChord(%q) = modifiers %v key %q code %q; want %v %q %q", tc.chord, names, stroke.key.Key, stroke.key.Code, tc.modifiers, tc.key, tc.code)
		}
		for i := range names {
			if names[i] != tc.modifiers[i] {
				t.Fatalf("parseChord(%q) modifiers %v, want %v", tc.chord, names, tc.modifiers)
			}
		}
	}
}

func TestParseChordRejectsWhatItCannotPress(t *testing.T) {
	for _, chord := range []string{"", "Hyper+K", "Mod+", "Shift+NotAKey"} {
		if _, err := parseChord(chord); err == nil {
			t.Fatalf("parseChord(%q) accepted an unpressable chord", chord)
		}
	}
}

func TestEditingCommandsFollowTheModifierOrderOfTheCommandTable(t *testing.T) {
	stroke, err := parseChord("Meta+Shift+z")
	testutil.FailErr(t, "parseChord failed", err)
	if got := editingCommandKey(stroke); got != "Shift+Meta+KeyZ" {
		t.Fatalf("editing command key = %q", got)
	}
	if macEditingCommands[editingCommandKey(stroke)][0] != "redo" {
		t.Fatalf("Shift+Meta+Z does not redo")
	}
}

// Mod is each platform's declared shortcut modifier, and only platforms whose
// text fields run editing commands receive them.
func TestKeyboardFollowsThePlatformConvention(t *testing.T) {
	undo, err := parseChord("Meta+z")
	testutil.FailErr(t, "parseChord failed", err)
	for _, platform := range hostos.Platforms() {
		keyboard := platform.Conventions()
		mod, ok := modifierWith("Mod", keyboard)
		want := string(keyboard.ShortcutModifier)
		if !ok || strings.ToLower(string(mod.name)) != want {
			t.Errorf("%s: Mod = %q (%v), want %q", platform, mod.name, ok, want)
		}
		if got := editingCommands(undo, keyboard); (len(got) > 0) != keyboard.TextEditingCommands {
			t.Errorf("%s: editing commands %v with text editing commands %v", platform, got, keyboard.TextEditingCommands)
		}
	}
}

func TestPointerInputsResolveDistinctButtonsAndPhysicalModifiers(t *testing.T) {
	buttons := make(map[int]bool)
	for _, name := range AllBrowserButtonValues() {
		button, err := mouseButton(string(name))
		testutil.FailErr(t, "resolve button", err)
		mask := buttonsMask(button)
		if mask == 0 || buttons[mask] || mask&(mask-1) != 0 {
			t.Fatalf("button %q resolves to invalid or shared mask %d", name, mask)
		}
		buttons[mask] = true
	}
	for _, name := range AllBrowserModifierValues() {
		mod, ok := modifierFor(string(name))
		if !ok || mod.bit == 0 {
			t.Fatalf("unresolved modifier %q", name)
		}
		if name == browserModifierMod {
			if strings.ToLower(string(mod.name)) != string(hostKeyboard.ShortcutModifier) {
				t.Errorf("shortcut resolved to %q, want %q", mod.name, hostKeyboard.ShortcutModifier)
			}
		} else if mod.name != name {
			t.Errorf("physical modifier %q resolved to %q", name, mod.name)
		}
	}
}
