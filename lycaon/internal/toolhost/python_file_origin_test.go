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
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
)

// What a Python program writes may be of all that it has read, wherever it
// puts it, and its moves and removals are those of any other tool.
func TestPythonFilesHaveTheOriginOfWhatTheProgramRead(t *testing.T) {
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: bundledpython.ImageDir(t), ScratchRoot: t.TempDir()})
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
		"read then remove then write": {
			`data = open('page.txt').read(); os.remove('page.txt'); open('copy.txt', 'w').write(data)`,
			map[string]string{"page.txt": "", "copy.txt": pageURL},
		},
		"read then move then write": {
			`data = open('page.txt').read(); os.rename('page.txt', 'moved.txt'); open('copy.txt', 'w').write(data)`,
			map[string]string{"page.txt": "", "moved.txt": pageURL, "copy.txt": pageURL},
		},
		"temporary rename to self": {
			`tmp = os.environ['scratch'] + '/.tmp/same'; open(tmp, 'w').write(open('page.txt').read()); os.rename(tmp, tmp)`,
			map[string]string{"@scratch/.tmp/same": pageURL},
		},
		"exclusive create refused on downloaded file": {
			`exec("try:\n open('page.txt', 'x')\nexcept FileExistsError:\n pass\nopen('out.txt', 'w').write('own')")`,
			map[string]string{"out.txt": ""},
		},
		"append open untouched then read downloaded": {
			`tmp = os.environ['scratch'] + '/.tmp/keep'; open(tmp, 'w').write('own'); open(tmp, 'a').close(); open('page.txt').read()`,
			map[string]string{"@scratch/.tmp/keep": ""},
		},
		"write temp before reading downloaded": {
			`d = os.environ['scratch'] + '/.tmp/'; open(d + 'before', 'w').write('own'); data = open('page.txt').read(); open(d + 'after', 'w').write(data)`,
			map[string]string{"@scratch/.tmp/before": "", "@scratch/.tmp/after": pageURL},
		},
		"write workspace before reading downloaded": {
			`open('before.txt', 'w').write('own'); data = open('page.txt').read(); open('after.txt', 'w').write(data)`,
			map[string]string{"before.txt": "", "after.txt": pageURL},
		},
		"rename temp file and folder while open": {
			`d = os.environ['scratch'] + '/.tmp/'; os.makedirs(d + 'd1', exist_ok=True); f = open(d + 'd1/a', 'w'); os.rename(d + 'd1/a', d + 'd1/b'); os.rename(d + 'd1', d + 'd2'); f.write(open('page.txt').read()); f.close()`,
			map[string]string{"@scratch/.tmp/d2/b": pageURL, "@scratch/.tmp/d1/a": ""},
		},
		"rename then append": {
			`os.rename('page.txt', 'moved.txt'); open('moved.txt', 'a').write('extra')`,
			map[string]string{"page.txt": "", "moved.txt": pageURL},
		},
		"append does not taint another file": {
			`open('page.txt', 'a').write('extra'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": pageURL, "own.txt": ""},
		},
		"rename then append does not taint another file": {
			`os.rename('page.txt', 'moved.txt'); open('moved.txt', 'a').write('extra'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": "", "moved.txt": pageURL, "own.txt": ""},
		},
		"rename then read then write": {
			`os.rename('page.txt', 'moved.txt'); open('copy.txt', 'w').write(open('moved.txt').read())`,
			map[string]string{"page.txt": "", "moved.txt": pageURL, "copy.txt": pageURL},
		},
		"project w+ does not taint another file": {
			`open('page.txt', 'w+').write('own'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": "", "own.txt": ""},
		},
		"project w does not taint another file": {
			`open('page.txt', 'w').write('own'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": "", "own.txt": ""},
		},
		"project r+ taints another file": {
			`open('page.txt', 'r+').write('own'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": pageURL, "own.txt": pageURL},
		},
		"renamed w+ does not taint another file": {
			`os.rename('page.txt', 'moved.txt'); open('moved.txt', 'w+').write('own'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": "", "moved.txt": "", "own.txt": ""},
		},
		"renamed w does not taint another file": {
			`os.rename('page.txt', 'moved.txt'); open('moved.txt', 'w').write('own'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": "", "moved.txt": "", "own.txt": ""},
		},
		"renamed r+ taints another file": {
			`os.rename('page.txt', 'moved.txt'); open('moved.txt', 'r+').write('own'); open('own.txt', 'w').write('mine')`,
			map[string]string{"page.txt": "", "moved.txt": pageURL, "own.txt": pageURL},
		},
	} {
		for _, direct := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " by python", false: " by pytest"}[direct], func(t *testing.T) {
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
					testCode := "import os, shutil\ndef test_step():\n    " + program.code + "\n"
					testutil.FailErr(t, "write the test", os.WriteFile(filepath.Join(f.Dir, "test_step.py"), []byte(testCode), 0o600))
					runOriginCommand(t, f, `export scratch; pytest -q test_step.py`, false)
				}
				assertFileOrigins(t, f, program.want)
			})
		}
	}
	t.Run("piped", func(t *testing.T) {
		f := originFixture(t)
		usePython(f, svc)
		runOriginCommand(t, f, `markdown-it page.txt | cat > new.html; echo own > own.txt`, false)
		assertFileOrigins(t, f, map[string]string{"new.html": pageURL, "own.txt": ""})
	})
	for _, tc := range []struct {
		mode string
		want map[string]string
	}{
		{mode: "w+", want: map[string]string{"@scratch/.tmp/dl": "", "own.txt": ""}},
		{mode: "w", want: map[string]string{"@scratch/.tmp/dl": "", "own.txt": ""}},
		{mode: "r+", want: map[string]string{"@scratch/.tmp/dl": pageURL, "own.txt": pageURL}},
	} {
		for _, direct := range []bool{true, false} {
			t.Run("temporary "+tc.mode+map[bool]string{true: " by python", false: " by pytest"}[direct], func(t *testing.T) {
				f := originFixture(t)
				runner := usePython(f, svc)
				seed := "import os\nopen(os.environ['scratch'] + '/.tmp/dl', 'w').write(open('page.txt').read())\n"
				raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": seed}, runner.Run)
				testutil.FailErr(t, "seed temporary file", err)
				if !strings.Contains(raw, `"exit_code":0`) {
					t.Fatalf("seed Python failed: %s", raw)
				}
				step := "tmp = os.environ['scratch'] + '/.tmp/dl'; open(tmp, '" + tc.mode + "').write('own'); open('own.txt', 'w').write('mine')"
				if direct {
					raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": "import os\n" + step}, runner.Run)
					testutil.FailErr(t, "run Python", err)
					if !strings.Contains(raw, `"exit_code":0`) {
						t.Fatalf("Python failed: %s", raw)
					}
				} else {
					testCode := "import os\ndef test_step():\n    " + step + "\n"
					testutil.FailErr(t, "write the test", os.WriteFile(filepath.Join(f.Dir, "test_step.py"), []byte(testCode), 0o600))
					runOriginCommand(t, f, `export scratch; pytest -q test_step.py`, false)
				}
				assertFileOrigins(t, f, tc.want)
			})
		}
	}
}

func usePython(f *programtest.Fixture, svc *portablepython.Service) *portablePythonRunner {
	runner := &portablePythonRunner{service: svc, boundary: f.Boundary, programs: f.Runtime}
	f.Runtime.PortablePython = runner
	return runner
}
