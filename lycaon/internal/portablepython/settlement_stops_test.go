package portablepython_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

const (
	stopsSession = "session"
	stopsProgram = "changes"
)

var errInterrupted = errors.New("interrupted")

// interruption counts what a settlement does to anything that stays: records,
// databases and files. At the chosen step it fails, or lets something else
// happen first.
type interruption struct {
	steps []string
	at    int
	// stopped fails every later step too, as a stopped engine does.
	stopped bool
	meet    func()
}

func (i *interruption) next(step string) error {
	i.steps = append(i.steps, step)
	n := len(i.steps)
	if n == i.at && i.meet != nil {
		i.meet()
		return nil
	}
	if i.meet == nil && i.at > 0 && (n == i.at || i.stopped && n > i.at) {
		return fmt.Errorf("%s: %w", step, errInterrupted)
	}
	return nil
}

type interruptedDB struct {
	*sql.DB
	*interruption
}

func (d interruptedDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := d.next("save a step"); err != nil {
		return nil, err
	}
	return d.DB.ExecContext(ctx, query, args...)
}

func (d interruptedDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if err := d.next("save the record"); err != nil {
		return nil, err
	}
	return d.DB.BeginTx(ctx, opts)
}

type interruptedBroker struct {
	shell.Broker
	*interruption
}

func (b interruptedBroker) Stage(ctx context.Context, operand string) (shell.Staging, error) {
	return b.Broker.(shell.Stager).Stage(ctx, operand)
}

func (b interruptedBroker) Hold(ctx context.Context, stages []shell.Staging) (shell.Held, error) {
	if err := b.next("hold the databases"); err != nil {
		return nil, err
	}
	held, err := b.Broker.(shell.Holder).Hold(ctx, stages)
	if err != nil {
		return nil, err
	}
	return interruptedHeld{held, b.interruption}, nil
}

type interruptedHeld struct {
	shell.Held
	*interruption
}

func (h interruptedHeld) Seal(ctx context.Context, operations map[string]string) ([]shell.PreparedImage, error) {
	if err := h.next("seal the databases"); err != nil {
		return nil, err
	}
	return h.Held.Seal(ctx, operations)
}

func (h interruptedHeld) Place(ctx context.Context, image shell.PreparedImage) error {
	if err := h.next("place a database"); err != nil {
		return err
	}
	return h.Held.Place(ctx, image)
}

type interruptedPlacer struct {
	workspace.Placer
	*interruption
}

func (p interruptedPlacer) PlaceDecided(ctx context.Context, image shell.PreparedImage) error {
	if err := p.next("place a database"); err != nil {
		return err
	}
	return p.Placer.PlaceDecided(ctx, image)
}

type interruptedDoor struct {
	pythondocuments.MutationDoor
	*interruption
}

func (d interruptedDoor) ApplyFile(ctx context.Context, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, error) {
	if err := d.next("write a file"); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.MutationDoor.ApplyFile(ctx, req)
}

func (d interruptedDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	if err := d.next("remove a file"); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.MutationDoor.RemovePath(ctx, req)
}

func (d interruptedDoor) RenamePath(ctx context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	if err := d.next("move a file"); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.MutationDoor.RenamePath(ctx, req)
}

func (d interruptedDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	if err := d.next("make a folder"); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.MutationDoor.MkdirPath(ctx, req)
}

// change is what a program does to its files and databases.
type change struct {
	databases int
	files     string
	before    map[string]string
	after     map[string]string
	// timed are entries whose modification time the program sets.
	timed []string
	// open is a file that is open in the editor.
	open string
}

// changeShapes are the kinds of change a program can make to a file, alone and
// together, beside none, one and several databases.
func changeShapes() []change {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	files := []change{
		{},
		{
			files: "open('old.txt', 'w').write('after')", open: "old.txt",
			before: map[string]string{"old.txt": "before"}, after: map[string]string{"old.txt": "after"},
		},
		{files: "open('old.txt', 'w').write('after')", before: map[string]string{"old.txt": "before"}, after: map[string]string{"old.txt": "after"}},
		{
			files: "open('old.txt', 'w').write('after')\nos.remove('gone.txt')\nos.rename('from.txt', 'to.txt')\nos.mkdir('made')\n" +
				"open('made/new.bin', 'wb').write(bytes(range(256)))\nopen('named.txt', 'w').write('edited')\nos.rename('named.txt', 'renamed.txt')\n" +
				"open('renamed.txt:move_write', 'w').write('a name like a step')\n" +
				"os.rename('kept.txt', 'aside.txt')\nopen('kept.txt', 'w').write('fresh')\nfor name in ('old.txt', 'to.txt', 'made'): os.utime(name, (1600000000, 1600000000))",
			before: map[string]string{"old.txt": "before", "gone.txt": "gone", "from.txt": "moved", "named.txt": "named", "kept.txt": "kept"},
			after:  map[string]string{"old.txt": "after", "to.txt": "moved", "made/new.bin": string(all), "renamed.txt": "edited", "renamed.txt:move_write": "a name like a step", "aside.txt": "kept", "kept.txt": "fresh"},
			timed:  []string{"old.txt", "to.txt", "made"},
		},
	}
	var out []change
	for _, databases := range []int{0, 1, 3} {
		for _, shape := range files {
			// One database goes with the simple changes: its steps are the first
			// ones of three.
			if databases == 0 && shape.files == "" || databases == 1 && len(shape.after) > 1 {
				continue
			}
			shape.databases = databases
			out = append(out, shape)
		}
	}
	return out
}

