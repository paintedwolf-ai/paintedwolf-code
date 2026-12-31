//go:build darwin || linux

package toolhost

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPortableSyntaxOverrideDoesNotEscapeItsOperation(t *testing.T) {
	fixture, _, _, _ := composedMutationEntry(t)
	body, err := fixture.Call(t, t.Context(), `printf 'package p\nfunc (' | tee --syntax-override-reason 'intentional intermediate source' accepted.go; printf 'package p\nfunc (' > rejected.go`)
	testutil.FailErr(t, "run portable mutation recovery", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(body), &outcome))
	if outcome.Refusal == nil || outcome.Refusal.Code != "MUTATION_BROKE_PARSE" || outcome.CompletedEffects != 1 || outcome.UncertainEffects != 0 {
		t.Fatalf("program lost operation scoping or completed effects: %+v", outcome)
	}
	accepted, err := os.ReadFile(filepath.Join(fixture.Dir, "accepted.go"))
	if err != nil || string(accepted) != "package p\nfunc (" {
		t.Fatalf("approved syntax bytes = %q, %v", accepted, err)
	}
	if _, err := os.Stat(filepath.Join(fixture.Dir, "rejected.go")); !os.IsNotExist(err) {
		t.Fatalf("override leaked into redirect: %v", err)
	}
}

func TestCommandCreatesAndEditsSwiftView(t *testing.T) {
	fixture, _, _, _ := composedMutationEntry(t)
	view, err := os.ReadFile("testdata/ContentView.swift")
	testutil.FailErr(t, "load Swift view", err)
	for _, step := range []struct{ program, want string }{
		{"cat > ContentView.swift <<'VIEW'\n" + string(view) + "VIEW\n", string(view)},
		{"edit --path ContentView.swift --old-string 'import ChessTutor' --new-string ''", strings.Replace(string(view), "import ChessTutor", "", 1)},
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
	soundPy   = "def f():\n    pass\n\ndef g():\n    pass\n"
	brokenPy  = "def f():\n    pass\n\ndef g(:\n    pass\n"
	notes     = "Things to do (first:\n- call { them }) back\n- write [ a letter\n"
	worsePy   = "def f(:\n    pass\n\ndef g(:\n    pass\n"
	soundJSON = "{\"a\": 1}\n"
)

// A program's source file passes the check that a redirect to the same file
// passes, with the same answer, at both Python entries. A refused program
// leaves every file as it was.
func TestAPythonProgramsSourceFilesPassTheCheckOfOtherWrites(t *testing.T) {
	svc := bundledPythonService(t)
	for name, pair := range map[string]struct {
		file, after string
		before      *string
		refused     bool
	}{
		"new and sound":           {"a.go", soundGo, nil, false},
		"new and broken":          {"a.go", brokenGo, nil, true},
		"sound and broken":        {"a.go", brokenGo, new(soundGo), true},
		"broken and worse":        {"a.py", worsePy, new(brokenPy), true},
		"broken and unchanged":    {"a.py", brokenPy + "\n# note\n", new(brokenPy), true},
		"broken and less so":      {"a.py", brokenPy, new(worsePy), false},
		"broken and mended":       {"a.go", mendedGo, new(brokenGo), false},
		"other language":          {"a.py", brokenPy, new("x = 1\n"), true},
		"data file":               {"a.json", "{\"a\": }\n", new(soundJSON), true},
		"no language":             {"a.txt", brokenGo, nil, false},
		"not text before":         {"a.go", brokenGo, new("\x00\x01\xff"), true},
		"not text before, sound":  {"a.go", soundGo, new("\x00\x01\xff"), false},
		"empty file to broken":    {"a.go", brokenGo, new(""), true},
		"byte order mark, broken": {"a.go", "\ufeff" + brokenGo, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			code := map[string]string{}
			for _, entry := range []string{"redirect", "python", "pytest"} {
				f := newComposedProgramFixture(t)
				runner := usePython(f, svc)
				var stop *toolrejection.ToolReject
				f.Configure = func(tc *tools.ToolContext) {
					tc.Effects.ReportTerminalStop = func(reject *toolrejection.ToolReject) { stop = reject }
				}
				target := filepath.Join(f.Dir, pair.file)
				testutil.FailErr(t, "seed candidate", os.WriteFile(filepath.Join(f.Dir, "candidate"), []byte(pair.after), 0o600))
				if pair.before != nil {
					testutil.FailErr(t, "seed file", os.WriteFile(target, []byte(*pair.before), 0o600))
				}
				step := "open('beside.txt', 'w').write('kept'); open('" + pair.file + "', 'wb').write(open('candidate', 'rb').read())"
				if entry == "python" {
					_, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": step}, runner.Run)
					testutil.FailErr(t, "run Python", err)
					if stop != nil {
						code[entry] = stop.Code.String()
						if stop.Data["program_completed_effects"] != int64(0) || stop.Data["program_uncertain_effects"] != int64(0) || stop.Data["path"] != pair.file || stop.Data["mutation_new_path"] != (pair.before == nil) {
							t.Errorf("refusal data = %v", stop.Data)
						}
					}
				} else {
					source := "cat candidate > " + pair.file
					if entry == "pytest" {
						testutil.FailErr(t, "seed test", os.WriteFile(filepath.Join(f.Dir, "test_step.py"), []byte("def test_step():\n    "+step+"\n"), 0o600))
						source = "pytest -q test_step.py"
					}
					raw, err := f.Call(t, t.Context(), source)
					testutil.FailErr(t, "run "+entry, err)
					out := settledProgramOutcome(t, f, raw)
					if out.Refusal != nil {
						code[entry] = out.Refusal.Code
						if out.CompletedEffects != 0 || out.UncertainEffects != 0 {
							t.Errorf("%s: a refused program changed %d files, %d unknown", entry, out.CompletedEffects, out.UncertainEffects)
						}
					} else if out.Status != 0 {
						t.Fatalf("%s: status %d, stderr %q", entry, out.Status, out.Stderr)
					}
				}
				if (code[entry] != "") != pair.refused {
					t.Errorf("%s refused = %q, want refused %t", entry, code[entry], pair.refused)
				}
				got, err := os.ReadFile(target)
				switch {
				case !pair.refused:
					if err != nil || string(got) != pair.after {
						t.Errorf("%s left %q, %v", entry, got, err)
					}
				case pair.before == nil:
					if !os.IsNotExist(err) {
						t.Errorf("%s created a refused file: %q, %v", entry, got, err)
					}
				default:
					if err != nil || string(got) != *pair.before {
						t.Errorf("%s changed a refused file: %q, %v", entry, got, err)
					}
				}
				if _, err := os.Stat(filepath.Join(f.Dir, "beside.txt")); entry != "redirect" && os.IsNotExist(err) != pair.refused {
					t.Errorf("%s: the program's other file, %v, want refused %t", entry, err, pair.refused)
				}
			}
			if code["python"] != code["redirect"] || code["pytest"] != code["redirect"] {
				t.Errorf("different answers for the same file: %v", code)
			}
		})
	}
}

