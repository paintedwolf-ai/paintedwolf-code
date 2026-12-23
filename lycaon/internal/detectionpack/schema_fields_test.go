package detectionpack

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

func TestDetectionRuleSchemaFieldProjectionMatchesRuntime(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "schemas", "detection-rule.schema.json"))
	testutil.FailErr(t, "read detection rule schema", err)
	var doc struct {
		Fields map[string][]string `json:"x-paintedwolf-fields-by-service"`
	}
	testutil.FailErr(t, "parse detection rule schema", json.Unmarshal(raw, &doc))
	want := map[string][]string{
		string(SourceToolExec):       slices.Sorted(maps.Keys(fieldsForSource(SourceToolExec))),
		string(SourceEgressObserved): slices.Sorted(maps.Keys(fieldsForSource(SourceEgressObserved))),
	}
	for source, fields := range doc.Fields {
		sort.Strings(fields)
		doc.Fields[source] = fields
	}
	if !reflect.DeepEqual(doc.Fields, want) {
		t.Fatalf("schema fields=%v runtime=%v", doc.Fields, want)
	}
}

// SocketCapability is the broadest declared scope present; a scope outside
// the declared order reads as broader than every declared one.
func TestSocketCapabilityIsTheBroadestScope(t *testing.T) {
	if got := socketCapability(nil); got != "none" {
		t.Fatalf("no scopes = %q", got)
	}
	declared, err := enumvalues.Of[confine.SocketScope]()
	testutil.FailErr(t, "declared socket scopes", err)
	for _, unknown := range []confine.SocketScope{"", "unlisted"} {
		if unknown.ObservationState() != "" {
			t.Fatalf("unknown %q was assigned authority", unknown)
		}
	}
	var ordered []string
	for _, value := range declared {
		scope := string(value)
		ordered = append(ordered, scope)
		scopes := slices.Clone(ordered)
		if got := socketCapability(scopes); got != scope {
			t.Fatalf("scopes %v = %q, want %q", scopes, got, scope)
		}
		slices.Reverse(scopes)
		if got := socketCapability(scopes); got != scope {
			t.Fatalf("scopes %v = %q, want %q", scopes, got, scope)
		}
		if got := socketCapability(append(append(scopes, "unlisted"), scope)); got != "unlisted" {
			t.Fatalf("an undeclared scope ranked below %q", got)
		}
	}
}
