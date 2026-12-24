package portablepython_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVerifiedInterpreterLayout(t *testing.T) {
	image, engine := requireLiveNativeEngineEnv(t)
	for _, backend := range []pythonruntime.BackendKind{pythonruntime.BackendNativeAOT, pythonruntime.BackendWazeroCompiler} {
		t.Run(string(backend), func(t *testing.T) {
			svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{
				Backend: backend, ImageDir: image, EngineDir: engine, ScratchRoot: t.TempDir(),
			})
			testutil.FailErr(t, "open interpreter", err)
			t.Cleanup(func() { testutil.FailErr(t, "close interpreter", svc.Close(context.Background())) })
			const probe = `
import os, sqlite3, sys
dynamic, = [p for p in sys.path if os.path.basename(p) == "lib-dynload"]
if not os.path.isdir(dynamic) or not dynamic.startswith(sys.exec_prefix + "/"):
    raise AssertionError((sys.exec_prefix, dynamic))
if os.listdir(dynamic):
    raise AssertionError("unexpected dynamic extensions")
try:
    with open(os.path.join(dynamic, "probe"), "wb"):
        raise AssertionError("writable extension directory")
except OSError:
    pass
with sqlite3.connect(":memory:") as db:
    print(db.execute("SELECT 21*2").fetchone()[0])
`
			for _, diagnostic := range []string{"", "guest diagnostic"} {
				code := probe
				if diagnostic != "" {
					code += "sys.stderr.write('guest diagnostic')"
				}
				out, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
					Mode: pythonruntime.ModeCode, Code: code,
				})
				testutil.FailErr(t, "probe stdlib layout", err)
				if out.Backend != backend || !out.CleanCompletion || out.ExitCode != 0 || out.Stdout != "42\n" || out.Stderr != diagnostic {
					t.Fatalf("exit=%d stdout=%q stderr=%q stop=%+v", out.ExitCode, out.Stdout, out.Stderr, out.Stop)
				}
			}
		})
	}
}
