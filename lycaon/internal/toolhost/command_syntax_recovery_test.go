//go:build darwin || linux

package toolhost

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCommandCreatesAndEditsSwiftView(t *testing.T) {
	fixture, _, _, _ := composedMutationEntry(t)
	view, err := os.ReadFile("testdata/ContentView.swift")
	testutil.FailErr(t, "load Swift view", err)
	for _, step := range []struct{ program, want string }{
		{"cat > ContentView.swift <<'VIEW'\n" + string(view) + "VIEW\n", string(view)},
		{"sed -i 's/import ChessTutor//' ContentView.swift", strings.Replace(string(view), "import ChessTutor", "", 1)},
	} {
		body, err := fixture.Call(t, t.Context(), step.program)
		testutil.FailErr(t, "run Swift mutation", err)
		outcome := settledProgramOutcome(t, fixture, body)
		if outcome.Refusal != nil {
			t.Fatalf("Swift mutation refused: %s", body)
		}
		got, err := os.ReadFile(filepath.Join(fixture.Dir, "ContentView.swift"))
		testutil.FailErr(t, "read Swift mutation", err)
		if string(got) != step.want {
			t.Fatalf("Swift mutation did not publish the requested bytes: %s", body)
		}
	}
}

const (
	soundGo   = "package p\n\nfunc f() {}\n"
	brokenGo  = "package p\n\nfunc f( {\n"
	mendedGo  = "package p\n\nfunc g() {}\n"
	brokenPy  = "def f():\n    pass\n\ndef g(:\n    pass\n"
	notes     = "Things to do (first:\n- call { them }) back\n- write [ a letter\n"
	worsePy   = "def f(:\n    pass\n\ndef g(:\n    pass\n"
	soundJSON = "{\"a\": 1}\n"
)

// syntaxOf runs one call and returns what its result states of the syntax.
func syntaxOf(t *testing.T, f *programtest.Fixture, run func()) map[string]any {
	t.Helper()
	out := &tools.ToolInvocationOut{}
	var call tools.ToolContext
	configure := f.Configure
	defer func() { f.Configure = configure }()
	f.Configure = func(tc *tools.ToolContext) {
		if configure != nil {
			configure(tc)
		}
		tc.Effects.Out = out
		call = *tc
	}
	run()
	call.StateSyntaxFindings(t.Context())
	return out.Facts.FeedbackFor(policycode.SyntaxCheckFindings).Details
}

// ages are the facts that date the faults of a result.
func ages(details map[string]any) []string {
	var out []string
	for _, age := range []string{"syntax_new", "syntax_earlier", "syntax_age_unknown"} {
		if details[age] != nil {
			out = append(out, age)
		}
	}
	return out
}