func (c change) String() string {
	return fmt.Sprintf("%d databases, %d files, open=%t", c.databases, len(c.after), c.open != "")
}

// openDocument is a file that is open in an editor, whose text and record of
// edits outlive the engine.
type openDocument struct {
	name, text string
	version    int64
	edits      map[string]pythondocuments.DocumentRevision
}

func (d *openDocument) StatDraft(ctx context.Context, rootID, branch, rel string) (pythondocuments.EditorDraft, bool, error) {
	return d.CaptureDraft(ctx, rootID, branch, rel)
}

func (d *openDocument) CaptureDraft(_ context.Context, _, _, rel string) (pythondocuments.EditorDraft, bool, error) {
	if d == nil || rel != d.name {
		return pythondocuments.EditorDraft{}, false, nil
	}
	return pythondocuments.EditorDraft{DocumentID: "document", Revision: d.version, Bytes: []byte(d.text), Dirty: true}, true, nil
}

func (d *openDocument) UnreadVersion(_ context.Context, _ string, current int64) (int64, error) {
	return current, nil
}

func (d *openDocument) write(text string) {
	d.text = text
	d.version++
}

type interruptedEditor struct {
	*openDocument
	*interruption
}

func (e interruptedEditor) PublishDraft(_ context.Context, id, rootID, branch, rel string, base pythondocuments.DocumentVersion, data []byte, begin func()) (pythondocuments.DocumentRevision, bool, error) {
	if err := e.next("edit a document"); err != nil {
		return pythondocuments.DocumentRevision{}, true, err
	}
	if made, ok := e.edits[id]; ok {
		return made, true, nil
	}
	if base.Revision() != e.version {
		return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{}
	}
	begin()
	e.write(string(data))
	e.edits[id] = pythondocuments.DocumentRevision{RootID: rootID, Branch: branch, DocumentID: base.ID(), Version: e.version, UnsavedDraft: true}
	return e.edits[id], true, nil
}

// changedChat is a chat whose program makes one change. What it keeps on disk
// outlives its engine.
type changedChat struct {
	change
	sessions, private, operands, work string
	registry                          *stagedRegistry
	document                          *openDocument
	service                           *portablepython.Service
	commands                          int
}

func newChangedChat(t *testing.T, svc *portablepython.Service, c change) *changedChat {
	t.Helper()
	chat := &changedChat{change: c, sessions: t.TempDir(), private: t.TempDir(), operands: t.TempDir(), work: t.TempDir(), service: svc}
	chat.registry = &stagedRegistry{inv: workspace.Inventory{Scope: workspace.Scope{Project: "project", Session: "chat", Actor: "coordinator"}}}
	for i := range c.databases {
		chat.registry.inv.Roots = append(chat.registry.inv.Roots, workspace.Root{ID: fmt.Sprintf("root-%d", i), Label: fmt.Sprintf("lib%d", i), Authority: "v1", Visible: true})
	}
	if c.open != "" {
		chat.edit(c.open, c.before[c.open])
	}
	for name, text := range c.before {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(chat.work, name), []byte(text), 0o600))
	}
	if c.databases > 0 {
		engine := chat.start(t, &interruption{})
		for i := range c.databases {
			testutil.FailErr(t, "seed", engine.command(t.Context(), i, "CREATE TABLE notes(k); INSERT INTO notes VALUES('seed')"))
		}
		engine.stop(t)
	}
	return chat
}

// edit opens name in the editor if it is not open yet, and writes text in it.
func (c *changedChat) edit(name, text string) {
	if c.document == nil {
		c.document = &openDocument{name: name, edits: map[string]pythondocuments.DocumentRevision{}}
	}
	c.document.write(text)
}

// write changes a file as something outside the program does: in the editor
// when it is open there.
func (c *changedChat) write(t *testing.T, name, text string) {
	t.Helper()
	if c.document != nil && c.document.name == name {
		c.edit(name, text)
		return
	}
	testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(c.work, name), []byte(text), 0o600))
}

