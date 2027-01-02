// Package promptstest builds bundled test renderers.
package promptstest

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
)

var stockProjectedSchemasOnce = sync.OnceValue(func() map[string]map[string]any {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil || eff == nil {
		return nil
	}
	cfg, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil || cfg == nil {
		return nil
	}
	out := make(map[string]map[string]any, len(cfg.Tools))
	for name := range cfg.Tools {
		if meta, ok := cfg.ToolMeta(name); ok && meta.ArgsSchema != nil {
			out[name] = toolschema.ProjectArgsSchema(meta.ArgsSchema)
		}
	}
	return out
})

// ProjectedToolSchemas returns projected stock argument schemas for test fixtures.
func ProjectedToolSchemas(t testing.TB, names ...string) map[string]map[string]any {
	t.Helper()
	all := stockProjectedSchemasOnce()
	if len(all) == 0 {
		t.Fatal("promptstest: failed to load effective tool schemas")
	}
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]map[string]any, len(names))
	for _, name := range names {
		if s, ok := all[name]; ok && s != nil {
			out[name] = s
		}
	}
	return out
}

// StockToolReach builds a test-only toolreach.Request carrying projected schemas for names.
func StockToolReach(t testing.TB, names ...string) toolreach.Request {
	t.Helper()
	return toolreach.Offered(names).WithSchemas(ProjectedToolSchemas(t, names...))
}

// DatabasePrograms is a program table whose turn can run database commands and
// query the host records under reach, addressed as a turn without a folder
// labelled db addresses them.
func DatabasePrograms(reach recordrelations.Reach, programs map[string]bool, modes map[string]map[string]bool) *toolreach.ProgramTable {
	return toolreach.NewProgramTable(programs, modes).
		WithRecordsDatabase(recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)).
		WithRecordRelations(func(relation, _ string) bool { return reach.CanRead(recordrelations.Name(relation)) }).
		WithDatabaseCommands(func(ctx context.Context, words []string) bool {
			return shell.CanRun(ctx, words, reach, shell.TurnWrites{})
		})
}

// WithRecords is a host that lists its records and folder databases and carries
// out every record write.
func WithRecords(host prompts.HostFacts) prompts.HostFacts {
	host.FolderDatabase = host.RootCount > 0
	host.RecordsDatabase = recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)
	host.RecordServices = nil
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		service, err := recordrelations.WriteService(relation.Name)
		if err != nil {
			panic(err)
		}
		if !slices.Contains(host.RecordServices, service) {
			host.RecordServices = append(host.RecordServices, service)
		}
	}
	return host
}

// RecordsReach is StockToolReach for a turn that can query the host records
// under reach.
func RecordsReach(t testing.TB, reach recordrelations.Reach, names ...string) toolreach.Request {
	t.Helper()
	return StockToolReach(t, names...).WithProgramTable(DatabasePrograms(reach,
		map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}}))
}

// RecordsWriteReach is RecordsReach for a turn that reads every host record and
// carries out operations.
func RecordsWriteReach(t testing.TB, operations []string, names ...string) toolreach.Request {
	t.Helper()
	writes := make(map[string]bool, len(operations))
	for _, operation := range operations {
		writes[operation] = true
	}
	reach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), WriteOperations: writes}
	turnWrites := shell.TurnWrites{
		Mode:   recordrelations.WriteModeNormal,
		Serves: func(string) bool { return true },
	}
	return StockToolReach(t, names...).WithProgramTable(
		toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}}).
			WithRecordsDatabase(recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)).
			WithRecordRelations(func(relation, _ string) bool { return reach.CanRead(recordrelations.Name(relation)) }).
			WithRecordWrites(writes).
			WithDatabaseCommands(func(ctx context.Context, words []string) bool {
				return shell.CanRun(ctx, words, reach, turnWrites)
			}),
	)
}

// GuidanceRenderer returns a renderer over the bundled guidance templates.
func GuidanceRenderer(t testing.TB) *prompts.GuidanceRenderer {
	t.Helper()
	return BundledRenderer()
}

// BundledRenderer returns a bundled guidance renderer.
func BundledRenderer() *prompts.GuidanceRenderer {
	// Re-executed test helpers can start outside the checkout. Bundled
	// guidance reads the effective catalog without a filesystem overlay.
	return prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
}

// InjectRenderer returns a bundled inject renderer.
func InjectRenderer(t testing.TB) *prompts.InjectRenderer {
	t.Helper()
	mod := configlayout.FindModuleRoot()
	return prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: mod}))
}
