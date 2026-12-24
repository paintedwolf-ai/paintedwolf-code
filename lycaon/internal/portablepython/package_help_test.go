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
	manifest := pythoncatalog.ImageManifest{Distributions: []pythoncatalog.DistributionRecord{{Name: "example", NormalizedName: "example", Imports: []string{"example"}, Public: true}}}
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
		{pythoncatalog.ModulePip, []string{"help"}, inventory},
	} {
		out, err := svc.ExecuteTool(t.Context(), ToolRequest{ExecutionID: "help", Mode: pythonruntime.ModeModule, Module: tc.module, Args: tc.args})
		testutil.FailErr(t, "ask "+tc.module+" for help", err)
		if out.Stdout != tc.want {
			t.Errorf("%s %q prints:\n%s", tc.module, tc.args, out.Stdout)
		}
	}
}
