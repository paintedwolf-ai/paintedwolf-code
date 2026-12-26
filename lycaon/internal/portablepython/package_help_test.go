package portablepython

import (
	"testing"

	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Help without a query is the short index; pip help is the full inventory.
func TestPlainHelpPrintsTheSummary(t *testing.T) {
	t.Parallel()
	manifest := pythoncatalog.ImageManifest{
		SchemaVersion: pythoncatalog.ImageManifestSchemaVersion, ImageID: "help", BuiltAt: "2026-12-05T00:00:00Z", Target: "wasm32-wasi", PackagesRoot: "packages",
		Interpreter:   pythoncatalog.InterpreterInfo{Name: "CPython", Version: "3.12.9"},
		Distributions: []pythoncatalog.DistributionRecord{{Name: "example", NormalizedName: "example", Version: "1.0", License: "MIT", DistInfoPath: "example-1.0.dist-info", Imports: []string{"example"}, Public: true}},
	}
	svc := Service{runtime: consoleLaunchObserver{t: t}, catalogManifest: manifest}
	summary, inventory := pythoncatalog.RenderCompactDiscoverySummary(manifest), pythoncatalog.RenderPackageHelp(manifest)
	if summary == inventory {
		t.Fatal("the summary and the inventory are the same page")
	}
	for _, tc := range []struct {
		module string
		args   []string
		want   string
	}{
		{pythoncatalog.ModulePackageHelp, nil, summary},
		{pythoncatalog.ModulePackageHelp, []string{""}, summary},
		{pythoncatalog.ModulePip, []string{pythoncatalog.InventorySubcommand}, inventory},
	} {
		out, err := svc.ExecuteTool(t.Context(), ToolRequest{ExecutionID: "help", Mode: pythonruntime.ModeModule, Module: tc.module, Args: tc.args})
		testutil.FailErr(t, "ask "+tc.module+" for help", err)
		if out.Stdout != tc.want {
			t.Errorf("%s %q prints:\n%s", tc.module, tc.args, out.Stdout)
		}
	}
}
