//go:build darwin || linux

package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// What a Python program writes may be of all that it has read, wherever it
// puts it, and its moves and removals are those of any other tool.
func TestPythonFilesHaveTheOriginOfWhatTheProgramRead(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover Python runtime", err)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", svc.Close(context.WithoutCancel(t.Context()))) })

	const both = otherURL + " " + pageURL
	for name, program := range map[string]struct {
		code string
		want map[string]string
	}{
		"copy":    {`open('new.txt', 'w').write(open('page.txt').read())`, map[string]string{"new.txt": pageURL}},
		"local":   {`open('page.txt', 'w').write(open('local.txt').read()); os.stat('other.txt')`, map[string]string{"page.txt": ""}},
		"append":  {`open('page.txt', 'a').write('more')`, map[string]string{"page.txt": pageURL}},
		"several": {`open('new.txt', 'w').write(open('page.txt').read() + open('other.txt').read())`, map[string]string{"new.txt": both}},
		"rename":  {`os.rename('page.txt', 'new.txt'); os.rename('repo', 'code')`, map[string]string{"new.txt": pageURL, "page.txt": "", "code/code.txt": repoURL, "repo/code.txt": ""}},
		"remove":  {`shutil.rmtree('repo'); os.mkdir('repo'); open('repo/code.txt', 'w').write('mine')`, map[string]string{"repo/code.txt": ""}},
		"scratch": {`open(os.environ['scratch'] + '/new.txt', 'w').write(open('page.txt').read())`, map[string]string{"@scratch/new.txt": pageURL}},
		"temporary": {
			`tmp = os.environ['scratch'] + '/.tmp/'; open(tmp + 'a', 'w').write(open('page.txt').read()); os.rename(tmp + 'a', tmp + 'b')`,
			map[string]string{"@scratch/.tmp/a": "", "@scratch/.tmp/b": pageURL},
		},
		"temporary file read again": {
			`tmp = os.environ['scratch'] + '/.tmp/a'; open(tmp, 'w').write('mine'); open('new.txt', 'w').write(open(tmp).read())`,
			map[string]string{"new.txt": "", "@scratch/.tmp/a": ""},
		},
	} {
		for _, direct := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " by python", false: " by command"}[direct], func(t *testing.T) {
				f := originFixture(t)
				runner := usePython(f, svc)
				code := "import os, shutil\n" + program.code
				if direct {
					raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, runner.Run)
					testutil.FailErr(t, "run Python", err)
					if !strings.Contains(raw, `"exit_code":0`) {
						t.Fatalf("Python failed: %s", raw)
					}
				} else {
					testutil.FailErr(t, "write the program", os.WriteFile(filepath.Join(f.Dir, "step.py"), []byte(code), 0o600))
					runOriginCommand(t, f, `export scratch; python3 step.py`, false)
				}
				assertFileOrigins(t, f, program.want)
			})
		}
	}
	t.Run("piped", func(t *testing.T) {
		f := originFixture(t)
		usePython(f, svc)
		runOriginCommand(t, f, `cat page.txt | python3 -c "import sys; open('new.txt', 'w').write(sys.stdin.read())"`, false)
		assertFileOrigins(t, f, map[string]string{"new.txt": pageURL})
	})
}

func usePython(f *programtest.Fixture, svc *portablepython.Service) *portablePythonRunner {
	runner := &portablePythonRunner{service: svc, boundary: f.Boundary, programs: f.Runtime}
	f.Runtime.PortablePython = runner
	return runner
}
