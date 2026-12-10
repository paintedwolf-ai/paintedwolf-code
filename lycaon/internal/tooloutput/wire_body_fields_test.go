package tooloutput

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
)

// Over budget, every declared body field is shortened and marked; a string
// field outside the declaration keeps its value.
func TestOnlyDeclaredBodyFieldsAreShortened(t *testing.T) {
	long := strings.Repeat("x", 4096)
	for _, field := range wireBodyFields() {
		out := budgetObject(map[string]any{field: long, "identity": long}, 1, 64, 0)
		if got, _ := out[field].(string); len(got) > 64 || out[field+"_truncated"] != true || out[field+"_bytes"] != len(long) {
			t.Fatalf("%s was not shortened: %d bytes", field, len(got))
		}
		if out["identity"] != long {
			t.Fatalf("undeclared field changed beside %s", field)
		}
	}
	for name, raw := range map[string]string{
		"repeated": "body_fields: [diff, diff]\n",
		"reserved": "body_fields: [page_contract]\n",
		"empty":    "body_fields: []\n",
		"field":    "body_fields: [diff]\nextra: 1\n",
	} {
		read := func(config.Rel) ([]byte, error) { return []byte(raw), nil }
		if _, err := loadWireBodyFields(read); err == nil {
			t.Fatalf("%s declaration accepted", name)
		}
	}
}
