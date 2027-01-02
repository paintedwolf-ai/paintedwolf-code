package query

import (
	"testing"

	"github.com/itchyny/gojq"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Inside JSON a secret is escaped as any other text; a raw text stays as it is.
func TestJqSpellsASecretAsItsOutputNeeds(t *testing.T) {
	const value = "a\"b\\c\nd\u00e9"
	reference := secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")
	for name, tc := range map[string]struct {
		layout outputLayout
		nested bool
		want   string
	}{
		"json":       {want: `x a\"b\\c\nd` + "\u00e9"},
		"ascii":      {layout: outputLayout{raw: true, ascii: true}, want: `x a\"b\\c\nd\u00e9`},
		"raw":        {layout: outputLayout{raw: true}, want: "x " + value},
		"raw nested": {layout: outputLayout{raw: true}, nested: true, want: `x a\"b\\c\nd` + "\u00e9"},
	} {
		t.Run(name, func(t *testing.T) {
			marks := commandprogram.NewSecretMarks()
			s := &jqSecrets{marks: marks}
			var v any = "x " + marks.Mark(reference)
			if tc.nested {
				v = gojq.ObjectOf("k", v)
			}
			spelled := s.spell(v, tc.layout)
			if object, ok := spelled.(*gojq.OrderedObject); ok {
				spelled, _ = object.Get("k")
			}
			text := marks.Public(spelled.(string))
			filled := secretmatch.ReplaceReferenceTokens(text, func(id string) string {
				derived, ok := marks.Derived(id)
				if !ok {
					return value
				}
				made, err := derived.Make(secretmatch.ReplaceReferenceTokens(derived.Source, func(string) string { return value }))
				if err != nil {
					t.Fatal(err)
				}
				return made
			})
			if filled != tc.want {
				t.Fatalf("output holds %q, want %q", filled, tc.want)
			}
		})
	}
}
