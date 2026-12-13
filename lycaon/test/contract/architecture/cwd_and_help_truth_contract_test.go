package contract

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestCwdRefusalPoliciesMatchRealProducers(t *testing.T) {
	guidancetestsetup.Install()
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load stock hint config", err)
	formatter := guidance.NewStaticRejectFormatter(cfg)

	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "README.md")
	contractcheck.FailErr(t, "write file", os.WriteFile(filePath, []byte("ok\n"), 0o644))

	tctx := tools.ToolContext{
		Source: tools.ToolSourceContext{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "repo", Variable: "repo", Path: rootDir, IsPrimary: true},
			},
		},
	}

	// Non-python tools: command, verify, terminal_open produce CWD_OUT_OF_SCOPE and CWD_NOT_DIRECTORY via CommandCwd.
	for _, toolName := range []string{"command", "verify", "terminal_open"} {
		_, _, outErr := projectpaths.CommandCwd(context.Background(), tctx, "/etc")
		var outRej *toolrejection.ToolReject
		if !errors.As(outErr, &outRej) || outRej.Code != "CWD_OUT_OF_SCOPE" {
			t.Fatalf("%s CommandCwd(/etc) = %v, want CWD_OUT_OF_SCOPE", toolName, outErr)
		}
		vars := map[string]any{"tool": toolName, "cwd": outRej.Data["cwd"], "rejection_code": outRej.Code}
		rendered, err := formatter.Format(outRej.Code, vars)
		contractcheck.FailErr(t, "format "+toolName+" CWD_OUT_OF_SCOPE", err)
		if !strings.Contains(rendered, "Use an existing directory within this invocation's permitted scope.") {
			t.Errorf("%s CWD_OUT_OF_SCOPE missing standard fix:\n%s", toolName, rendered)
		}
		if strings.Contains(rendered, "mounted folder") {
			t.Errorf("%s CWD_OUT_OF_SCOPE used python fix:\n%s", toolName, rendered)
		}

		_, _, fileErr := projectpaths.CommandCwd(context.Background(), tctx, "README.md")
		var fileRej *toolrejection.ToolReject
		if !errors.As(fileErr, &fileRej) || fileRej.Code != "CWD_NOT_DIRECTORY" {
			t.Fatalf("%s CommandCwd(README.md) = %v, want CWD_NOT_DIRECTORY", toolName, fileErr)
		}
		vars = map[string]any{"tool": toolName, "cwd": fileRej.Data["cwd"], "rejection_code": fileRej.Code}
		rendered, err = formatter.Format(fileRej.Code, vars)
		contractcheck.FailErr(t, "format "+toolName+" CWD_NOT_DIRECTORY", err)
		if !strings.Contains(rendered, "for "+toolName+".") || !strings.Contains(rendered, "Use an existing directory within this invocation's permitted scope.") {
			t.Errorf("%s CWD_NOT_DIRECTORY unexpected output:\n%s", toolName, rendered)
		}
	}

	// Python tool: produces CWD_OUT_OF_SCOPE and CWD_NOT_DIRECTORY via BindPythonCWD.
	layout := projectpaths.BuildPythonLayout(tctx, false)
	_, pyOutErr := projectpaths.BindPythonCWD(context.Background(), tctx, layout, "/etc")
	var pyOutRej *toolrejection.ToolReject
	if !errors.As(pyOutErr, &pyOutRej) || pyOutRej.Code != "CWD_OUT_OF_SCOPE" {
		t.Fatalf("BindPythonCWD(/etc) = %v, want CWD_OUT_OF_SCOPE", pyOutErr)
	}
	pyOutRendered, err := formatter.Format(pyOutRej.Code, map[string]any{"tool": "python", "cwd": pyOutRej.Data["cwd"], "rejection_code": pyOutRej.Code})
	contractcheck.FailErr(t, "format python CWD_OUT_OF_SCOPE", err)
	if !strings.Contains(pyOutRendered, "Choose a mounted folder for cwd. To access a host folder reserved by the Python runtime, use a host file operation.") {
		t.Errorf("python CWD_OUT_OF_SCOPE missing python fix:\n%s", pyOutRendered)
	}

	_, pyFileErr := projectpaths.BindPythonCWD(context.Background(), tctx, layout, "README.md")
	var pyFileRej *toolrejection.ToolReject
	if !errors.As(pyFileErr, &pyFileRej) || pyFileRej.Code != "CWD_NOT_DIRECTORY" {
		t.Fatalf("BindPythonCWD(README.md) = %v, want CWD_NOT_DIRECTORY", pyFileErr)
	}
	pyFileRendered, err := formatter.Format(pyFileRej.Code, map[string]any{"tool": "python", "cwd": pyFileRej.Data["cwd"], "rejection_code": pyFileRej.Code})
	contractcheck.FailErr(t, "format python CWD_NOT_DIRECTORY", err)
	if !strings.Contains(pyFileRendered, "for python.") || !strings.Contains(pyFileRendered, "Use an existing directory within this invocation's permitted scope.") {
		t.Errorf("python CWD_NOT_DIRECTORY unexpected output:\n%s", pyFileRendered)
	}
}

func TestCommandCatalogPathHelpDeduplicated(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	contractcheck.FailErr(t, "load command language catalog", err)

	const repeatedBlock = "No cross-invocation state."
	const pathAddressing = "Path addressing: the statement cwd starts in the session folder"

	for _, name := range []string{"cd", "native_path", "pwd"} {
		help, ok := catalog.CommandHelp(name)
		if !ok {
			t.Fatalf("CommandHelp(%q) not found", name)
		}
		if got := strings.Count(help, repeatedBlock); got != 1 {
			t.Errorf("%s help has %d copies of opening block, want 1:\n%s", name, got, help)
		}
		if !strings.Contains(help, pathAddressing) {
			t.Errorf("%s help missing path addressing sentence:\n%s", name, help)
		}
	}
}
