package fileoutline

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Past the limit a walk visits the top-level keys only, however many lie below them.
func TestConfigKeyWalkSkipsKeysNobodyAsksFor(t *testing.T) {
	const groups, asked = 500, 3
	var json, yaml strings.Builder
	json.WriteString("{")
	for group := range groups {
		fmt.Fprintf(&json, "\"group%d\": {", group)
		fmt.Fprintf(&yaml, "group%d:\n", group)
		for key := range 40 {
			fmt.Fprintf(&json, "\"key%d\": {\"key\": 1},\n", key)
			fmt.Fprintf(&yaml, "  key%d: {key: 1}\n", key)
		}
		json.WriteString("\"last\": 1},\n")
		yaml.WriteString("  last: 1\n")
	}
	json.WriteString("\"end\": 1}")
	yaml.WriteString("end: 1\n")
	for name, walk := range map[string]func(func(string, string, int) bool) error{
		"json": func(visit func(string, string, int) bool) error { return walkJSONKeys(json.String(), visit) },
		"yaml": func(visit func(string, string, int) bool) error { return walkYAMLKeys(yaml.String(), visit) },
	} {
		visits, tops := 0, 0
		testutil.FailErr(t, "walk "+name, walk(func(parent, _ string, _ int) bool {
			visits++
			if parent != "" {
				return false
			}
			tops++
			return tops <= asked
		}))
		if want := groups + 1 + asked*41; visits != want {
			t.Errorf("%s: %d keys visited, want %d", name, visits, want)
		}
	}
}
