// Package watchkindtest enumerates declared wait/watch condition kinds from
// the bundled tool schemas for tests.
package watchkindtest

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Names returns every declared wait or watch condition kind, sorted.
func Names(t testing.TB) []string {
	t.Helper()
	schemas, err := toolschema.Load()
	testutil.FailErr(t, "load tool schemas", err)
	seen := map[string]bool{}
	var out []string
	for _, tool := range []string{"wait", "watch"} {
		for _, kind := range toolschema.ConditionKindEnum(schemas[tool].Schema) {
			if !seen[kind] {
				seen[kind] = true
				out = append(out, kind)
			}
		}
	}
	slices.Sort(out)
	return out
}

// WaitKinds returns the condition kinds enumerated by the wait schema, sorted.
func WaitKinds(t testing.TB) []string {
	t.Helper()
	schemas, err := toolschema.Load()
	testutil.FailErr(t, "load tool schemas", err)
	out := slices.Clone(toolschema.ConditionKindEnum(schemas["wait"].Schema))
	slices.Sort(out)
	return out
}