// Every way to write a file writes it whatever its syntax, and the results say
// the same of it.
func TestEveryWriteLandsAndStatesItsSyntax(t *testing.T) {
	svc := bundledPythonService(t)
	isNew, unknown := []string{"syntax_new"}, []string{"syntax_age_unknown"}
	for name, pair := range map[string]struct {
		file, after string
		before      *string
		want        []string
	}{
		"new and sound":           {"a.go", soundGo, nil, nil},
		"new and broken":          {"a.go", brokenGo, nil, isNew},
		"sound and broken":        {"a.go", brokenGo, new(soundGo), isNew},
		"broken and worse":        {"a.py", worsePy, new(brokenPy), isNew},
		"broken, other lines":     {"a.py", brokenPy + "\n# note\n", new(brokenPy), nil},
		"broken and mended":       {"a.go", mendedGo, new(brokenGo), nil},
		"data file":               {"a.json", "{\"a\": }\n", new(soundJSON), isNew},
		"no language":             {"a.txt", brokenGo, nil, nil},
		"not text":                {"a.bin", "\x00\x01func (", nil, nil},
		"not text before":         {"a.go", brokenGo, new("\x00\x01\xff"), unknown},
		"not text before, sound":  {"a.go", soundGo, new("\x00\x01\xff"), nil},
		"empty file to broken":    {"a.go", brokenGo, new(""), isNew},
		"byte order mark, broken": {"a.go", "\ufeff" + brokenGo, nil, isNew},
	} {
		t.Run(name, func(t *testing.T) {
			for _, entry := range []string{"redirect", "python", "pytest"} {
				f := newComposedProgramFixture(t)
				runner := usePython(f, svc)
				target := filepath.Join(f.Dir, pair.file)
				testutil.FailErr(t, "seed candidate", os.WriteFile(filepath.Join(f.Dir, "candidate"), []byte(pair.after), 0o600))
				if pair.before != nil {
					testutil.FailErr(t, "seed file", os.WriteFile(target, []byte(*pair.before), 0o600))
				}
				step := "open('" + pair.file + "', 'wb').write(open('candidate', 'rb').read())"
				details := syntaxOf(t, f, func() {
					if entry == "python" {
						_, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": step}, runner.Run)
						testutil.FailErr(t, "run Python", err)
						return
					}
					source := "cat candidate > " + pair.file
					if entry == "pytest" {
						testutil.FailErr(t, "seed test", os.WriteFile(filepath.Join(f.Dir, "test_step.py"), []byte("def test_step():\n    "+step+"\n"), 0o600))
						source = "pytest -q test_step.py"
					}
					raw, err := f.Call(t, t.Context(), source)
					testutil.FailErr(t, "run "+entry, err)
					if out := settledProgramOutcome(t, f, raw); out.Refusal != nil || out.Status != 0 {
						t.Fatalf("%s: %+v, refusal %+v", entry, out, out.Refusal)
					}
				})
				if got, err := os.ReadFile(target); err != nil || string(got) != pair.after {
					t.Errorf("%s left %q, %v", entry, got, err)
				}
				if got := ages(details); !slices.Equal(got, pair.want) {
					t.Errorf("%s states %v, want %v: %v", entry, got, pair.want, details)
				}
				if found, _ := details["syntax_found"].([]string); len(pair.want) > 0 && !slices.Equal(found, []string{pair.file}) {
					t.Errorf("%s names %q, want %q", entry, found, pair.file)
				}
			}
		})
	}
}

// The result describes the files as the program left them, under the names they
// have then.
func TestSyntaxIsStatedOfWhatAProgramLeft(t *testing.T) {
	svc := bundledPythonService(t)
	quoted := func(text string) string { return "'''" + text + "'''" }
	for name, program := range map[string]struct {
		code string
		file string
	}{
		"move unchanged":           {"os.rename('broken.go', 'moved.go')", ""},
		"remove":                   {"os.remove('broken.go')", ""},
		"scratch":                  {"open(os.environ['scratch'] + '/new.go', 'w').write(" + quoted(brokenGo) + ")", "@scratch/new.go"},
		"move and mend":            {"os.rename('broken.go', 'moved.go'); open('moved.go', 'w').write(" + quoted(mendedGo) + ")", ""},
		"move and break":           {"os.rename('sound.go', 'moved.go'); open('moved.go', 'w').write(" + quoted(brokenGo) + ")", "moved.go"},
		"move notes and break":     {"os.rename('notes.txt', 'moved.go'); open('moved.go', 'w').write(" + quoted(brokenGo) + ")", "moved.go"},
		"move, other lines change": {"os.rename('worse.py', 'moved.py'); open('moved.py', 'a').write('\\n# note\\n')", ""},
		"moved into place":         {"open('a.go.tmp', 'w').write(" + quoted(brokenGo) + "); os.replace('a.go.tmp', 'sound.go')", "sound.go"},
		"break, then mend":         {"open('sound.go', 'w').write('package'); open('sound.go', 'w').write(" + quoted(mendedGo) + ")", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			runner := usePython(f, svc)
			for file, content := range map[string]string{"sound.go": soundGo, "broken.go": brokenGo, "worse.py": worsePy, "notes.txt": notes} {
				testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(f.Dir, file), []byte(content), 0o600))
			}
			details := syntaxOf(t, f, func() {
				_, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": "import os\n" + program.code}, runner.Run)
				testutil.FailErr(t, "run Python", err)
			})
			found, _ := details["syntax_found"].([]string)
			if program.file == "" && details != nil || program.file != "" && (!slices.Equal(found, []string{program.file}) || !slices.Equal(ages(details), []string{"syntax_new"})) {
				t.Errorf("states %v, want new faults in %q", details, program.file)
			}
		})
	}
}

