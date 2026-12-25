package commands

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every Python program of one command runs and saves its own file.
func TestEachPythonProgramOfACommandRuns(t *testing.T) {
	p := newProgramHost(t)
	requirePythonRuntime(t, p.h.Commands.PortablePython())
	for _, tc := range []struct{ name, command string }{
		{"list", "pytest -q test_a.py && pytest -q test_b.py && pytest -q test_c.py"},
		{"loop", "for f in test_a.py test_b.py test_c.py; do pytest -q $f; done"},
		// A program that ends without reading its input would break the pipe of the one before.
		{"pipeline", "pytest -q test_a.py > a.log | pytest -q test_b.py > b.log | pytest -q test_c.py"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.program(t, tc.command, "")
			for _, name := range []string{"a", "b", "c"} {
				body := "def test_it():\n    open('" + name + ".txt', 'w').write('" + name + "')\n"
				testutil.FailErr(t, "seed test", os.WriteFile(filepath.Join(s.dir, "test_"+name+".py"), []byte(body), 0o600))
			}
			testutil.FailErr(t, "execute command", s.prompt(t.Context()))
			out := s.outcome(t, "program-1")
			if out.Status != 0 {
				t.Fatalf("status %d: %s%s", out.Status, out.Stdout, out.Stderr)
			}
			if tc.name != "pipeline" && strings.Count(out.Stdout, "1 passed") != 3 {
				t.Errorf("each program reports its test: %q", out.Stdout)
			}
			for _, name := range []string{"a", "b", "c"} {
				data, err := os.ReadFile(filepath.Join(s.dir, name+".txt"))
				if errors.Is(err, fs.ErrNotExist) {
					t.Errorf("program %s did not run: %s%s", name, out.Stdout, out.Stderr)
					continue
				}
				testutil.FailErr(t, "read result", err)
				if string(data) != name {
					t.Errorf("%s.txt = %q", name, data)
				}
			}
		})
	}
}
