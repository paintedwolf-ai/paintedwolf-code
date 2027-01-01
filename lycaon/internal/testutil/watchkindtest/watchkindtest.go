// Package watchkindtest enumerates the declared wait and watch condition kinds
// for tests.
package watchkindtest

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func names(t testing.TB, has func(toolschema.ConditionKind) bool) []string {
	t.Helper()
	kinds, err := toolschema.LoadConditionKinds()
	testutil.FailErr(t, "load condition kinds", err)
	var out []string
	for _, kind := range kinds {
		if has(kind) {
			out = append(out, kind.Name)
		}
	}
	slices.Sort(out)
	return out
}

// Names returns every declared wait or watch condition kind, sorted.
func Names(t testing.TB) []string {
	t.Helper()
	return names(t, func(toolschema.ConditionKind) bool { return true })
}

// WaitKinds returns the condition kinds a stored wait may hold, sorted.
func WaitKinds(t testing.TB) []string {
	t.Helper()
	return names(t, func(kind toolschema.ConditionKind) bool { return kind.Wait })
}
