package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

const diskReader = `external -- python3 -c 'import sys; sys.stdout.buffer.write(open(sys.argv[1],"rb").read())'`

// diskReaders reads every path in one process, separated by '|' on stdout.
// Four sequential readers outlast the program's inline wait under CI load,
// which turns the call into a running receipt that carries no stdout.
const diskReaders = `external -- python3 -c 'import sys; sys.stdout.buffer.write(b"|".join(open(p,"rb").read() for p in sys.argv[1:]))'`

// %[1]s addresses the file from the program's working directory.
var launchShapes = []struct {
	name, source string
	dir          string
	// Detached jobs report output separately from the program.
	detached bool
}{
	{name: "alone", source: diskReader + " %[1]s"},
	{name: "after a native read", source: "cat %[1]s > /dev/null; " + diskReader + " %[1]s"},
	{name: "pipeline stage", source: "cat clean.txt | " + stdinThenDiskReader + " %[1]s"},
	{name: "subshell", source: "(" + diskReader + " %[1]s)"},
	{name: "background job", source: diskReader + " %[1]s & wait", detached: true},
	{name: "second launch", source: "external -- python3 -c 'pass'; " + diskReader + " %[1]s"},
	{name: "from a subdirectory", source: "cd nested && " + diskReader + " %[1]s", dir: "nested"},
}

const stdinThenDiskReader = `external -- python3 -c 'import sys; sys.stdin.buffer.read(); sys.stdout.buffer.write(open(sys.argv[1],"rb").read())'`

var launchPlacements = []struct {
	path, eol string
}{
	{path: "a.txt", eol: "lf"},
	{path: "nested/b.txt", eol: "lf"},
	{path: "nested/deep/c.txt", eol: "crlf"},
	{path: "sibling/d.txt", eol: "lf"},
}

func typeHumanDraftEOL(t *testing.T, service *editordoc.Service, p *project.Project, path, content, eol string) *editordoc.Document {
	t.Helper()
	doc, err := service.Open(t.Context(), p, path, "r1", "", "window", nil)
	testutil.FailErr(t, "open "+path, err)
	typed, err := service.ReplaceSnapshot(t.Context(), doc.ID, p.ID, editordoc.SnapshotReplacement{DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision}, Content: content, EOL: eol})
	testutil.FailErr(t, "type "+path, err)
	return typed
}

func writeTreeFile(t *testing.T, f *programtest.Fixture, path, content string) {
	t.Helper()
	abs := filepath.Join(f.Dir, filepath.FromSlash(path))
	testutil.FailErr(t, "make directory for "+path, os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write "+path, os.WriteFile(abs, []byte(content), 0o644))
}

func readTreeFile(t *testing.T, f *programtest.Fixture, path string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.Dir, filepath.FromSlash(path)))
	testutil.FailErr(t, "read "+path, err)
	return string(raw)
}

func TestProgramLaunchReadsTheBytesNativeReadsServe(t *testing.T) {
	for _, shape := range launchShapes {
		for _, read := range launchPlacements {
			t.Run(shape.name+"/"+read.path, func(t *testing.T) {
				f, service, p := documentProgram(t)
				documents := map[string]*editordoc.Document{}
				for _, placed := range launchPlacements {
					saved, typed := "saved\n", "typed in "+placed.path+"\nsecond line\n"
					if placed.eol == "crlf" {
						saved = "saved\r\n"
					}
					writeTreeFile(t, f, placed.path, saved)
					documents[placed.path] = typeHumanDraftEOL(t, service, p, placed.path, typed, placed.eol)
				}
				writeTreeFile(t, f, "clean.txt", "")
				native := callDocumentProgram(t, f, "cat "+read.path)
				if native.Status != 0 || native.Stderr != "" {
					t.Fatalf("native read=%+v", native)
				}
				for path, doc := range documents {
					if live, err := service.CurrentSnapshot(t.Context(), p.ID, doc.ID); err != nil || !live.Dirty {
						t.Fatalf("a native read saved %s: %+v, %v", path, live, err)
					}
				}

				addressed, err := filepath.Rel(shape.dir, read.path)
				testutil.FailErr(t, "address from the program directory", err)
				launched := callDocumentProgram(t, f, fmt.Sprintf(shape.source, filepath.ToSlash(addressed)))
				if launched.Status != 0 || launched.Stderr != "" || launched.StopCode != "" {
					t.Fatalf("launch=%+v", launched)
				}
				if !shape.detached && launched.Stdout != native.Stdout {
					t.Fatalf("the process read %q, the native read served %q", launched.Stdout, native.Stdout)
				}
				if !reflect.DeepEqual(launched.LaunchDrafts, toolcontract.LaunchDrafts{}) {
					t.Fatalf("unsaved after a clean launch: %+v", launched.LaunchDrafts)
				}
				for path, doc := range documents {
					live, err := service.CurrentSnapshot(t.Context(), p.ID, doc.ID)
					testutil.FailErr(t, "document after launch", err)
					want := doc.Draft
					if doc.EOL == "crlf" {
						want = strings.ReplaceAll(want, "\n", "\r\n")
					}
					if live.Dirty || live.Draft != doc.Draft || readTreeFile(t, f, path) != want {
						t.Fatalf("%s after launch: dirty=%v disk=%q want=%q", path, live.Dirty, readTreeFile(t, f, path), want)
					}
				}
			})
		}
	}
}

