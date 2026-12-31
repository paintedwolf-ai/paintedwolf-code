package contribution

import "testing"

// Identity groups collisions; binding_defaults publishes the canonical form in
// the modifier order the dispatcher and keycap UI use.
func TestCanonicalChordIsNotTheIdentitySortKey(t *testing.T) {
	t.Parallel()

	cases := []struct{ binding, identity, canonical string }{
		{"Mod+Alt+D", "Alt+Mod+D", "Mod+Alt+D"},
		{"Alt+Mod+D", "Alt+Mod+D", "Mod+Alt+D"},
		{"Mod+Shift+L", "Mod+Shift+L", "Mod+Shift+L"},
		{"Shift+Mod+L", "Mod+Shift+L", "Mod+Shift+L"},
		{"Mod+Alt+Shift+N", "Alt+Mod+Shift+N", "Mod+Alt+Shift+N"},
		{"Escape", "Escape", "Escape"},
		{"Leader F", "Leader F", "Leader F"},
	}
	for _, tc := range cases {
		if got := chordIdentity(tc.binding); got != tc.identity {
			t.Errorf("chordIdentity(%q) = %q, want %q", tc.binding, got, tc.identity)
		}
		if got := canonicalChord(tc.binding); got != tc.canonical {
			t.Errorf("canonicalChord(%q) = %q, want %q", tc.binding, got, tc.canonical)
		}
	}
}

func TestChordValidationRejectsUnparseablePlusAndSharesSplit(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"Mod++", "Shift+Mod++", "Mod+!", "Mod+@", "+", "Shift+?", "Mod+Shift+?"} {
		if err := validateBinding(bad); err == nil {
			t.Errorf("validateBinding(%q) succeeded, want rejection", bad)
		}
	}
	if bindingProducible("macos", "Shift+?") {
		t.Errorf("bindingProducible(macos, Shift+?) = true, want false")
	}
	if bindingProducible("linux", "Mod+Shift+?") {
		t.Errorf("bindingProducible(linux, Mod+Shift+?) = true, want false")
	}
	if got := canonicalChord("Mod++"); got != "Mod++" {
		t.Errorf("canonicalChord(\"Mod++\") = %q, must not reorder into +Mod+", got)
	}
	if got := chordIdentity("Mod++"); got != "Mod++" {
		t.Errorf("chordIdentity(\"Mod++\") = %q, must not reorder into +Mod+", got)
	}
	if bindingProducible("linux", "Ctrl+Mod++") {
		t.Errorf("bindingProducible(linux, Ctrl+Mod++) = true, want false")
	}

	for _, valid := range []string{
		"Mod+=", "Shift+Mod+=", "Mod+-", "Mod+/", "Mod+?", "Mod+`", "Mod+[", "Mod+]",
		"Mod+K", "Mod+1", "Mod+Enter", "Leader ?", "Leader =",
	} {
		if err := validateBinding(valid); err != nil {
			t.Errorf("validateBinding(%q) unexpected error: %v", valid, err)
		}
		canon := canonicalChord(valid)
		if err := validateBinding(canon); err != nil {
			t.Errorf("canonicalChord(%q) = %q failed re-validation: %v", valid, canon, err)
		}
	}
}