// changedEngine is one run of the engine over a chat.
type changedEngine struct {
	*changedChat
	*interruption
	directory *workspace.Directory
	store     *portablepython.SettlementStore
	databases portablepython.Databases
	request   portablepython.ToolRequest
}

func (c *changedChat) start(t *testing.T, at *interruption) *changedEngine {
	t.Helper()
	e := &changedEngine{changedChat: c, interruption: at}
	e.store = portablepython.NewSettlementStore(interruptedDB{settlementtest.Database(t, c.sessions), at})
	c.service.SetSettlementStore(e.store)
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: c.work}}
	e.request = portablepython.ToolRequest{
		CallID: stopsProgram, SessionID: stopsSession, Actor: "coordinator", View: "primary", Surface: "agent",
		Roots:        roots,
		MutationDoor: interruptedDoor{native.NewPythonMutationDoor(tools.ToolContext{}, roots), at},
		Settlement:   portablepython.SettlementOptions{ProjectID: "project", Call: portablepython.SettlementCall{ToolCallID: stopsProgram}},
	}
	e.useEditor()
	if c.change.databases > 0 {
		e.openDatabases(t)
	}
	e.store.SetPlaces(portablepython.SettlementPlaces{
		Databases: func(context.Context, portablepython.SettlementRecord) (workspace.Placer, error) {
			return interruptedPlacer{e.directory, at}, nil
		},
		Files: func(context.Context, portablepython.SettlementRecord) (portablepython.SettlementFiles, error) {
			return portablepython.SettlementFiles{Store: e.request.DocumentStore()}, nil
		},
	})
	return e
}

// useEditor connects the program with the document that is open now.
func (e *changedEngine) useEditor() {
	if e.document != nil {
		e.request.Editor = interruptedEditor{e.document, e.interruption}
	}
}

func (e *changedEngine) openDatabases(t *testing.T) {
	t.Helper()
	e.directory = workspace.NewDirectory(e.private, nil)
	e.directory.Decide(e.store)
	frame, err := e.directory.Capture(t.Context(), e.registry, e.registry.inv.Scope)
	testutil.FailErr(t, "capture", err)
	broker, err := frame.StoredBroker(e.operands, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return &guestAuthority{}, closeFunc(func() error { return nil }), nil
	})
	testutil.FailErr(t, "broker", err)
	e.databases = portablepython.Databases{
		Namespace: frame.Namespace(), Roots: map[string]string{}, Writable: map[string]bool{},
		Broker: interruptedBroker{broker, e.interruption}, Budget: &stagedBudget{}, Refusal: refusalKind,
	}
	keys := map[string]string{}
	for _, entry := range frame.Entries() {
		keys[entry.Name] = entry.Key
		e.databases.Order = append(e.databases.Order, entry.Name)
		e.databases.Roots[entry.Name] = filepath.Join(e.operands, entry.Name)
		e.databases.Writable[entry.Name] = true
	}
	e.databases.Validate = func(ctx context.Context, used ...string) error {
		if len(used) == 0 {
			return ctx.Err()
		}
		var consumed []string
		for _, name := range used {
			consumed = append(consumed, keys[name])
		}
		return frame.Guard(ctx, consumed, func() error { return nil })
	}
	e.request.Databases.Open = func(context.Context, string) portablepython.Databases { return e.databases }
}

func (e *changedEngine) stop(t *testing.T) {
	t.Helper()
	if e.directory != nil {
		testutil.FailErr(t, "close databases", e.directory.Close())
	}
}

// command runs SQL on database i as a command of the same chat does.
func (e *changedEngine) command(ctx context.Context, i int, query string) error {
	_, err := e.query(ctx, i, query)
	return err
}

func (e *changedEngine) query(ctx context.Context, i int, query string) (string, error) {
	var out strings.Builder
	e.commands++
	_, err := shell.Run(ctx, shell.Invocation{
		Args: []string{e.databases.Roots[e.databases.Order[i]], query}, Broker: e.databases.Broker.(interruptedBroker).Broker, Budget: e.databases.Budget,
		OperationID: fmt.Sprintf("command-%d", e.commands), Stdout: &out, AdmitWrite: func(context.Context, shell.Write) error { return nil },
	})
	return strings.TrimSpace(out.String()), err
}

func (e *changedEngine) run(t *testing.T, id, code string) (*portablepython.ToolResponse, error) {
	t.Helper()
	req := e.request
	req.ExecutionID, req.RawArgs = id, map[string]any{"code": "import os, sqlite3\n" + code}
	return e.service.ExecuteTool(t.Context(), req)
}

// runChange runs the program that makes the chat's change.
func (e *changedEngine) runChange(t *testing.T) (*portablepython.ToolResponse, error) {
	t.Helper()
	names, err := json.Marshal(append([]string{}, e.databases.Order...))
	testutil.FailErr(t, "names", err)
	return e.run(t, stopsProgram, "for name in "+string(names)+`:
    db = sqlite3.connect(os.environ['db'] + '/' + name)
    db.execute("INSERT INTO notes VALUES('program')")
    db.commit()
    db.close()
`+e.change.files+"\n")
}

