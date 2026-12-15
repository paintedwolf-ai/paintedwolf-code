// Package watchkindtest enumerates declared wait/watch condition kinds from
// the bundled tool schemas for tests.
package watchkindtest

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func loadSchemaKinds(t testing.TB, tool string) []string {
	t.Helper()
	data, err := config.Read(config.ToolSchemasDir.Join(tool + ".yaml"))
	testutil.FailErr(t, "read "+tool+" tool schema", err)
	entry, err := toolschema.ParseEntry(tool, data)
	testutil.FailErr(t, "parse "+tool+" tool schema", err)
	return toolschema.ConditionKindEnum(entry.Schema)
}

// Names returns every declared wait or watch condition kind, sorted.
func Names(t testing.TB) []string {
	t.Helper()
	seen := map[string]bool{}
	var out []string
	for _, tool := range []string{"wait", "watch"} {
		for _, kind := range loadSchemaKinds(t, tool) {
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
	out := slices.Clone(loadSchemaKinds(t, "wait"))
	slices.Sort(out)
	return out
}