func TestProgramLaunchPublishesEveryRootWithItsDocumentEncoding(t *testing.T) {
	for _, tool := range []string{"command", "verify"} {
		t.Run(tool, func(t *testing.T) {
			f, service, p := documentProgram(t)
			attached := t.TempDir()
			testdbseed.InsertProjectRootWithID(t, f.Database, p.ID, "r2", attached)
			p.Roots = append(p.Roots, project.Root{ID: "r2", ProjectID: p.ID, Path: attached, Label: "attached"})
			f.Configure = func(tc *tools.ToolContext) {
				tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "r2", Label: "attached", Path: attached})
			}
			testutil.FailErr(t, "create launch directory", os.Mkdir(filepath.Join(f.Dir, "nested"), 0o755))

			primary := typeEncodedLaunchDraft(t, service, p, p.Roots[0], textfile.UTF16LEBOM, "", "Primary 😀\n")
			secondary := typeEncodedLaunchDraft(t, service, p, p.Roots[1], textfile.UTF16BE, textfile.UTF16BE, "Attached é\n")
			secondaryPath := filepath.Join(attached, "draft.txt")
			quotedPath := "'" + strings.ReplaceAll(secondaryPath, "'", `'\''`) + "'"
			source := `cd nested && external -- python3 -c 'import pathlib,sys; print(*(pathlib.Path(p).read_bytes().hex() for p in sys.argv[1:]))' ../draft.txt ` + quotedPath

			var result command.ProgramOutcome
			if tool == "verify" {
				raw, err := f.Invoke(t, t.Context(), tool, map[string]any{"command": source}, (&native.VerifyTool{Programs: f.Runtime}).Run)
				testutil.FailErr(t, "verify launch", err)
				testutil.FailErr(t, "decode verify result", json.Unmarshal([]byte(raw), &result))
			} else {
				result = callDocumentProgram(t, f, source)
			}

			primaryBytes := assertEncodedLaunchDraftSaved(t, service, p, p.Roots[0], primary)
			secondaryBytes := assertEncodedLaunchDraftSaved(t, service, p, p.Roots[1], secondary)
			want := fmt.Sprintf("%x %x\n", primaryBytes, secondaryBytes)
			if result.Status != 0 || result.StopCode != "" || result.Stdout != want || len(result.UnsavedDocuments) != 0 {
				t.Fatalf("launch read = %+v, want %q", result, want)
			}
		})
	}
}

func typeEncodedLaunchDraft(t *testing.T, service *editordoc.Service, p *project.Project, root project.Root, encoding, decodeAs, draft string) *editordoc.Document {
	t.Helper()
	disk := testutil.EncodeTextFixture(t, "saved\n", encoding)
	testutil.FailErr(t, "write "+root.ID, os.WriteFile(filepath.Join(root.Path, "draft.txt"), disk, 0o644))
	doc, err := service.Open(t.Context(), p, "draft.txt", root.ID, decodeAs, "window", nil)
	testutil.FailErr(t, "open "+root.ID, err)
	typed, err := service.ReplaceSnapshot(t.Context(), doc.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
		Content:         draft, EOL: "lf",
	})
	testutil.FailErr(t, "type "+root.ID, err)
	if typed.Encoding != encoding || !typed.Dirty {
		t.Fatalf("%s draft encoding=%q dirty=%v", root.ID, typed.Encoding, typed.Dirty)
	}
	return typed
}

