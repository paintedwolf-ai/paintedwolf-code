package commandprogram

import (
	"context"
	"maps"
	"slices"
	"strings"
)

// sourceText is how the program set the variable. Its value stays unexpanded,
// because it may be a secret; a variable set another way is only named.
func sourceText(name, text string) string {
	if text == "" {
		return name + "="
	}
	return text
}

// describe keeps the source text a variable was last set with.
func (v *Variables) describe(ctx context.Context, name, text string) error {
	entry := v.values[name]
	if entry.array || !entry.own || entry.source == text {
		return nil
	}
	entry.source = text
	return v.store(ctx, name, entry)
}

// exportedText is the source text of every exported variable the program itself
// set, apart from those the command's own assignments replace.
func exportedText(vars map[string]variable, prefix map[string]scalarAssignment, own []assignment) string {
	texts := map[string]string{}
	for name, entry := range vars {
		if entry.own && entry.exported && entry.set && !entry.array {
			texts[name] = sourceText(name, entry.source)
		}
	}
	for name, a := range prefix {
		texts[name] = sourceText(name, a.text)
	}
	for _, a := range own {
		delete(texts, a.name)
	}
	names := slices.Sorted(maps.Keys(texts))
	for i, name := range names {
		names[i] = texts[name]
	}
	return strings.Join(names, " ")
}