// Only new content is checked: moving or removing a file, and working files of
// the chat, stay as they were. A changed and moved file is compared with what
// it was at its old place.
func TestThePythonWriteCheckIsOnlyForNewContentOfTheProject(t *testing.T) {
	svc := bundledPythonService(t)
	for name, program := range map[string]struct {
		code    string
		refused bool
		want    map[string]string
	}{
		"move unchanged":            {`os.rename('broken.go', 'moved.go')`, false, map[string]string{"moved.go": brokenGo, "broken.go": ""}},
		"remove":                    {`os.remove('broken.go')`, false, map[string]string{"broken.go": ""}},
		"scratch":                   {`open(os.environ['scratch'] + '/new.go', 'w').write(` + "'''" + brokenGo + "'''" + `)`, false, map[string]string{"@scratch/new.go": brokenGo}},
		"move and mend":             {`os.rename('broken.go', 'moved.go'); open('moved.go', 'w').write(` + "'''" + mendedGo + "'''" + `)`, false, map[string]string{"moved.go": mendedGo, "broken.go": ""}},
		"move and mend in part":     {`os.rename('worse.py', 'moved.py'); open('moved.py', 'w').write(` + "'''" + brokenPy + "'''" + `)`, false, map[string]string{"moved.py": brokenPy, "worse.py": ""}},
		"move and break":            {`os.rename('sound.go', 'moved.go'); open('moved.go', 'w').write(` + "'''" + brokenGo + "'''" + `)`, true, map[string]string{"moved.go": "", "sound.go": soundGo}},
		"move notes and break":      {`os.rename('notes.txt', 'moved.go'); open('moved.go', 'w').write(` + "'''" + brokenGo + "'''" + `)`, true, map[string]string{"moved.go": "", "notes.txt": notes}},
		"move Python and break":     {`os.rename('worse.py', 'moved.go'); open('moved.go', 'w').write(` + "'''" + brokenGo + "'''" + `)`, true, map[string]string{"moved.go": "", "worse.py": worsePy}},
		"move notes to sound Go":    {`os.rename('notes.txt', 'moved.go'); open('moved.go', 'w').write(` + "'''" + soundGo + "'''" + `)`, false, map[string]string{"moved.go": soundGo, "notes.txt": ""}},
		"break, then mend":          {`open('sound.go', 'w').write('package'); open('sound.go', 'w').write(` + "'''" + mendedGo + "'''" + `)`, false, map[string]string{"sound.go": mendedGo}},
		"break, then fail":          {`open('sound.go', 'w').write('package'); raise SystemExit(3)`, false, map[string]string{"sound.go": soundGo}},
		"break after another place": {`open('mended.go', 'w').write(` + "'''" + mendedGo + "'''" + `); open('sound.go', 'w').write('package')`, true, map[string]string{"sound.go": soundGo, "mended.go": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			runner := usePython(f, svc)
			var stop *toolrejection.ToolReject
			f.Configure = func(tc *tools.ToolContext) {
				tc.Effects.ReportTerminalStop = func(reject *toolrejection.ToolReject) { stop = reject }
			}
			for file, content := range map[string]string{"sound.go": soundGo, "broken.go": brokenGo, "worse.py": worsePy, "notes.txt": notes} {
				testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(f.Dir, file), []byte(content), 0o600))
			}
			_, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": "import os\n" + program.code}, runner.Run)
			testutil.FailErr(t, "run Python", err)
			if (stop != nil) != program.refused {
				t.Errorf("stop = %v, want refused %t", stop, program.refused)
			}
			for file, want := range program.want {
				at := filepath.Join(f.Dir, file)
				if rel, ok := strings.CutPrefix(file, "@scratch/"); ok {
					at = filepath.Join(f.ScratchDir, rel)
				}
				got, err := os.ReadFile(at)
				if want == "" && !os.IsNotExist(err) || want != "" && (err != nil || string(got) != want) {
					t.Errorf("%s = %q, %v, want %q", file, got, err, want)
				}
			}
		})
	}
}