// saved lists the databases that hold the program's row, as their next reader
// sees them.
func (e *changedEngine) saved(t *testing.T) []bool {
	t.Helper()
	out := make([]bool, e.change.databases)
	for i := range out {
		got, err := e.query(t.Context(), i, "SELECT count(*) FROM notes WHERE k='program'")
		testutil.FailErr(t, "read a database", err)
		out[i] = got == "1"
	}
	return out
}

func (c *changedChat) contents(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	testutil.FailErr(t, "read the folder", filepath.WalkDir(c.work, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		name, _ := filepath.Rel(c.work, path)
		out[filepath.ToSlash(name)] = string(data)
		return err
	}))
	if c.document != nil {
		out[c.document.name] = c.document.text
	}
	return out
}

func (c *changedChat) count(t *testing.T, query string) (n int) {
	t.Helper()
	testutil.FailErr(t, query, settlementtest.Database(t, c.sessions).QueryRowContext(t.Context(), query).Scan(&n))
	return n
}

// images lists the copies of databases that a settlement left behind.
func (c *changedChat) images(t *testing.T) []string {
	t.Helper()
	var out []string
	testutil.FailErr(t, "list copies", filepath.WalkDir(c.private, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && filepath.Dir(path) != c.private {
			out = append(out, path)
		}
		return err
	}))
	return out
}

// requireWhole fails unless the chat has all of the change or none of it, and
// nothing of the settlement is left.
func (e *changedEngine) requireWhole(t *testing.T, want bool) {
	t.Helper()
	if saved := e.saved(t); slices.Contains(saved, !want) {
		t.Errorf("databases hold the change: %v, want all %t", saved, want)
	}
	files := e.before
	if want {
		files = e.after
	}
	if got := e.contents(t); !maps.Equal(got, files) {
		t.Errorf("files %q, want %q", got, files)
	}
	for _, name := range e.timed {
		if info, err := os.Stat(filepath.Join(e.work, name)); want && (err != nil || info.ModTime().Unix() != 1600000000) {
			t.Errorf("%s does not have the time the program set: %v %v", name, info, err)
		}
	}
	if n := e.count(t, "SELECT count(*) FROM python_settlements WHERE outcome='decided'"); n != 0 {
		t.Errorf("%d settlements are still open", n)
	}
	if n := e.count(t, "SELECT count(content) FROM python_settlement_steps"); n != 0 {
		t.Errorf("%d file changes keep their content", n)
	}
	if left := e.images(t); len(left) != 0 {
		t.Errorf("copies left behind: %v", left)
	}
}

// eachStep runs check once for every step of every shape of change.
func eachStep(t *testing.T, check func(t *testing.T, svc *portablepython.Service, shape change, step int)) {
	eachStepOf(t, changeShapes(), check)
}

func eachStepOf(t *testing.T, shapes []change, check func(t *testing.T, svc *portablepython.Service, shape change, step int)) {
	for _, shape := range shapes {
		t.Run(shape.String(), func(t *testing.T) {
			t.Parallel()
			svc := newRealPortablePythonService(t)
			at := &interruption{}
			engine := newChangedChat(t, svc, shape).start(t, at)
			resp, err := engine.runChange(t)
			if err != nil || !resp.CleanCompletion || resp.ExitCode != 0 {
				t.Fatalf("the program did not finish: %+v %v", resp, err)
			}
			engine.requireWhole(t, true)
			engine.stop(t)
			if len(at.steps) < 2+shape.databases+len(shape.after) {
				t.Fatalf("only %d steps were seen: %v", len(at.steps), at.steps)
			}
			for step := 1; step <= len(at.steps); step++ {
				t.Run(fmt.Sprintf("%02d %s", step, at.steps[step-1]), func(t *testing.T) { check(t, svc, shape, step) })
			}
		})
	}
}

// apart lists the files that a test meets one at a time. Beside databases, whose
// steps come first, it meets them together.
func (c change) apart(files map[string]string) [][]string {
	var out [][]string
	names := slices.Sorted(maps.Keys(files))
	if c.databases > 0 {
		return append(out, names)
	}
	for _, name := range names {
		out = append(out, []string{name})
	}
	return out
}

