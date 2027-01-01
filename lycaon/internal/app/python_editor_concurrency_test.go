package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/portablepython"
	projectmodel "github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	personText  = "a person's words"
	programText = "the program's words"
)

// personWindow is a person who works on one file in an editor window.
type personWindow struct {
	service   *editordoc.Service
	inventory sourceapi.InventoryService
	project   *projectmodel.Project
	dir       string
	rel       string
}

// open makes the file first if there is none.
func (p personWindow) open(t *testing.T) *editordoc.Document {
	t.Helper()
	made, err := os.OpenFile(p.path(), os.O_CREATE|os.O_WRONLY, 0o600)
	testutil.FailErr(t, "make the file", err)
	testutil.FailErr(t, "close the new file", made.Close())
	d, err := p.service.Open(t.Context(), p.project, p.rel, p.project.Roots[0].ID, "", "window", nil)
	testutil.FailErr(t, "open the document", err)
	return d
}

func (p personWindow) write(t *testing.T, text func(string) string) *editordoc.Document {
	t.Helper()
	d := p.open(t)
	d, err := p.service.ReplaceSnapshot(t.Context(), d.ID, p.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: text(d.Draft), EOL: "lf",
	})
	testutil.FailErr(t, "type in the document", err)
	return d
}

func (p personWindow) path() string { return filepath.Join(p.dir, p.rel) }

// signalingDocuments tells the test when the program reads one file.
type signalingDocuments struct {
	editorDocumentsAdapter
	signal func()
}

func (d *signalingDocuments) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	if path == "now.txt" && d.signal != nil {
		signal := d.signal
		d.signal = nil
		signal()
	}
	return d.editorDocumentsAdapter.OpenDocument(ctx, projectID, branch, rootID, path)
}

// racingPrograms write a file and read now.txt at the moment of the event.
var racingPrograms = map[string]struct {
	code   string
	exists bool
	// blind marks a program that replaces the file without having looked at it.
	blind bool
}{
	"reads, then writes":      {"text = open(name).read()\nopen('now.txt').read()\nopen(name, 'w').write(text.replace('base', " + strconv.Quote(programText) + "))", true, false},
	"only writes":             {"open('now.txt').read()\nopen(name, 'w').write(" + strconv.Quote(programText) + ")", true, true},
	"writes, then goes on":    {"open(name, 'w').write(" + strconv.Quote(programText) + ")\nopen('now.txt').read()", true, false},
	"makes the file":          {"open('now.txt').read()\nopen(name, 'w').write(" + strconv.Quote(programText) + ")", false, true},
	"makes it, then goes on":  {"open(name, 'w').write(" + strconv.Quote(programText) + ")\nopen('now.txt').read()", false, false},
	"looks, then makes it":    {"import os\nassert not os.path.exists(name)\nopen('now.txt').read()\nopen(name, 'w').write(" + strconv.Quote(programText) + ")", false, false},
	"appends without reading": {"open('now.txt').read()\nopen(name, 'a').write(" + strconv.Quote(programText) + ")", true, false},
}

// documentStarts are the states of the file and its document before the program runs.
var documentStarts = map[string]struct {
	happens func(*testing.T, personWindow)
	exists  bool
}{
	"closed":  {func(*testing.T, personWindow) {}, true},
	"open":    {func(t *testing.T, p personWindow) { p.open(t) }, true},
	"unsaved": {func(t *testing.T, p personWindow) { p.write(t, func(s string) string { return s + "earlier\n" }) }, true},
	"deleted": {func(t *testing.T, p personWindow) {
		p.open(t)
		testutil.FailErr(t, "delete the file", os.Remove(p.path()))
	}, false},
	// The document waits for its person to merge both texts.
	"changed outside": {func(t *testing.T, p personWindow) {
		p.write(t, func(s string) string { return s + "earlier\n" })
		testutil.FailErr(t, "change the file", os.WriteFile(p.path(), []byte("base\noutside\n"), 0o600))
		p.open(t)
	}, true},
}

func addPersonText(s string) string { return s + personText + "\n" }

