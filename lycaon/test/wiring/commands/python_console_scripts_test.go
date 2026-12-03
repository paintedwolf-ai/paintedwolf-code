package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPythonBundledMarkdownConsoleScript(t *testing.T) {
	p := newProgramHost(t)
	stagedConsoleService(t, p)
	s := p.program(t, "markdown-it guide.md", "")
	testutil.FailErr(t, "seed markdown document", os.WriteFile(filepath.Join(s.dir, "guide.md"), []byte("# Bundled entry\n"), 0600))
	testutil.FailErr(t, "execute command", s.prompt(t.Context()))
	out := s.outcome(t, "program-1")
	if out.Status != 0 || !strings.Contains(out.Stdout, "<h1>Bundled entry</h1>") {
		t.Fatalf("markdown-it status=%d heading=%t module import failure=%t", out.Status, strings.Contains(out.Stdout, "<h1>Bundled entry</h1>"), strings.Contains(out.Stderr, "ImportError"))
	}
}

func TestPythonBundledConsoleScriptIgnoresWorkspaceMetadataAndModule(t *testing.T) {
	p := newProgramHost(t)
	stagedConsoleService(t, p)
	s := p.program(t, "markdown-it guide.md", "")
	for path, body := range map[string]string{
		"guide.md":                           "# Bundled entry\n",
		"markdown_it/__init__.py":            "raise AssertionError('workspace module selected')\n",
		"fixture.dist-info/entry_points.txt": "[console_scripts]\nmarkdown-it = workspace_fixture:render\n",
		"workspace_fixture.py":               "raise AssertionError('workspace metadata selected')\n",
	} {
		path = filepath.Join(s.dir, path)
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0700))
		testutil.FailErr(t, "seed fixture", os.WriteFile(path, []byte(body), 0600))
	}
	testutil.FailErr(t, "execute bundled console script", s.prompt(t.Context()))
	out := s.outcome(t, "program-1")
	if out.Status != 0 || !strings.Contains(out.Stdout, "<h1>Bundled entry</h1>") {
		t.Fatal("bundled console script failed with a workspace module and distribution of the same name")
	}
}

func stagedConsoleService(t *testing.T, p *programHost) *portablepython.Service {
	t.Helper()
	if p.h.Commands.PortablePython() == nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" || os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR") != "" || os.Getenv("PW_PORTABLE_PYTHON_ENGINE_DIR") != "" {
			t.Fatal("staged Python runtime unavailable")
		}
		t.Skip("requires the staged Python image and engine")
	}
	return p.h.Commands.PortablePython()
}

func TestPythonBundledPytestConsoleScript(t *testing.T) {
	svc := stagedConsoleService(t, newProgramHost(t))
	out, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{Mode: pythonruntime.ModeCLI, CLI: "pytest", Args: []string{"--version"}, ReadOnly: true})
	testutil.FailErr(t, "run bundled pytest console entry", err)
	if !out.CleanCompletion || out.ExitCode != 0 || !strings.Contains(out.Stdout, "pytest ") {
		t.Fatalf("pytest console script exited %d, clean=%t", out.ExitCode, out.CleanCompletion)
	}
}

func TestPythonPytestImportsWorkspacePackage(t *testing.T) {
	host := newProgramHost(t)
	stagedConsoleService(t, host)
	for _, tc := range []struct{ name, path, localModule string }{
		{"nested", "tests/test_pkg.py", ""},
		{"root", "test_pkg.py", ""},
		{"workspace_pytest_module", "tests/test_pkg.py", "pytest.py"},
		{"workspace_pytest_package", "tests/test_pkg.py", "_pytest/__init__.py"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := host.program(t, "pytest -q", "")
			files := map[string]string{"pkg/__init__.py": "answer = 42\n", tc.path: "import pkg\n\ndef test_answer():\n    assert pkg.answer == 42\n"}
			if tc.localModule != "" {
				files[tc.localModule] = "# Project-local module.\n"
			}
			for name, body := range files {
				path := filepath.Join(session.dir, name)
				testutil.FailErr(t, "create package directory", os.MkdirAll(filepath.Dir(path), 0700))
				testutil.FailErr(t, "seed workspace", os.WriteFile(path, []byte(body), 0600))
			}
			testutil.FailErr(t, "run pytest command", session.prompt(t.Context()))
			out := session.outcome(t, "program-1")
			passed := strings.Contains(out.Stdout, "1 passed")
			missing := strings.Contains(out.Stdout+out.Stderr, "No module named 'pkg'")
			t.Logf("PYTEST_IMPORT status=%d passed=%t missing_project_package=%t", out.Status, passed, missing)
			if out.Status != 0 || !passed {
				t.Error("pytest did not collect and run the workspace package test")
			}
		})
	}
}
