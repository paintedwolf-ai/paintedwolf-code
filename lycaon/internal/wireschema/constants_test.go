package wireschema

import "testing"

func TestConstantsRefuseNonStringValues(t *testing.T) {
	t.Parallel()
	for name, schema := range map[string]string{
		"no const":        "{type: string, x-wire-constant: true}",
		"not string":      "{type: integer, const: 3, x-wire-constant: true}",
		"integer const":   "{type: string, const: 3, x-wire-constant: true}",
		"float const":     "{type: string, const: 3.5, x-wire-constant: true}",
		"bool true":       "{type: string, const: true, x-wire-constant: true}",
		"bool false":      "{type: string, const: false, x-wire-constant: true}",
		"null const":      "{type: string, const: null, x-wire-constant: true}",
		"tilde null":      "{type: string, const: ~, x-wire-constant: true}",
		"empty null":      "{type: string, const: , x-wire-constant: true}",
		"bad name":        "{type: string, const: a, x-wire-constant: true, x-go-name: lower}",
	} {
		if _, err := Constants([]byte("components:\n  schemas:\n    Value: " + schema + "\n")); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestConstantsAcceptQuotedStringValues(t *testing.T) {
	t.Parallel()
	raw := []byte("components:\n  schemas:\n    NumericString: {type: string, const: \"3\", x-wire-constant: true}\n    BoolString: {type: string, const: \"true\", x-wire-constant: true}\n")
	got, err := Constants(raw)
	if err != nil {
		t.Fatalf("Constants: %v", err)
	}
	if len(got) != 2 || got[0].Value != "3" || got[1].Value != "true" {
		t.Fatalf("got = %+v, want quoted string values 3 and true", got)
	}
}
