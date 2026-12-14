package portablepython

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An unexpected guest launch fails the test before any guest code can run.
type consoleLaunchObserver struct {
	pythonruntime.Runtime
	t *testing.T
}

func (o consoleLaunchObserver) Execute(context.Context, pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
	o.t.Fatal("guest launched without a unique bundled console entry")
	return nil, nil
}

func TestPythonConsoleScriptRefusalBeforeGuest(t *testing.T) {
	for _, tc := range []struct{ name, metadata, reason string }{
		{"missing", "[console_scripts]\nother = example:other\n", "no entry"},
		{"duplicate", "[console_scripts]\nrender = example:one\nrender = example:two\n", "multiple entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dist := "packages/example.dist-info"
			testutil.FailErr(t, "create bundled distribution", os.MkdirAll(filepath.Join(dir, dist), 0700))
			testutil.FailErr(t, "write bundled metadata", os.WriteFile(filepath.Join(dir, dist, "entry_points.txt"), []byte(tc.metadata), 0600))
			svc := Service{runtime: consoleLaunchObserver{t: t}, imageDir: dir, catalogManifest: pythoncatalog.ImageManifest{PackagesRoot: "packages", Distributions: []pythoncatalog.DistributionRecord{{DistInfoPath: dist, ConsoleScripts: []string{"render"}}}}}
			out, err := svc.ExecuteTool(t.Context(), ToolRequest{Mode: pythonruntime.ModeCLI, CLI: "render"})
			testutil.FailErr(t, "check console script", err)
			if out.ExitCode == 0 || out.Stop == nil || out.Stop.Code != policycode.CommandOperandInvalid || out.Diagnostic == nil || out.Diagnostic.Kind != pythoncatalog.DiagnosticUnknownCLI || !strings.Contains(out.Diagnostic.Message, tc.reason) {
				t.Fatal("missing or duplicate console entry was not refused with its typed diagnosis")
			}
		})
	}
}