// Wherever the engine stops, and wherever it stops again while it finishes, the
// chat ends with the whole change or with nothing of it.
func TestAStoppedSettlementArrivesWholeOrNotAtAll(t *testing.T) {
	eachStep(t, func(t *testing.T, svc *portablepython.Service, shape change, step int) {
		chat := newChangedChat(t, svc, shape)
		engine := chat.start(t, &interruption{at: step, stopped: true})
		_, _ = engine.runChange(t)
		engine.stop(t)
		decided := chat.count(t, "SELECT count(*) FROM python_settlements") == 1
		for at := 1; ; at++ {
			again := chat.start(t, &interruption{at: at, stopped: true})
			err := again.store.Resume(t.Context(), "")
			again.stop(t)
			if len(again.steps) < at {
				testutil.FailErr(t, "finish", err)
				break
			}
		}
		last := chat.start(t, &interruption{})
		defer last.stop(t)
		last.requireWhole(t, decided)
		resp, err := last.run(t, "next", "pass")
		if err != nil || !resp.CleanCompletion {
			t.Fatalf("the next program: %+v %v", resp, err)
		}
		last.requireWhole(t, decided)
	})
}

// A command that opens a database first sees what the program saved, without a
// start of the engine that finished it.
func TestAStoppedDatabaseIsWholeBeforeItIsRead(t *testing.T) {
	shapes := slices.DeleteFunc(changeShapes(), func(c change) bool { return c.databases == 0 })
	eachStepOf(t, shapes, func(t *testing.T, svc *portablepython.Service, shape change, step int) {
		chat := newChangedChat(t, svc, shape)
		engine := chat.start(t, &interruption{at: step, stopped: true})
		_, _ = engine.runChange(t)
		engine.stop(t)
		again := chat.start(t, &interruption{})
		defer again.stop(t)
		if saved := again.saved(t); slices.Contains(saved, chat.count(t, "SELECT count(*) FROM python_settlements") != 1) {
			t.Fatalf("databases hold the change: %v", saved)
		}
	})
}

// A step that fails ends in the answer of its own program: each change is either
// made and named as made, or not made and named as missing, and no text is lost
// that the program keeps. What the host still owes arrives with the next program
// of the chat.
func TestAFailedStepIsNamedByItsProgram(t *testing.T) {
	eachStep(t, func(t *testing.T, svc *portablepython.Service, shape change, step int) {
		chat := newChangedChat(t, svc, shape)
		engine := chat.start(t, &interruption{at: step})
		defer engine.stop(t)
		resp, runErr := engine.runChange(t)
		if resp == nil {
			t.Fatalf("no answer: %v", runErr)
		}
		// A copy of an unfinished save is kept, so nothing is asked twice.
		if chat.count(t, "SELECT count(*) FROM python_settlements") == 0 {
			if resp.CleanCompletion {
				t.Fatalf("a program that saved nothing reports success: %+v", resp)
			}
			engine.requireWhole(t, false)
			return
		}
		if report := resp.Settlement; report == nil {
			t.Fatal("the answer has no report")
		} else if missing := len(report.Failed) + len(report.Waiting); missing == 0 && resp.Databases == nil && !resp.CleanCompletion {
			t.Errorf("the program failed and names no missing change: %+v", report)
		}
		named := map[string]bool{}
		for _, failed := range resp.Settlement.Failed {
			named[failed.Target.RelPath] = true
		}
		next, err := engine.run(t, "next", "pass")
		if err != nil || !next.CleanCompletion {
			t.Fatalf("the next program: %+v %v", next, err)
		}
		if saved := engine.saved(t); slices.Contains(saved, false) {
			t.Errorf("databases hold the change: %v", saved)
		}
		got := chat.contents(t)
		for name, want := range chat.after {
			if (got[name] == want) == named[name] {
				t.Errorf("%s holds %q, named as missing: %t", name, got[name], named[name])
			}
		}
		kept, left := slices.Collect(maps.Values(chat.after)), slices.Collect(maps.Values(got))
		for name, text := range chat.before {
			if slices.Contains(kept, text) && !slices.Contains(left, text) {
				t.Errorf("the text of %s is lost: %q", name, got)
			}
		}
		if chat.count(t, "SELECT count(*) FROM python_settlements WHERE outcome='decided'") != 0 || len(chat.images(t)) != 0 {
			t.Error("the settlement is still open")
		}
	})
}