func assertEncodedLaunchDraftSaved(t *testing.T, service *editordoc.Service, p *project.Project, root project.Root, draft *editordoc.Document) []byte {
	t.Helper()
	live, err := service.CurrentSnapshot(t.Context(), p.ID, draft.ID)
	testutil.FailErr(t, "read live document "+root.ID, err)
	disk, err := os.ReadFile(filepath.Join(root.Path, "draft.txt"))
	testutil.FailErr(t, "read disk at "+root.ID, err)
	want := testutil.EncodeTextFixture(t, draft.Draft, draft.Encoding)
	if live.Dirty || live.Draft != draft.Draft || live.Encoding != draft.Encoding || !bytes.Equal(disk, want) {
		t.Fatalf("%s document after launch: dirty=%v text=%q encoding=%q disk=%x want=%x", root.ID, live.Dirty, live.Draft, live.Encoding, disk, want)
	}
	return disk
}

var refusedLaunches = []struct {
	name, source string
	arrange      func(t *testing.T, f *programtest.Fixture)
	stopCode     string
	status       int
}{
	{name: "native reads only", source: "cat a.txt; cat < a.txt"},
	{name: "program not installed", source: "painted-wolf-no-such-program a.txt", status: 127},
	{name: "external execution not allowed", source: diskReader + " a.txt", stopCode: "COMMAND_EFFECT_NOT_ALLOWED", arrange: func(t *testing.T, f *programtest.Fixture) {
		effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
		testutil.FailErr(t, "restricted effects", err)
		f.Runtime.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
			return []sandbox.ToolProfile{{ID: "fixture", CommandEffects: effects}}
		})
	}},
}

func TestProgramWithoutALaunchSavesNoDraft(t *testing.T) {
	for _, c := range refusedLaunches {
		t.Run(c.name, func(t *testing.T) {
			f, service, p := documentProgram(t)
			documents := map[string]*editordoc.Document{}
			for _, placed := range launchPlacements {
				writeTreeFile(t, f, placed.path, "saved\n")
				documents[placed.path] = typeHumanDraftEOL(t, service, p, placed.path, "typed\n", "lf")
			}
			if c.arrange != nil {
				c.arrange(t, f)
			}
			result := callDocumentProgram(t, f, c.source)
			if result.StopCode != c.stopCode || result.Status != c.status && c.stopCode == "" {
				t.Fatalf("result=%+v", result)
			}
			if !reflect.DeepEqual(result.LaunchDrafts, toolcontract.LaunchDrafts{}) {
				t.Fatalf("a program that launched nothing reports unsaved drafts: %+v", result.LaunchDrafts)
			}
			for path, doc := range documents {
				live, err := service.CurrentSnapshot(t.Context(), p.ID, doc.ID)
				testutil.FailErr(t, "document after program", err)
				if !live.Dirty || live.Draft != "typed\n" || readTreeFile(t, f, path) != "saved\n" {
					t.Fatalf("%s was saved without a launch: dirty=%v disk=%q", path, live.Dirty, readTreeFile(t, f, path))
				}
			}
		})
	}
}