// eventsWhileRunning are what can happen to the file while the program runs.
// writes marks those that leave the person's text somewhere.
var eventsWhileRunning = map[string]struct {
	happens func(*testing.T, personWindow)
	writes  bool
}{
	// An open document keeps the change that its file cannot take.
	"sealed":  {func(t *testing.T, p personWindow) { seal(t, p.path()) }, false},
	"nothing": {func(*testing.T, personWindow) {}, false},
	"opened":  {func(t *testing.T, p personWindow) { p.open(t) }, false},
	"closed":  {func(t *testing.T, p personWindow) { p.service.DisconnectClient(t.Context(), "window") }, false},
	"typed":   {func(t *testing.T, p personWindow) { p.write(t, addPersonText) }, true},
	"typed over": {func(t *testing.T, p personWindow) {
		p.write(t, func(string) string { return personText + "\n" })
	}, true},
	"typed and closed": {func(t *testing.T, p personWindow) {
		p.write(t, addPersonText)
		p.service.DisconnectClient(t.Context(), "window")
	}, true},
	"typed and saved": {func(t *testing.T, p personWindow) {
		d := p.write(t, addPersonText)
		_, err := p.service.Save(t.Context(), p.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
		testutil.FailErr(t, "save the document", err)
	}, true},
	"typed and moved": {func(t *testing.T, p personWindow) {
		p.write(t, addPersonText)
		if err := os.Rename(p.path(), p.path()+".moved"); err != nil && !os.IsNotExist(err) {
			testutil.FailErr(t, "move the file", err)
		}
	}, true},
	// The document goes along with its file, and the program finds none.
	"typed, moved and followed": {func(t *testing.T, p personWindow) {
		p.write(t, addPersonText)
		if err := os.Rename(p.path(), p.path()+".moved"); err != nil && !os.IsNotExist(err) {
			testutil.FailErr(t, "move the file", err)
		}
		root := p.project.Roots[0]
		_, err := p.inventory.ObservePaths(t.Context(), p.project.ID,
			[]sourceledger.RootSpec{{ID: root.ID, BranchID: sourcebranch.Trunk, Path: p.dir}},
			[]sourceledger.PathRef{{RootID: root.ID, Path: p.rel}, {RootID: root.ID, Path: p.rel + ".moved"}})
		testutil.FailErr(t, "see where the file went", err)
	}, true},
	"written by another program": {func(t *testing.T, p personWindow) {
		testutil.FailErr(t, "write the file", os.WriteFile(p.path(), []byte(personText+"\n"), 0o600))
	}, true},
}

// What someone writes in a file while a program runs stays, whatever the
// program knew of the file and whoever holds its text. The program saves its
// change beside it, or leaves it in the document and names it, or changes
// nothing and says so. Only a file that another program wrote before this one
// first looked at it is replaced: opening it to write asks for that.
func TestTextWrittenWhilePythonRunsStays(t *testing.T) {
	useStagedPythonImageInTestApp(t)
	if _, err := documentcore.Binary(); err != nil {
		t.Skipf("pw-document-core not configured (%v); run through ./task or set LYCAON_DOCUMENT_CORE_BINARY", err)
	}
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "py-api-reopen-token")
	stagePythonFixtureWritePaths(t, "**")
	configtest.Overlay(t, map[config.Rel]string{config.DistroMCP: "providers: []\n"})

	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	testutil.FailErr(t, "write the signal file", os.WriteFile(filepath.Join(dir, "now.txt"), nil, 0o600))
	appInst, err := Build(t.Context(), configuration.Config{
		DBPath: filepath.Join(t.TempDir(), "app.db"), ListenAddr: "127.0.0.1:0", ConfigRoot: configlayout.FindModuleRoot(),
		TestMCPGlobalOverridePath: filepath.Join(t.TempDir(), "mcp-override.yaml"),
	})
	testutil.FailErr(t, "app.Build", err)
	defer func() { _ = appInst.Close() }()
	ts := httptest.NewServer(appInst.Server)
	defer ts.Close()
	project := mustCreateProjectHTTP(t, ts.URL, dir)
	session := mustCreateBuildSessionHTTP(t, ts.URL, project.ID)
	rootID := project.Roots[0].ID
	workspace := appInst.Server.Sources.Workspace
	service := workspace.Watch.EditorDocuments

	calls := 0
	for programName, program := range racingPrograms {
		for startName, start := range documentStarts {
			if program.exists != start.exists && startName != "closed" {
				continue
			}
			for eventName, event := range eventsWhileRunning {
				calls++
				call := calls
				t.Run(programName+"/"+startName+"/"+eventName, func(t *testing.T) {
					person := personWindow{
						service: service, inventory: workspace.Watch.SourceInventory, dir: dir, rel: fmt.Sprintf("folder-%d/file.txt", call),
						project: &projectmodel.Project{ID: project.ID, Roots: []projectmodel.Root{{ID: rootID, ProjectID: project.ID, Path: dir, IsPrimary: true}}},
					}
					testutil.FailErr(t, "make the folder", os.Mkdir(filepath.Dir(person.path()), 0o700))
					if program.exists {
						testutil.FailErr(t, "write the file", os.WriteFile(person.path(), []byte("base\n"), 0o600))
					}
					start.happens(t, person)
					happened := false
					documents := &signalingDocuments{editorDocumentsAdapter: editorDocumentsAdapter{service: service}, signal: func() {
						happened = true
						event.happens(t, person)
					}}
					var out tools.ToolInvocationOut
					var terminalStop *toolrejection.ToolReject
					raw, runErr := appInst.ToolRegistry.Run(t.Context(), "python", map[string]any{"code": "name = " + strconv.Quote(person.rel) + "\n" + program.code}, tools.ToolContext{
						Identity: tools.InvocationIdentity{
							ProjectID: project.ID, SessionID: session.ID, RootSessionID: session.ID,
							Agent: "coordinator", UserTurn: 1, ToolCallID: "call-" + strconv.Itoa(call),
						},
						Source: tools.InvocationSource{
							SourceWorkspaceKind: wire.SourceWorkspaceKindProject, ProjectSourceBranch: sourcebranch.Trunk, ActiveRootID: rootID,
							SourceLedger: workspace.SourceLedger, EditorDocuments: documents,
							Roots: []projectroot.RootRef{{ID: rootID, Label: "main", Path: dir}},
						},
						Effects: tools.InvocationEffects{
							Out:                &out,
							ReportTerminalStop: func(r *toolrejection.ToolReject) { terminalStop = r },
						},
					})
					if !happened {
						t.Fatalf("the program never reached the moment of the event: %v, %s", runErr, raw)
					}
					saved := false
					if runErr == nil {
						var response portablepython.ToolResponse
						testutil.FailErr(t, "decode response", json.Unmarshal([]byte(raw), &response))
						saved = response.CleanCompletion && response.Settlement != nil && response.Settlement.CleanCompletion
					}

					stays := event.writes && !(program.blind && eventName == "written by another program")
					onDisk, err := os.ReadFile(person.path())
					if err != nil && !os.IsNotExist(err) {
						testutil.FailErr(t, "read the file", err)
					}
					pinnedAbsent := !program.exists && !program.blind && startName == "closed"
					if pinnedAbsent && eventName == "opened" {
						testutil.FailErr(t, "read the newly created empty file", err)
					}
					moved, err := os.ReadFile(person.path() + ".moved")
					if err != nil && !os.IsNotExist(err) {
						testutil.FailErr(t, "read the moved file", err)
					}
					document, ok, err := documents.OpenDocument(t.Context(), project.ID, sourcebranch.Trunk, rootID, person.rel)
					testutil.FailErr(t, "read the document", err)
					text := ""
					if ok {
						text = document.Text
					}
					followed, _, err := documents.OpenDocument(t.Context(), project.ID, sourcebranch.Trunk, rootID, person.rel+".moved")
					testutil.FailErr(t, "read the moved document", err)
					if pinnedAbsent && eventName == "opened" && (saved || len(onDisk) != 0 || !ok || text != "" || len(out.FileEdits) != 0) {
						t.Errorf("empty file replaced after absent pin: saved=%t disk=%q document=%t draft=%q edits=%v", saved, onDisk, ok, text, out.FileEdits)
					}
					if pinnedAbsent && eventName == "nothing" && (len(out.FileEdits) != 1 || out.FileEdits[0].Before != nil) {
						t.Errorf("uncontested creation reported edits=%v", out.FileEdits)
					}
					if held := string(onDisk) + string(moved) + text + followed.Text; stays && !strings.Contains(held, personText) {
						t.Errorf("the person's text is lost; saved=%t, left %q", saved, held)
					}
					if strings.Contains(string(onDisk), programText) != saved {
						t.Errorf("the program answered saved=%t (%v), the file holds %q", saved, runErr, onDisk)
					}
					if !saved && strings.Contains(text, programText) {
						reject := terminalStop
						if reject == nil {
							reject = toolrejection.AsToolReject(runErr)
						}
						if reject == nil || !slices.Equal(namedUnsaved(reject), []string{person.rel}) || reject.Data["program_completed_effects"] != int64(1) {
							t.Errorf("only the document holds the change, and the answer is %v (stop=%v)", runErr, terminalStop)
						}
					} else if !event.writes && eventName != "sealed" && !(eventName == "opened" && !program.exists) && !saved {
						t.Errorf("a change that meets nothing is not saved: %v, %s", runErr, raw)
					}
				})
			}
		}
	}
}

// seal takes away the right to save into the file's folder until the test ends.
func seal(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind the superuser")
	}
	testutil.FailErr(t, "seal the folder", os.Chmod(filepath.Dir(path), 0o500))
	t.Cleanup(func() { testutil.FailErr(t, "open the folder", os.Chmod(filepath.Dir(path), 0o700)) })
}

// namedUnsaved lists the documents whose change the answer says is not on disk.
func namedUnsaved(reject *toolrejection.ToolReject) []string {
	unmerged, _ := reject.Data["changes_unmerged"].([]string)
	unsaved, _ := reject.Data["changes_unsaved"].([]string)
	return append(slices.Clone(unmerged), unsaved...)
}
