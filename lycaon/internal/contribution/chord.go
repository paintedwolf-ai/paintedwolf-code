package contribution

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/hostos"
)

// Leader sequences store a symbolic prefix and one bare key.

var namedKeys = map[string]bool{
	"Enter": true, "Escape": true, "Tab": true, "Space": true,
	"Backspace": true, "Delete": true,
	"ArrowUp": true, "ArrowDown": true, "ArrowLeft": true, "ArrowRight": true,
	"Home": true, "End": true,
	"PageUp": true, "PageDown": true,
	"CapsLock": true, "Insert": true, "ScrollLock": true,
	"F1": true, "F2": true, "F3": true, "F4": true, "F5": true, "F6": true,
	"F7": true, "F8": true, "F9": true, "F10": true, "F11": true, "F12": true,
}

// validateBinding accepts one chord or one Leader sequence.
func validateBinding(binding string) error {
	binding = strings.TrimSpace(binding)
	if binding == "" {
		return fmt.Errorf("empty binding")
	}
	parts := strings.Fields(binding)
	switch len(parts) {
	case 1:
		return validateChord(parts[0])
	case 2:
		if parts[0] != "Leader" {
			return fmt.Errorf("binding %q: a sequence must start with Leader", binding)
		}
		if strings.Contains(parts[1], "+") {
			return fmt.Errorf("binding %q: the key after Leader must be bare", binding)
		}
		return validateKey(parts[1])
	default:
		return fmt.Errorf("binding %q: at most two steps (Leader + key)", binding)
	}
}

var punctKeys = map[string]bool{
	",": true, "/": true, ".": true, ";": true, "'": true,
	"[": true, "]": true, "\\": true, "-": true, "=": true, "`": true,
	"?": true,
}

func splitChord(chord string) ([]string, string) {
	if strings.HasSuffix(chord, "++") {
		prefix := strings.TrimSuffix(chord, "++")
		if prefix == "" {
			return nil, "+"
		}
		return strings.Split(prefix, "+"), "+"
	}
	tokens := strings.Split(chord, "+")
	if len(tokens) == 1 {
		return nil, tokens[0]
	}
	return tokens[:len(tokens)-1], tokens[len(tokens)-1]
}

func validateChord(chord string) error {
	if chord == "Leader" {
		return fmt.Errorf("leader alone is not a binding")
	}
	mods, key := splitChord(chord)
	seen := map[string]bool{}
	for _, token := range mods {
		if !slices.Contains(shellVocabulary.ChordModifiers, token) {
			return fmt.Errorf("chord %q: unknown modifier %q", chord, token)
		}
		if seen[token] {
			return fmt.Errorf("chord %q: duplicate modifier %q", chord, token)
		}
		seen[token] = true
	}
	if err := validateKey(key); err != nil {
		return fmt.Errorf("chord %q: %w", chord, err)
	}
	if key == "?" && seen["Shift"] {
		return fmt.Errorf("chord %q: ? already implies Shift; omit Shift", chord)
	}
	return nil
}

func validateKey(key string) error {
	if key == "" {
		return fmt.Errorf("missing key")
	}
	if namedKeys[key] || punctKeys[key] {
		return nil
	}
	if slices.Contains(shellVocabulary.ChordModifiers, key) {
		return fmt.Errorf("%q is a modifier, not a key", key)
	}
	if len(key) == 1 {
		b := key[0]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			return nil
		}
	}
	return fmt.Errorf("unknown key %q", key)
}

// modKey is the chord token for the key a platform's Mod already presses.
var modKey = map[hostos.Modifier]string{hostos.ModifierControl: "Ctrl", hostos.ModifierMeta: "Super"}

// A chord cannot hold Mod's own key a second time under its separate name.
func bindingProducible(platform, binding string) bool {
	parts := strings.Fields(binding)
	if len(parts) == 2 && parts[0] == "Leader" {
		return true
	}
	if len(parts) != 1 {
		return false
	}
	mods, key := splitChord(parts[0])
	held := map[string]bool{}
	for _, token := range mods {
		held[token] = true
	}
	if key == "?" && held["Shift"] {
		return false
	}
	return !held[modKey[hostos.CatalogPlatform(platform).Conventions().ShortcutModifier]]
}

// Conflict identity sorts modifiers and preserves key case.
func chordIdentity(binding string) string {
	return orderModifiers(binding, func(a, b string) bool { return a < b })
}

func canonicalChord(binding string) string {
	return orderModifiers(binding, func(a, b string) bool {
		order := shellVocabulary.ChordModifiers
		return slices.Index(order, a) < slices.Index(order, b)
	})
}

func orderModifiers(binding string, less func(a, b string) bool) string {
	parts := strings.Fields(strings.TrimSpace(binding))
	if len(parts) == 2 {
		return "Leader " + parts[1]
	}
	if len(parts) == 0 {
		return ""
	}
	rawMods, key := splitChord(parts[0])
	if len(rawMods) == 0 {
		return key
	}
	mods := append([]string(nil), rawMods...)
	sort.SliceStable(mods, func(i, j int) bool { return less(mods[i], mods[j]) })
	return strings.Join(append(mods, key), "+")
}