// arrange returns the bytes the process should read from disk.
var unsavableDrafts = []struct {
	dir, cause string
	arrange    func(t *testing.T, f *programtest.Fixture, service *editordoc.Service, p *project.Project, path string) string
}{
	{dir: "outside", cause: toolcontract.UnsavedChangedOutside, arrange: func(t *testing.T, f *programtest.Fixture, service *editordoc.Service, p *project.Project, path string) string {
		typeHumanDraft(t, service, p, path, "typed before an outside write\n")
		writeTreeFile(t, f, path, "written outside\n")
		return "written outside\n"
	}},
	{dir: "held", cause: toolcontract.UnsavedNotWritten, arrange: func(t *testing.T, f *programtest.Fixture, service *editordoc.Service, p *project.Project, path string) string {
		typeHumanDraft(t, service, p, path, "typed in a held directory\n")
		dir := filepath.Join(f.Dir, filepath.Dir(path))
		testutil.FailErr(t, "hold directory", os.Chmod(dir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		return "saved\n"
	}},
	{dir: "review", cause: toolcontract.UnsavedAgentEditHeld, arrange: func(t *testing.T, f *programtest.Fixture, service *editordoc.Service, p *project.Project, path string) string {
		doc, err := service.Open(t.Context(), p, path, "r1", "", "window", nil)
		testutil.FailErr(t, "open "+path, err)
		dir := filepath.Join(f.Dir, filepath.Dir(path))
		testutil.FailErr(t, "hold publication", os.Chmod(dir, 0o555))
		applied, err := service.ApplyAgentEdit(t.Context(), editordoc.AgentEdit{ProjectID: p.ID, DocumentID: doc.ID, ExpectedRevision: doc.Revision, Content: "another chat's edit\n", OperationID: uuid.NewString(), SessionID: "another-chat", ToolCallID: "other-edit", ToolName: "edit"})
		testutil.FailErr(t, "accept held edit", err)
		testutil.FailErr(t, "release directory", os.Chmod(dir, 0o755))
		if applied.Saved || applied.HeldVersionID == "" {
			t.Fatalf("edit was not held: %+v", applied)
		}
		return "saved\n"
	}},
}

func TestProgramLaunchNamesEveryDraftItCannotSave(t *testing.T) {
	f, service, p := documentProgram(t)
	writeTreeFile(t, f, "ok/f.txt", "saved\n")
	saveable := typeHumanDraft(t, service, p, "ok/f.txt", "typed and saveable\n")
	reads := map[string]string{"ok/f.txt": "typed and saveable\n"}
	var want []toolcontract.UnsavedDocument
	paths := []string{"ok/f.txt"}
	for _, c := range unsavableDrafts {
		path := c.dir + "/f.txt"
		writeTreeFile(t, f, path, "saved\n")
		reads[path] = c.arrange(t, f, service, p, path)
		want = append(want, toolcontract.UnsavedDocument{Path: path, Cause: c.cause})
		paths = append(paths, path)
	}
	source := diskReaders + " " + strings.Join(paths, " ")
	result := callDocumentProgram(t, f, source)
	if result.Status != 0 || result.StopCode != "" {
		t.Fatalf("a draft that cannot be saved stopped the launch: %+v", result)
	}
	parts := strings.Split(result.Stdout, "|")
	if len(parts) != len(unsavableDrafts)+1 || parts[0] != reads["ok/f.txt"] {
		t.Fatalf("stdout=%q", result.Stdout)
	}
	for i, c := range unsavableDrafts {
		if path := c.dir + "/f.txt"; parts[i+1] != reads[path] || readTreeFile(t, f, path) != reads[path] {
			t.Errorf("%s: the process read %q and disk holds %q, want the earlier bytes %q", c.cause, parts[i+1], readTreeFile(t, f, path), reads[path])
		}
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Path < want[j].Path })
	if !reflect.DeepEqual(result.UnsavedDocuments, want) || result.OmittedUnsavedDocuments != 0 {
		t.Fatalf("unsaved = %+v omitted=%d, want %+v", result.UnsavedDocuments, result.OmittedUnsavedDocuments, want)
	}
	if live, err := service.CurrentSnapshot(t.Context(), p.ID, saveable.ID); err != nil || live.Dirty {
		t.Fatalf("the saveable draft: %+v, %v", live, err)
	}
}

func TestProgramLaunchBoundsTheUnsavedDraftsItNames(t *testing.T) {
	f, service, p := documentProgram(t)
	total := toolcontract.MaxUnsavedDocuments + 5
	for i := range total {
		path := fmt.Sprintf("many/f%02d.txt", i)
		writeTreeFile(t, f, path, "saved\n")
		typeHumanDraft(t, service, p, path, "typed\n")
		writeTreeFile(t, f, path, "written outside\n")
	}
	result := callDocumentProgram(t, f, "external -- python3 -c 'pass'")
	if result.Status != 0 || len(result.UnsavedDocuments) != toolcontract.MaxUnsavedDocuments || result.OmittedUnsavedDocuments != 5 {
		t.Fatalf("named %d, omitted %d of %d: %+v", len(result.UnsavedDocuments), result.OmittedUnsavedDocuments, total, result)
	}
	for i, document := range result.UnsavedDocuments {
		if want := fmt.Sprintf("many/f%02d.txt", i); document.Path != want || document.Cause != toolcontract.UnsavedChangedOutside {
			t.Fatalf("unsaved[%d] = %+v, want %s", i, document, want)
		}
	}
}

func TestProgramLaunchLeavesADraftItsOwnStageIsReading(t *testing.T) {
	// Repeat to exercise both orders of the native read and process launch.
	for round := range 12 {
		t.Run(fmt.Sprint(round), programLaunchLeavesADraftItsOwnStageIsReading)
	}
}

func programLaunchLeavesADraftItsOwnStageIsReading(t *testing.T) {
	f, service, p := documentProgram(t)
	writeTreeFile(t, f, "piped.txt", "saved\n")
	writeTreeFile(t, f, "other.txt", "saved\n")
	piped := typeHumanDraft(t, service, p, "piped.txt", "typed and piped\n")
	other := typeHumanDraft(t, service, p, "other.txt", "typed elsewhere\n")
	consume := `external -- python3 -c 'import sys; sys.stdout.buffer.write(sys.stdin.buffer.read())'`
	result := callDocumentProgram(t, f, "cat piped.txt | "+consume)
	if result.Status != 0 || result.StopCode != "" || result.Stdout != "typed and piped\n" || !reflect.DeepEqual(result.LaunchDrafts, toolcontract.LaunchDrafts{}) {
		page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, result.ProgramID, "", 100)
		testutil.FailErr(t, "program receipts", err)
		t.Fatalf("pipeline over a draft: status=%d stop=%q stdout=%q stderr=%q unsaved=%+v executions=%+v", result.Status, result.StopCode, result.Stdout, result.Stderr, result.LaunchDrafts, page.Executions)
	}
	if live, err := service.CurrentSnapshot(t.Context(), p.ID, other.ID); err != nil || live.Dirty || readTreeFile(t, f, "other.txt") != "typed elsewhere\n" {
		t.Fatalf("the launch did not save the other draft: %+v, %v", live, err)
	}
	// A launch that comes before the native read may save this draft.
	if live, err := service.CurrentSnapshot(t.Context(), p.ID, piped.ID); err != nil || live.Draft != "typed and piped\n" {
		t.Fatalf("the piped draft changed: %+v, %v", live, err)
	}
	later := callDocumentProgram(t, f, diskReader+" piped.txt")
	if later.Status != 0 || later.Stdout != "typed and piped\n" || readTreeFile(t, f, "piped.txt") != "typed and piped\n" {
		t.Fatalf("the next launch did not save the piped draft: %+v", later)
	}
}