// What anyone else writes while a program settles is still there afterwards.
func TestAnotherWriterIsNeverOverwritten(t *testing.T) {
	const theirs = "theirs"
	eachStep(t, func(t *testing.T, svc *portablepython.Service, shape change, step int) {
		for _, names := range shape.apart(shape.before) {
			chat := newChangedChat(t, svc, shape)
			at := &interruption{at: step}
			at.meet = func() {
				for _, name := range names {
					chat.write(t, name, theirs)
				}
			}
			engine := chat.start(t, at)
			_, _ = engine.runChange(t)
			contents := chat.contents(t)
			for _, name := range names {
				if contents[name] != theirs {
					t.Errorf("%s holds %q", name, contents[name])
				}
			}
			engine.stop(t)
		}
		if shape.databases == 0 {
			return
		}
		chat := newChangedChat(t, svc, shape)
		at, wrote := &interruption{at: step}, make(chan error, 1)
		var engine *changedEngine
		at.meet = func() {
			go func() { wrote <- engine.command(t.Context(), 0, "INSERT INTO notes VALUES('theirs')") }()
		}
		engine = chat.start(t, at)
		defer engine.stop(t)
		_, _ = engine.runChange(t)
		err := <-wrote
		got, readErr := engine.query(t.Context(), 0, "SELECT count(*) FROM notes WHERE k='theirs'")
		testutil.FailErr(t, "read", readErr)
		if (got == "1") != (err == nil) {
			t.Errorf("the other writer got %v and the database holds %s of its rows", err, got)
		}
		if saved := engine.saved(t); slices.Contains(saved, !saved[0]) {
			t.Errorf("databases hold the change: %v", saved)
		}
	})
}

// What a person does with a file while the engine is stopped, on disk or in the
// editor, is still there after the finish.
func TestWorkAfterAStopIsNeverOverwritten(t *testing.T) {
	const theirs = "theirs"
	eachStep(t, func(t *testing.T, svc *portablepython.Service, shape change, step int) {
		for _, names := range shape.apart(shape.after) {
			for _, inEditor := range []bool{false, true} {
				// An editor of this test holds one document.
				if shape.open != "" && !inEditor || inEditor && len(names) != 1 {
					continue
				}
				chat := newChangedChat(t, svc, shape)
				engine := chat.start(t, &interruption{at: step, stopped: true})
				_, _ = engine.runChange(t)
				engine.stop(t)
				names := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
					_, err := os.Stat(filepath.Join(chat.work, filepath.Dir(name)))
					return err != nil
				})
				for _, name := range names {
					if inEditor {
						chat.edit(name, theirs)
					} else {
						chat.write(t, name, theirs)
					}
				}
				again := chat.start(t, &interruption{})
				testutil.FailErr(t, "finish", again.store.Resume(t.Context(), ""))
				contents := chat.contents(t)
				for _, name := range names {
					if contents[name] != theirs {
						t.Errorf("%s holds %q, in the editor: %t", name, contents[name], inEditor)
					}
				}
				again.stop(t)
			}
		}
	})
}

// Deleting a chat ends its unfinished settlement first. No file changes any more
// and no content is kept.
func TestAStoppedSettlementEndsWithItsChat(t *testing.T) {
	eachStep(t, func(t *testing.T, svc *portablepython.Service, shape change, step int) {
		chat := newChangedChat(t, svc, shape)
		engine := chat.start(t, &interruption{at: step, stopped: true})
		_, _ = engine.runChange(t)
		engine.stop(t)
		before := chat.contents(t)
		again := chat.start(t, &interruption{})
		defer again.stop(t)
		testutil.FailErr(t, "stop settlements", again.store.Stop(t.Context(), []string{stopsSession}))
		testutil.FailErr(t, "resume", again.store.Resume(t.Context(), ""))
		if after := chat.contents(t); !maps.Equal(before, after) {
			t.Errorf("files after the end: %q, before: %q", after, before)
		}
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps"); n != 0 {
			t.Errorf("%d file changes keep their content", n)
		}
		_, err := settlementtest.Database(t, chat.sessions).ExecContext(t.Context(), "DELETE FROM sessions")
		testutil.FailErr(t, "delete the chat", err)
		if n := chat.count(t, "SELECT (SELECT count(*) FROM python_settlements) + (SELECT count(*) FROM python_settlement_steps)"); n != 0 {
			t.Errorf("%d records outlive their chat", n)
		}
	})
}

// A settlement that a call is working on is not cut off when its chat ends.
func TestStopWaitsForARunningSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := settlementtest.Open(t, t.TempDir())
		release, err := store.Acquire(t.Context(), stopsProgram)
		testutil.FailErr(t, "acquire", err)
		record := portablepython.SettlementRecord{
			ExecutionID: stopsProgram, Scope: portablepython.SettlementScope{SessionID: stopsSession}, Outcome: portablepython.DatabaseDecided,
		}
		testutil.FailErr(t, "decide", store.Decide(t.Context(), record, make([]pythondocuments.StagedFileMutation, 1)))
		stopped := make(chan error, 1)
		go func() { stopped <- store.Stop(t.Context(), []string{stopsSession}) }()
		synctest.Wait()
		if len(stopped) != 0 {
			t.Fatal("stopped a settlement that was still running")
		}
		record.Outcome = portablepython.DatabasePublished
		testutil.FailErr(t, "finish", store.Save(t.Context(), record))
		release()
		testutil.FailErr(t, "stop", <-stopped)
		got, _, err := store.Load(t.Context(), stopsProgram)
		testutil.FailErr(t, "load", err)
		if got.Outcome != portablepython.DatabasePublished {
			t.Fatalf("a finished settlement became %s", got.Outcome)
		}
	})
}

