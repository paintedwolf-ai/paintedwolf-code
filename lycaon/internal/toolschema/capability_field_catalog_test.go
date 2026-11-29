package toolschema

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCapabilityFieldCatalogMatchesExecutionContracts(t *testing.T) {
	data, err := config.ReadEmbedded(config.CapabilityRequestFields)
	testutil.FailErr(t, "read stock catalog", err)
	_, err = parseCapabilityFields(data)
	testutil.FailErr(t, "parse stock catalog", err)
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"unknown", string(data) + "\n  test_only: {type: boolean}\n", `"test_only" has no execution contract field`},
		{"missing", strings.Replace(string(data), "  read_path:\n", "  renamed:\n", 1), `"read_path" is not defined`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseCapabilityFields([]byte(tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("catalog returned %v, want %s", err, tc.want)
			}
		})
	}
}