// The draft is larger than the process pipe that takes the rest of the stage's
// input, so the native read cannot end before the process launches and reads.
func TestProgramLaunchKeepsTheDraftANativeReadStillHolds(t *testing.T) {
	f, service, p := documentProgram(t)
	writeTreeFile(t, f, "piped.txt", "saved\n")
	writeTreeFile(t, f, "other.txt", "saved\n")
	text := "first\n" + strings.Repeat("held line\n", 25<<10)
	piped := typeHumanDraft(t, service, p, "piped.txt", text)
	other := typeHumanDraft(t, service, p, "other.txt", "typed elsewhere\n")
	consume := `external -- python3 -c 'import sys; print(len(sys.stdin.buffer.read()))'`
	result := callDocumentProgram(t, f, "cat piped.txt | { IFS= read -r line; "+consume+"; }")
	if result.Status != 0 || result.StopCode != "" || result.Stdout != fmt.Sprintln(len(text)-len("first\n")) || !reflect.DeepEqual(result.LaunchDrafts, toolcontract.LaunchDrafts{}) {
		t.Fatalf("launch during a native read: %+v", result)
	}
	if live, err := service.CurrentSnapshot(t.Context(), p.ID, piped.ID); err != nil || !live.Dirty || live.Revision != piped.Revision || readTreeFile(t, f, "piped.txt") != "saved\n" {
		t.Fatalf("the launch published the held draft: err=%v disk holds %d bytes", err, len(readTreeFile(t, f, "piped.txt")))
	}
	if live, err := service.CurrentSnapshot(t.Context(), p.ID, other.ID); err != nil || live.Dirty || readTreeFile(t, f, "other.txt") != "typed elsewhere\n" {
		t.Fatalf("the launch did not save the other draft: %+v, %v", live, err)
	}
	later := callDocumentProgram(t, f, "external -- python3 -c 'pass'")
	if later.Status != 0 || readTreeFile(t, f, "piped.txt") != text {
		t.Fatalf("the next launch did not save the draft: %+v", later)
	}
}

