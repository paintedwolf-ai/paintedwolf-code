package scan

import (
	"reflect"
	"testing"
)

// Each declared filter sets exactly one request field, trimmed, and no two
// filters share a field.
func TestQueryStringFiltersSetOneFieldEach(t *testing.T) {
	seen := map[int]string{}
	for _, name := range QueryFilterNames() {
		var req QueryRequest
		req.SetStringFilters(func(arg string) string {
			if arg == name {
				return "  value  "
			}
			return ""
		})
		v := reflect.ValueOf(req)
		set := -1
		for i := range v.NumField() {
			if !v.Field(i).IsZero() {
				if set >= 0 {
					t.Fatalf("filter %q set more than one field", name)
				}
				set = i
				if got := v.Field(i).String(); got != "value" {
					t.Errorf("filter %q set %q, want trimmed value", name, got)
				}
			}
		}
		if set < 0 {
			t.Fatalf("filter %q set no field", name)
		}
		if other, dup := seen[set]; dup {
			t.Errorf("filters %q and %q set the same field", other, name)
		}
		seen[set] = name
	}
}