// A transient read error while finding a session's files leaves decided steps
// open with their content so the next healthy start finishes them; only a
// proven-gone destination gives up.
func TestResumePreservesDecidedFilesOnTransientReadFailure(t *testing.T) {
	svc := newRealPortablePythonService(t)
	shape := change{files: "open('old.txt', 'w').write('after')", before: map[string]string{"old.txt": "before"}, after: map[string]string{"old.txt": "after"}}
	t.Run("transient_read_error_then_healthy_start", func(t *testing.T) {
		chat := newChangedChat(t, svc, shape)
		first := chat.start(t, &interruption{at: 2, stopped: true})
		_, _ = first.runChange(t)
		first.stop(t)
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 1 {
			t.Fatalf("expected 1 open step with content after stop, got %d", n)
		}

		// A single failed read must NOT give up or clear step content.
		broken := chat.start(t, &interruption{})
		broken.store.SetPlaces(portablepython.SettlementPlaces{
			Databases: func(context.Context, portablepython.SettlementRecord) (workspace.Placer, error) {
				return broken.directory, nil
			},
			Files: func(context.Context, portablepython.SettlementRecord) (portablepython.SettlementFiles, error) {
				return portablepython.SettlementFiles{}, errors.New("temporary session store read failure")
			},
		})
		testutil.FailErr(t, "resume with transient error", broken.store.Resume(t.Context(), ""))
		broken.stop(t)
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 1 {
			t.Fatalf("transient read error cleared or finished open step: count=%d", n)
		}
		rec, ok, err := broken.store.Load(t.Context(), stopsProgram)
		testutil.FailErr(t, "load after transient error", err)
		if !ok || rec.Outcome != portablepython.DatabaseDecided {
			t.Fatalf("expected settlement to stay decided after transient read error, got ok=%t outcome=%q", ok, rec.Outcome)
		}

		// Next healthy start finishes the decided file change.
		healthy := chat.start(t, &interruption{})
		defer healthy.stop(t)
		testutil.FailErr(t, "healthy resume", healthy.store.Resume(t.Context(), ""))
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps"); n != 0 {
			t.Fatalf("expected all step content cleared after healthy finish, got %d", n)
		}
		healthy.requireWhole(t, true)
	})

	t.Run("proven_gone_gives_up", func(t *testing.T) {
		chat := newChangedChat(t, svc, shape)
		first := chat.start(t, &interruption{at: 2, stopped: true})
		_, _ = first.runChange(t)
		first.stop(t)
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 1 {
			t.Fatalf("expected 1 open step with content after stop, got %d", n)
		}
		gone := chat.start(t, &interruption{})
		defer gone.stop(t)
		gone.store.SetPlaces(portablepython.SettlementPlaces{
			Databases: func(context.Context, portablepython.SettlementRecord) (workspace.Placer, error) {
				return gone.directory, nil
			},
			Files: func(context.Context, portablepython.SettlementRecord) (portablepython.SettlementFiles, error) {
				return portablepython.SettlementFiles{}, fmt.Errorf("session deleted: %w", portablepython.ErrSettlementPlaceGone)
			},
		})
		testutil.FailErr(t, "resume when destination gone", gone.store.Resume(t.Context(), ""))
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps"); n != 0 {
			t.Fatalf("expected proven-gone resume to clear step content, got %d", n)
		}
	})
}

