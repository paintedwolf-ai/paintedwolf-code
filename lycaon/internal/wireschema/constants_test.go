package wireschema

import "testing"

func TestConstantsRefuseNonStringValues(t *testing.T) {
	t.Parallel()
	for name, schema := range map[string]string{
		"no const":   "{type: string, x-wire-constant: true}",
		"not string": "{type: integer, const: 3, x-wire-constant: true}",
		"bad name":   "{type: string, const: a, x-wire-constant: true, x-go-name: lower}",
	} {
		if _, err := Constants([]byte("components:\n  schemas:\n    Value: " + schema + "\n")); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}