// A file open in the editor is compared with its unsaved text, which is what
// the program read, and not with the older file on disk.
func TestThePythonWriteCheckComparesAnOpenFileWithItsUnsavedText(t *testing.T) {
	for name, texts := range map[string]struct {
		disk, draft string
		refused     bool
	}{
		"draft sound, disk broken": {worsePy, soundPy, true},
		"draft broken, disk sound": {soundPy, worsePy, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "a.py"), []byte(texts.disk), 0o600))
			docs := newPythonEditorDocsStub()
			docs.docs["r1/a.py"] = &tools.EditorDocumentText{ID: "doc", RootID: "r1", Path: "a.py", Revision: 3, Text: texts.draft, Dirty: true}
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{ProjectID: "project", SessionID: "session", ToolCallID: "call"},
				Source: tools.InvocationSource{
					SourceWorkspaceKind: api.SourceWorkspaceKindProject, ActiveRootID: "r1",
					Roots: []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}}, EditorDocuments: docs,
				},
			}
			roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
			review := reviewPythonFiles(tc, native.NewPythonMutationDoor(tc, roots), newEditorDocumentsBridge(t.Context(), tc, roots), newPythonProtectedPaths(tc))
			_, err := review(t.Context(), []pythondocuments.StagedFileMutation{{
				Operation:    pythonruntime.WorkspaceWrite,
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "a.py"},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DocumentID: "doc", Version: 3, UnsavedDraft: true},
				Data:         []byte(brokenPy),
			}})
			var refused *toolrejection.ChangeRefused
			if errors.As(err, &refused) != texts.refused || err != nil && !texts.refused {
				t.Fatalf("review = %v, want refused %t", err, texts.refused)
			}
		})
	}
}
