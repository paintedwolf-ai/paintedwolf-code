package contract

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

	wantTools := []string{"command", "verify", "terminal_open", "python"}
	for _, code := range []string{"CWD_OUT_OF_SCOPE", "CWD_NOT_DIRECTORY"} {
		entry, ok := cfg.HintCodes[code]
		if !ok {
			t.Fatalf("missing policy %s in stock hint config", code)
		}
		for _, toolName := range wantTools {
			if !slices.Contains(entry.Tools, toolName) {
				t.Errorf("%s selector tools %v missing %q", code, entry.Tools, toolName)
			}
		}
	}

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

	checkFormat := func(toolName string, rej *toolrejection.ToolReject, wantCode string) {
		t.Helper()
		if rej == nil || rej.Code != wantCode {
			t.Fatalf("%s rejection = %+v, want %s", toolName, rej, wantCode)
		}
		if rej.Data["cwd"] == "" {
			t.Fatalf("%s %s missing typed cwd fact: %+v", toolName, wantCode, rej.Data)
		}
		vars := map[string]any{"tool": toolName, "cwd": rej.Data["cwd"], "rejection_code": rej.Code}
		rendered, err := formatter.Format(rej.Code, vars)
		contractcheck.FailErr(t, "format "+toolName+" "+wantCode, err)
		parsed, err := formatter.Parse(rendered)
		contractcheck.FailErr(t, "parse "+toolName+" "+wantCode, err)
		if parsed.Code != wantCode {
			t.Errorf("%s parsed code = %q, want %q", toolName, parsed.Code, wantCode)
		}
	}

	for _, toolName := range []string{"command", "verify", "terminal_open"} {
		_, _, outErr := projectpaths.CommandCwd(context.Background(), tctx, "/etc")
		var outRej *toolrejection.ToolReject
		if !errors.As(outErr, &outRej) {
			t.Fatalf("%s CommandCwd(/etc) = %v, want ToolReject", toolName, outErr)
		}
		checkFormat(toolName, outRej, "CWD_OUT_OF_SCOPE")

		_, _, fileErr := projectpaths.CommandCwd(context.Background(), tctx, "README.md")
		var fileRej *toolrejection.ToolReject
		if !errors.As(fileErr, &fileRej) {
			t.Fatalf("%s CommandCwd(README.md) = %v, want ToolReject", toolName, fileErr)
		}
		checkFormat(toolName, fileRej, "CWD_NOT_DIRECTORY")
	}

	layout := projectpaths.BuildPythonLayout(tctx, false)
	_, pyOutErr := projectpaths.BindPythonCWD(context.Background(), tctx, layout, "/etc")
	var pyOutRej *toolrejection.ToolReject
	if !errors.As(pyOutErr, &pyOutRej) {
		t.Fatalf("BindPythonCWD(/etc) = %v, want ToolReject", pyOutErr)
	}
	checkFormat("python", pyOutRej, "CWD_OUT_OF_SCOPE")

	_, pyFileErr := projectpaths.BindPythonCWD(context.Background(), tctx, layout, "README.md")
	var pyFileRej *toolrejection.ToolReject
	if !errors.As(pyFileErr, &pyFileRej) {
		t.Fatalf("BindPythonCWD(README.md) = %v, want ToolReject", pyFileErr)
	}
	checkFormat("python", pyFileRej, "CWD_NOT_DIRECTORY")
}

func TestCommandCatalogPathHelpAvailable(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	contractcheck.FailErr(t, "load command language catalog", err)

	for _, name := range []string{"cd", "native_path", "pwd"} {
		help, ok := catalog.CommandHelp(name)
		if !ok || help == "" {
			t.Errorf("CommandHelp(%q) ok=%t len=%d", name, ok, len(help))
		}
	}
}