// Each door through which a command writes a file writes it and states its syntax.
func TestEveryCommandDoorStatesItsSyntax(t *testing.T) {
	const patch = "--- a/a.go\n+++ b/a.go\n@@ -3 +3 @@\n-func f() {}\n+func f( {\n"
	for name, tc := range map[string]struct{ source, file string }{
		"redirect":         {"cat broken.txt > new.go", "new.go"},
		"append":           {"printf 'func g( {\n' >> a.go", "a.go"},
		"tee":              {"cat broken.txt | tee new.go", "new.go"},
		"sed in place":     {"sed -i 's/f()/f(/' a.go", "a.go"},
		"yq in place":      {"yq -i -y . a.json", "a.json"},
		"patch":            {"patch -p1 < change.diff", "a.go"},
		"git apply":        {"git apply change.diff", "a.go"},
		"download":         {"curl -sS %s/broken -o new.go", "new.go"},
		"moved into place": {"cat broken.txt > a.go.tmp && mv a.go.tmp a.go", "a.go"},
		"renamed to code":  {"mv broken.txt new.go", "new.go"},
		"renamed to text":  {"cat broken.txt > new.go && mv new.go new.txt", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _, _ := composedMutationEntry(t)
			if strings.Contains(tc.source, "%s") {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(brokenGo)) }))
				t.Cleanup(server.Close)
				tc.source = fmt.Sprintf(tc.source, server.URL)
				f = newLoopbackDownloadFixture(t)
			}
			for file, text := range map[string]string{"a.go": soundGo, "a.json": soundJSON, "broken.txt": brokenGo, "change.diff": patch} {
				testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(f.Dir, file), []byte(text), 0o600))
			}
			details := syntaxOf(t, f, func() {
				raw, err := f.Call(t, t.Context(), tc.source)
				testutil.FailErr(t, "run", err)
				if out := settledProgramOutcome(t, f, raw); out.Refusal != nil || out.Status != 0 {
					t.Fatalf("outcome %+v, refusal %+v", out, out.Refusal)
				}
			})
			found, _ := details["syntax_found"].([]string)
			if tc.file == "" && details != nil || tc.file != "" && (!slices.Equal(found, []string{tc.file}) || !slices.Equal(ages(details), []string{"syntax_new"})) {
				t.Errorf("states %v, want new faults in %q", details, tc.file)
			}
		})
	}
}

// Steps of one command are one change: the result states what stands at its end.
func TestCommandStatesSyntaxOncePerCall(t *testing.T) {
	for name, tc := range map[string]struct {
		source string
		want   []string
	}{
		"edit breaks":         {"sed -i 's/f()/f(/' a.go", []string{"a.go"}},
		"edit breaks, mended": {"sed -i 's/f()/f(/' a.go; sed -i 's/f(/f()/' a.go", nil},
		"broken, moved":       {"printf 'package p\nfunc (' > b.go; mv b.go c.go", []string{"c.go"}},
		"broken, removed":     {"printf 'package p\nfunc (' > b.go; rm b.go", nil},
		"several files":       {"printf 'package p\nfunc (' > b.go; printf 'def f(:' > c.py; printf 'x (' > d.txt", []string{"b.go", "c.py"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(f.Dir, "a.go"), []byte(soundGo), 0o600))
			details := syntaxOf(t, f, func() {
				raw, err := f.Call(t, t.Context(), tc.source)
				testutil.FailErr(t, "run", err)
				if out := settledProgramOutcome(t, f, raw); out.Refusal != nil || out.Status != 0 {
					t.Fatalf("outcome %+v, refusal %+v", out, out.Refusal)
				}
			})
			if found, _ := details["syntax_found"].([]string); !slices.Equal(found, tc.want) {
				t.Errorf("names %q, want %q: %v", found, tc.want, details)
			}
		})
	}
}