func TestProgramLaunchLeavesARedirectDestinationToItsWrite(t *testing.T) {
	for _, c := range []struct{ name, source, want string }{
		{"append", `external -- python3 -c 'print("process line")' >> a.txt`, "human unsaved\nprocess line\n"},
		{"replace", `external -- python3 -c 'print("process line")' > a.txt`, "process line\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, service, p := documentProgram(t)
			writeTreeFile(t, f, "a.txt", "saved\n")
			writeTreeFile(t, f, "b.txt", "saved\n")
			doc := typeHumanDraft(t, service, p, "a.txt", "human unsaved\n")
			other := typeHumanDraft(t, service, p, "b.txt", "typed elsewhere\n")
			result := callDocumentProgram(t, f, c.source)
			if result.Status != 0 || result.StopCode != "" || !reflect.DeepEqual(result.LaunchDrafts, toolcontract.LaunchDrafts{}) {
				t.Fatalf("redirect=%+v", result)
			}
			if live, err := service.CurrentSnapshot(t.Context(), p.ID, doc.ID); err != nil || live.Dirty || live.Draft != c.want || readTreeFile(t, f, "a.txt") != c.want {
				t.Fatalf("destination: %+v, %v, disk=%q", live, err, readTreeFile(t, f, "a.txt"))
			}
			if live, err := service.CurrentSnapshot(t.Context(), p.ID, other.ID); err != nil || live.Dirty || readTreeFile(t, f, "b.txt") != "typed elsewhere\n" {
				t.Fatalf("the launch did not save the other draft: %+v, %v", live, err)
			}
		})
	}
}

func TestProgramProcessRewritesTheTextTheLaunchSaved(t *testing.T) {
	f, service, p := documentProgram(t)
	writeTreeFile(t, f, "a.txt", "one\ntwo\n")
	doc := typeHumanDraft(t, service, p, "a.txt", "one\nmy two\n")
	rewritten := callDocumentProgram(t, f, `external -- python3 -c 'from pathlib import Path; text = Path("a.txt").read_text(); Path("a.txt").write_text(text.upper())'`)
	if rewritten.Status != 0 || rewritten.StopCode != "" {
		t.Fatalf("rewrite=%+v", rewritten)
	}
	if got := readTreeFile(t, f, "a.txt"); got != "ONE\nMY TWO\n" {
		t.Fatalf("disk=%q", got)
	}
	observed, err := service.ObserveDisk(t.Context(), p, doc.ID, "window")
	testutil.FailErr(t, "observe the rewrite", err)
	if observed.Dirty || observed.Diverged || observed.Draft != "ONE\nMY TWO\n" {
		t.Fatalf("document after the rewrite=%+v", observed)
	}
	var published int
	testutil.FailErr(t, "published version", f.Database.QueryRowContext(t.Context(),
		`SELECT COUNT(DISTINCT e.id) FROM source_effects e
 JOIN source_operations o ON o.id=e.operation_id
 JOIN source_effect_contributions ec ON ec.effect_id=e.id
 JOIN source_text_contributions c ON c.id=ec.contribution_id
 WHERE e.path='a.txt' AND o.origin='agent' AND o.tool_name='command' AND o.session_id=? AND c.origin!='agent'`, f.Session).Scan(&published))
	if published != 1 {
		t.Fatalf("the launch recorded %d versions of the person's text, want 1", published)
	}
}