func TestSettlementResumeKeepsUnavailableFolderOpenAndWritesReadyFolder(t *testing.T) {
	svc := newRealPortablePythonService(t)
	newTwoRootChat := func(t *testing.T) (*changedChat, string, string) {
		t.Helper()
		dirA := t.TempDir()
		dirB := t.TempDir()
		chat := newChangedChat(t, svc, change{})
		return chat, dirA, dirB
	}

	t.Run("two_folders_one_unavailable_once", func(t *testing.T) {
		chat, dirA, dirB := newTwoRootChat(t)
		at := &interruption{at: 2, stopped: true}
		first := chat.start(t, at)
		bothRoots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dirA}, {ID: "r2", Dir: dirB}}
		first.request.Roots = bothRoots
		first.request.RootSpecs = []pythondocuments.RootSpec{
			{ID: "r1", Label: "r1", GuestPath: "/r1", Default: true},
			{ID: "r2", Label: "r2", GuestPath: "/r2"},
		}
		first.request.MutationDoor = interruptedDoor{native.NewPythonMutationDoor(tools.ToolContext{}, bothRoots), at}
		_, _ = first.run(t, stopsProgram, "open('/r1/a.txt', 'w').write('from-r1')\nopen('/r2/b.txt', 'w').write('from-r2')\n")
		first.stop(t)
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 2 {
			t.Fatalf("expected 2 open steps with content after stop, got %d", n)
		}

		// First resume: r1 unavailable, r2 ready -> r2 written, r1 stays open with content.
		partial := chat.start(t, &interruption{})
		r2Only := []pythondocuments.HostRootConfig{{ID: "r2", Dir: dirB}}
		partial.request.Roots = r2Only
		partial.request.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, r2Only)
		partial.store.SetPlaces(portablepython.SettlementPlaces{
			Databases: func(context.Context, portablepython.SettlementRecord) (workspace.Placer, error) {
				return partial.directory, nil
			},
			Files: func(context.Context, portablepython.SettlementRecord) (portablepython.SettlementFiles, error) {
				return portablepython.SettlementFiles{
					Store: partial.request.DocumentStore(),
					RootState: func(rootID string) portablepython.SettlementRootState {
						if rootID == "r2" {
							return portablepython.SettlementRootReady
						}
						return portablepython.SettlementRootUnavailable
					},
				}, nil
			},
		})
		testutil.FailErr(t, "partial resume", partial.store.Resume(t.Context(), ""))
		partial.stop(t)

		gotB, err := os.ReadFile(filepath.Join(dirB, "b.txt"))
		testutil.FailErr(t, "read r2/b.txt", err)
		if string(gotB) != "from-r2" {
			t.Fatalf("r2/b.txt = %q, want from-r2", gotB)
		}
		if _, err := os.Stat(filepath.Join(dirA, "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("r1/a.txt should not exist yet, stat err=%v", err)
		}
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 1 {
			t.Fatalf("expected 1 open step with content for r1, got %d", n)
		}

		// Second resume: both folders ready -> r1 finishes.
		healthy := chat.start(t, &interruption{})
		defer healthy.stop(t)
		healthy.request.Roots = bothRoots
		healthy.request.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, bothRoots)
		testutil.FailErr(t, "healthy resume", healthy.store.Resume(t.Context(), ""))
		gotA, err := os.ReadFile(filepath.Join(dirA, "a.txt"))
		testutil.FailErr(t, "read r1/a.txt", err)
		if string(gotA) != "from-r1" {
			t.Fatalf("r1/a.txt = %q, want from-r1", gotA)
		}
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps"); n != 0 {
			t.Fatalf("expected all step content cleared after healthy finish, got %d", n)
		}
	})

	t.Run("one_folder_unavailable_once", func(t *testing.T) {
		chat, dirA, _ := newTwoRootChat(t)
		at := &interruption{at: 2, stopped: true}
		first := chat.start(t, at)
		r1Only := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dirA}}
		first.request.Roots = r1Only
		first.request.RootSpecs = []pythondocuments.RootSpec{
			{ID: "r1", Label: "r1", GuestPath: "/r1", Default: true},
		}
		first.request.MutationDoor = interruptedDoor{native.NewPythonMutationDoor(tools.ToolContext{}, r1Only), at}
		_, _ = first.run(t, stopsProgram, "open('/r1/only.txt', 'w').write('only-r1')\n")
		first.stop(t)
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 1 {
			t.Fatalf("expected 1 open step with content after stop, got %d", n)
		}

		// First resume: only folder is temporarily unavailable -> step stays open with content.
		unavail := chat.start(t, &interruption{})
		unavail.request.Roots = nil
		unavail.store.SetPlaces(portablepython.SettlementPlaces{
			Databases: func(context.Context, portablepython.SettlementRecord) (workspace.Placer, error) {
				return unavail.directory, nil
			},
			Files: func(context.Context, portablepython.SettlementRecord) (portablepython.SettlementFiles, error) {
				return portablepython.SettlementFiles{
					Store: unavail.request.DocumentStore(),
					RootState: func(string) portablepython.SettlementRootState {
						return portablepython.SettlementRootUnavailable
					},
				}, nil
			},
		})
		testutil.FailErr(t, "unavailable resume", unavail.store.Resume(t.Context(), ""))
		unavail.stop(t)
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0"); n != 1 {
			t.Fatalf("expected step to stay open with content, got %d", n)
		}

		// Second resume: folder is ready -> file is written.
		healthy := chat.start(t, &interruption{})
		defer healthy.stop(t)
		healthy.request.Roots = r1Only
		healthy.request.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, r1Only)
		testutil.FailErr(t, "healthy resume", healthy.store.Resume(t.Context(), ""))
		got, err := os.ReadFile(filepath.Join(dirA, "only.txt"))
		testutil.FailErr(t, "read r1/only.txt", err)
		if string(got) != "only-r1" {
			t.Fatalf("r1/only.txt = %q, want only-r1", got)
		}
		if n := chat.count(t, "SELECT count(content) FROM python_settlement_steps"); n != 0 {
			t.Fatalf("expected all step content cleared after healthy finish, got %d", n)
		}
	})
}
