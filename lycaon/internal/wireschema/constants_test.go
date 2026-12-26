package wireschema

import "testing"

func TestConstantsRefuseUnusableValues(t *testing.T) {
	t.Parallel()
	for name, schema := range map[string]string{
		"no const":   "{type: string, x-wire-constant: true}",
		"not whole":  "{type: integer, const: 3.5, x-wire-constant: true}",
		"wrong type": "{type: boolean, const: true, x-wire-constant: true}",
		"bad name":   "{type: string, const: a, x-wire-constant: true, x-go-name: lower}",
	} {
		if _, err := Constants([]byte("components:\n  schemas:\n    Value: " + schema + "\n")); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}
