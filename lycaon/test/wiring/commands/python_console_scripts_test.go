package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPythonBundledMarkdownConsoleScript(t *testing.T) {
	p := newProgramHost(t)
	if p.h.Commands.PortablePython() == nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" || os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR") != "" || os.Getenv("PW_PORTABLE_PYTHON_ENGINE_DIR") != "" {
			t.Fatal("staged Python runtime unavailable")
		}
		t.Skip("requires the staged Python image and engine")
	}
	s := p.program(t, "markdown-it guide.md", "")
	testutil.FailErr(t, "seed markdown document", os.WriteFile(filepath.Join(s.dir, "guide.md"), []byte("# Bundled entry\n"), 0600))
	testutil.FailErr(t, "execute command", s.prompt(t.Context()))
	out := s.outcome(t, "program-1")
	if out.Status != 0 || !strings.Contains(out.Stdout, "<h1>Bundled entry</h1>") {
		t.Fatalf("markdown-it status=%d heading=%t module import failure=%t", out.Status, strings.Contains(out.Stdout, "<h1>Bundled entry</h1>"), strings.Contains(out.Stderr, "ImportError"))
	}
}
