package editordoc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

// saveStep is one write of a save: a statement on a table or a stage of the
// file's replacement.
type saveStep struct {
	name string
	// stop makes the save fail at this write. When the app stops there too,
	// nothing after it is written either. It returns the way to go on.
	stop func(t *testing.T, f agentFixture) (resume func())
	left stoppedSave
}

// saveWrites makes the store report its writes in order and refuse each from
// the given number on. Zero refuses none.
func saveWrites(t *testing.T, f agentFixture, tables []string) (refuseFrom func(int), written func() []string, end func()) {
	t.Helper()
	exec := func(statement string) {
		t.Helper()
		_, err := f.store.db.ExecContext(context.WithoutCancel(t.Context()), statement)
		testutil.FailErr(t, "watch the store", err)
	}
	exec(`CREATE TABLE save_writes(name TEXT NOT NULL)`)
	exec(`CREATE TABLE save_limit(writes INTEGER NOT NULL)`)
	exec(`INSERT INTO save_limit VALUES(0)`)
	var triggers strings.Builder
	for _, table := range tables {
		for _, statement := range []string{"INSERT", "UPDATE", "DELETE"} {
			fmt.Fprintf(&triggers, `CREATE TRIGGER "save_%[1]s_%[2]s" BEFORE %[2]s ON "%[1]s" BEGIN
				SELECT RAISE(ABORT, 'stopped') FROM save_limit WHERE writes > 0 AND (SELECT count(*) FROM save_writes) + 1 >= writes;
				INSERT INTO save_writes VALUES('%[2]s %[1]s'); END;`, table, statement)
		}
	}
	exec(triggers.String())
	refuseFrom = func(write int) { exec(fmt.Sprintf(`UPDATE save_limit SET writes=%d`, write)) }
	written = func() []string {
		return queryStrings(t, f, `SELECT name FROM save_writes ORDER BY rowid`)
	}
	end = func() {
		names := queryStrings(t, f, `SELECT name FROM sqlite_schema WHERE type='trigger' AND name LIKE 'save\_%' ESCAPE '\'`)
		for _, name := range names {
			exec(`DROP TRIGGER "` + name + `"`)
		}
		exec(`DROP TABLE save_writes`)
		exec(`DROP TABLE save_limit`)
	}
	return refuseFrom, written, end
}

func queryStrings(t *testing.T, f agentFixture, query string) []string {
	t.Helper()
	rows, err := f.store.db.QueryContext(context.WithoutCancel(t.Context()), query)
	testutil.FailErr(t, "query the store", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		testutil.FailErr(t, "read a row", rows.Scan(&value))
		out = append(out, value)
	}
	testutil.FailErr(t, "read the rows", rows.Err())
	return out
}

// saveSteps runs one save to its end and makes a step of every write it did.
// The steps are those of the product, in its order.
func saveSteps(t *testing.T, prepare func(*testing.T) (agentFixture, *Document), save func(*testing.T, agentFixture, *Document) error) []saveStep {
	t.Helper()
	f, d := prepare(t)
	tables := queryStrings(t, f, `SELECT name FROM sqlite_schema WHERE type='table' AND sql LIKE 'CREATE TABLE%' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	_, written, end := saveWrites(t, f, tables)
	var stages []fseffect.Stage
	before := -1
	f.service.afterWriteStage = func(at fseffect.Stage) error {
		if before < 0 {
			before = len(written())
		}
		stages = append(stages, at)
		return nil
	}
	testutil.FailErr(t, "save to the end", save(t, f, d))
	statements := written()
	end()
	if before < 1 || before >= len(statements) {
		t.Fatalf("the save wrote %q with the file after %d of them", statements, before)
	}
	touched := map[string]bool{}
	for _, statement := range statements {
		_, table, _ := strings.Cut(statement, " ")
		touched[table] = true
	}
	watched := slices.Sorted(maps.Keys(touched))

	var steps []saveStep
	for i, statement := range statements {
		steps = append(steps, saveStep{name: fmt.Sprintf("store write %d, %s", i+1, statement), stop: func(t *testing.T, f agentFixture) func() {
			refuseFrom, _, end := saveWrites(t, f, watched)
			refuseFrom(i + 1)
			return end
		}})
	}
	for _, stage := range stages {
		for _, appStops := range []bool{false, true} {
			name := "file " + string(stage)
			if appStops {
				name += ", the app stops"
			}
			steps = append(steps, saveStep{name: name, stop: func(t *testing.T, f agentFixture) func() {
				refuseFrom, _, end := saveWrites(t, f, watched)
				f.service.afterWriteStage = func(at fseffect.Stage) error {
					if at != stage {
						return nil
					}
					if appStops {
						refuseFrom(1)
					}
					return errors.New("stopped")
				}
				return func() { f.service.afterWriteStage = nil; end() }
			}})
		}
	}
	return steps
}

// stoppedSave is what a stopped save leaves behind.
type stoppedSave struct {
	Saves           []string
	File            string
	Saved           bool
	Dirty, Diverged bool
	Revision        int64
	Base            string
	History         int
}

func (f agentFixture) stoppedSave(t *testing.T, d *Document, err error) stoppedSave {
	t.Helper()
	current, getErr := f.store.Get(t.Context(), d.ID)
	testutil.FailErr(t, "read the document", getErr)
	raw, readErr := os.ReadFile(filepath.Join(f.root, "a.txt"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		testutil.FailErr(t, "read the file", readErr)
	}
	return stoppedSave{Saves: f.saves(t), File: string(raw), Saved: err == nil, Dirty: current.Dirty, Diverged: current.Diverged,
		Revision: current.Revision - d.Revision, Base: current.BaseSHA256, History: len(f.recorder.records)}
}

// saves lists the journaled saves and whether each still has its text.
func (f agentFixture) saves(t *testing.T) []string {
	t.Helper()
	return queryStrings(t, f, `SELECT status || CASE WHEN length(after_bytes) > 0 THEN ' with its text' ELSE '' END FROM editor_mutations ORDER BY created_at, id`)
}

// pending reports a journaled save that still has to end.
func (s stoppedSave) pending() bool {
	return slices.ContainsFunc(s.Saves, func(save string) bool {
		return strings.HasPrefix(save, string(MutationPrepared)) || strings.HasPrefix(save, string(MutationFileApplied))
	})
}

// stoppedSaves stops a save at each of its steps and keeps one step for each
// thing a stopped save can leave behind. None leaves a conflict.
func stoppedSaves(t *testing.T, prepare func(*testing.T) (agentFixture, *Document), save func(*testing.T, agentFixture, *Document) error) []saveStep {
	t.Helper()
	var steps []saveStep
	known := map[string]bool{}
	for _, step := range saveSteps(t, prepare, save) {
		f, d := prepare(t)
		resume := step.stop(t, f)
		err := save(t, f, d)
		resume()
		left := f.stoppedSave(t, d, err)
		if left.Diverged || left.Saved && (left.Dirty || left.File != stoppedDraft) {
			t.Fatalf("a save stopped at %s left %+v: %v", step.name, left, err)
		}
		if key := fmt.Sprintf("%+v", left); !left.Saved && !known[key] {
			known[key] = true
			step.name = fmt.Sprintf("%s leaves %q and file %q", step.name, left.Saves, left.File)
			step.left = left
			steps = append(steps, step)
		}
	}
	return steps
}

const stoppedDraft = "draft\n"

// stoppedDocument is a document with text to save, at a path that has a file or
// lost it.
func stoppedDocument(t *testing.T, created bool) (agentFixture, *Document) {
	t.Helper()
	f := newAgentFixture(t, map[string]string{"a.txt": "before\n"})
	d := f.open(t, "a.txt")
	if created {
		testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(f.root, "a.txt")))
		_, err := f.service.ObserveDisk(t.Context(), f.project, d.ID, "window")
		testutil.FailErr(t, "observe the removal", err)
		d, err = f.store.Get(t.Context(), d.ID)
		testutil.FailErr(t, "read the document", err)
	}
	d, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: stoppedDraft, EOL: "lf"})
	testutil.FailErr(t, "type", err)
	f.recorder.records = nil
	return f, d
}

// A save may stop at any of its writes, and any of them may fail. Whoever
// changes the document next names the revision they saw, before the host
// finished that save. It ends as if it had not stopped: nobody is told of a
// conflict, the file holds the draft and the next change, and history has each
// text that was replaced, once. A file that holds anything else stays as it is,
// a part of the draft included, and the conflict is shown. A file or folder that
// cannot be read is no answer: the save waits and keeps its text.
func TestAStoppedSaveEndsAsIfItHadNotStopped(t *testing.T) {
	const operation = "5a0e6b8c-3f0b-4c55-9a53-0d7c8f1f2a11"
	save := func(t *testing.T, f agentFixture, d *Document) error {
		_, err := f.service.Save(t.Context(), f.project, d.ID, "window", operation, "", 0, d.Revision)
		return err
	}
	for _, created := range []bool{false, true} {
		kind := map[bool]string{false: "changed file", true: "new file"}[created]
		prepare := func(t *testing.T) (agentFixture, *Document) { return stoppedDocument(t, created) }
		for _, step := range stoppedSaves(t, prepare, save) {
			for _, next := range []string{"the same save", "a new save", "another window's save", "a restart", "an agent's edit", "an agent's save"} {
				for _, file := range []string{"as the save left it", "another program's text", "a part of the draft", "unreadable for a while", "in an unreadable folder for a while"} {
					t.Run(kind+", "+step.name+", "+next+", "+file, func(t *testing.T) {
						t.Parallel()
						f, d := prepare(t)
						resume := step.stop(t, f)
						err := save(t, f, d)
						resume()
						left := f.stoppedSave(t, d, err)
						f.recorder.records = nil
						c := &stoppedCase{agentFixture: f, document: d, left: left, operation: operation, next: next, created: created}
						c.end(t, file)
					})
				}
			}
		}
	}
}

// stoppedCase is one stopped save and what comes after it.
type stoppedCase struct {
	agentFixture
	document        *Document
	left            stoppedSave
	operation, next string
	created         bool
}

const nextEdit = "agent\n"

func (c *stoppedCase) end(t *testing.T, file string) {
	t.Helper()
	path := filepath.Join(c.root, "a.txt")
	locked, open := "", os.FileMode(0)
	switch file {
	case "another program's text":
		c.write(t, "a.txt", "theirs\n")
	case "a part of the draft":
		c.write(t, "a.txt", stoppedDraft[:3])
	case "unreadable for a while":
		if _, err := os.Stat(path); err == nil {
			locked, open = path, 0o644
		}
	case "in an unreadable folder for a while":
		locked, open = c.root, 0o755
	}
	if locked != "" {
		testutil.FailErr(t, "lock", os.Chmod(locked, 0))
		t.Cleanup(func() { _ = os.Chmod(locked, open) })
	}
	if c.next == "a restart" {
		testutil.FailErr(t, "stop the service", c.service.Close(t.Context()))
		c.service = New(c.store, c.recorder, c.recorder.History, fixedRoots{p: c.project}, documentcore.New)
		closeServiceAtCleanup(t, c.service)
		testutil.FailErr(t, "recover at start", c.service.Recover(t.Context()))
	}
	if locked != "" {
		c.waits(t)
		testutil.FailErr(t, "unlock", os.Chmod(locked, open))
	}
	saved, err := c.proceed(t)
	if file == "another program's text" || file == "a part of the draft" {
		c.showsTheConflict(t, err)
		return
	}
	testutil.FailErr(t, "save again", err)
	c.endedOnce(t, saved)
}

// proceed is the next change of the document.
func (c *stoppedCase) proceed(t *testing.T) (*Document, error) {
	t.Helper()
	d := c.document
	client, operation := "window", c.operation
	switch c.next {
	case "an agent's edit":
		edit := agentEdit(d, stoppedDraft+nextEdit)
		edit.ReviewedRevision = d.Revision
		result, err := c.service.ApplyAgentEdit(t.Context(), edit)
		if err != nil {
			return nil, err
		}
		return result.Document, result.PublicationError
	case "an agent's save":
		if err := c.service.SaveForAgentOperation(t.Context(), c.project.ID, d.BranchID, d.RootID, d.Path, false, AgentCall{SessionID: "chat-1", ToolName: "command"}); err != nil {
			return nil, err
		}
		return c.store.Get(t.Context(), d.ID)
	case "a new save":
		operation = uuid.NewString()
	case "another window's save":
		client, operation = "window-2", uuid.NewString()
	}
	return c.service.Save(t.Context(), c.project, d.ID, client, operation, "", 0, d.Revision)
}

// waits checks a change of a file that gives no answer.
func (c *stoppedCase) waits(t *testing.T) {
	t.Helper()
	saved, err := c.proceed(t)
	if err == nil {
		t.Fatalf("a save of an unreadable file ended: %+v", saved)
	}
	if c.left.pending() && !errors.Is(err, ErrFileUnread) {
		t.Fatalf("the waiting save is reported as %v", err)
	}
	kept, err := c.store.Get(t.Context(), c.document.ID)
	testutil.FailErr(t, "read the document", err)
	if kept.Diverged || !kept.Dirty || !strings.HasPrefix(kept.Draft, stoppedDraft) {
		t.Fatalf("the text that waits is not shown as unsaved: %+v", kept)
	}
	if saves := c.saves(t); c.left.pending() && !slices.Equal(saves, c.left.Saves) {
		t.Fatalf("the unreadable file changed the saves from %q to %q", c.left.Saves, saves)
	}
	if len(c.recorder.records) != 0 {
		t.Fatalf("history took an unanswered save: %+v", c.recorder.records)
	}
}

// showsTheConflict checks a file that another program changed after the stop.
func (c *stoppedCase) showsTheConflict(t *testing.T, err error) {
	t.Helper()
	held := c.disk(t, "a.txt")
	kept, getErr := c.store.Get(t.Context(), c.document.ID)
	testutil.FailErr(t, "read the document", getErr)
	var changed *ExecutionConflict
	if !kept.Diverged && !errors.Is(err, projectsource.ErrSourceWriteConflict) && !errors.As(err, &changed) {
		t.Fatalf("the conflict is not shown: %+v, %v", kept, err)
	}
	if held == stoppedDraft || !strings.HasPrefix(kept.Draft, stoppedDraft) {
		t.Fatalf("file %q, draft %q", held, kept.Draft)
	}
	for _, record := range c.recorder.records {
		if string(record.After) == held || string(record.Before) == held {
			t.Fatalf("history took the other program's text for a save: %+v", record)
		}
	}
	if !c.created {
		// The text before is a version from when the document was opened.
		if versions := queryStrings(t, c.agentFixture, `SELECT content_sha256 FROM source_versions`); !slices.Contains(versions, textfile.SHA256([]byte("before\n"))) {
			t.Fatalf("history lost the text before the save: %q", versions)
		}
	}
}

// endedOnce checks that the file and history went through each text once.
func (c *stoppedCase) endedOnce(t *testing.T, saved *Document) {
	t.Helper()
	want := stoppedDraft
	if c.next == "an agent's edit" {
		want += nextEdit
	}
	if disk := c.disk(t, "a.txt"); disk != want || saved.Dirty || saved.Diverged || saved.Absent {
		t.Fatalf("file %q, document %+v", disk, saved)
	}
	replaced := "before\n"
	if c.created {
		replaced = ""
	}
	history := []string{replaced}
	for _, record := range c.recorder.records {
		if string(record.Before) == string(record.After) {
			continue
		}
		if last := history[len(history)-1]; string(record.Before) != last {
			t.Fatalf("history replaced %q, the file held %q", record.Before, last)
		}
		history = append(history, string(record.After))
	}
	texts := []string{replaced, want}
	if want != stoppedDraft && c.left.pending() {
		texts = []string{replaced, stoppedDraft, want}
	}
	if !slices.Equal(history, texts) {
		t.Fatalf("history went through %q, want %q", history, texts)
	}
}

// The text a save replaces is the text the file held when it was written, also
// when another program had changed the file for a moment.
func TestHistoryHoldsTheTextASaveReplaced(t *testing.T) {
	f, d := stoppedDocument(t, false)
	f.write(t, "a.txt", "theirs for a moment\n")
	f.service.SetBeforePublish(func(context.Context, *Document, *Mutation) { f.write(t, "a.txt", "before\n") })
	saved, err := f.service.Save(t.Context(), f.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
	testutil.FailErr(t, "save", err)
	if len(f.recorder.records) != 1 || string(f.recorder.records[0].Before) != "before\n" || saved.Diverged {
		t.Fatalf("history %+v, document %+v", f.recorder.records, saved)
	}
}

// failingRoots is a project whose record cannot be read.
type failingRoots struct{ err error }

func (r failingRoots) Get(context.Context, string) (*project.Project, error) { return nil, r.err }

// A store that does not answer says nothing about the file. The save keeps its
// text and its place, and no conflict is shown.
func TestAFailedLookNeverEndsASave(t *testing.T) {
	const operation = "0c1e63f4-55c7-4a59-8f67-90d3b1f0c7aa"
	// The save records its intent, then the write, then the change.
	for refused, status := range map[int]MutationStatus{2: MutationPrepared, 3: MutationFileApplied} {
		for _, atStart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, at start %v", status, atStart), func(t *testing.T) {
				f, d := stoppedDocument(t, false)
				save := func() error {
					_, err := f.service.Save(t.Context(), f.project, d.ID, "window", operation, "", 0, d.Revision)
					return err
				}
				refuseFrom, _, end := saveWrites(t, f, []string{"editor_mutations"})
				refuseFrom(refused)
				err := save()
				end()
				left := f.stoppedSave(t, d, err)
				if err == nil || !strings.HasPrefix(left.Saves[0], string(status)) {
					t.Fatalf("the save stopped at %+v", left)
				}
				failure := errors.New("the store does not answer")
				f.service.roots = failingRoots{failure}
				if atStart {
					err = f.service.Recover(t.Context())
				} else {
					err = save()
				}
				if !errors.Is(err, failure) {
					t.Fatalf("the failed look is reported as %v", err)
				}
				if now := f.stoppedSave(t, d, err); !reflect.DeepEqual(now, left) {
					t.Fatalf("the failed look changed %+v to %+v", left, now)
				}
				f.service.roots = fixedRoots{p: f.project}
				testutil.FailErr(t, "save when the store answers", save())
			})
		}
	}
}

// The host may finish the save of an agent's accepted edit before the agent
// repeats the edit or its program publishes the draft.
func TestAnAgentGoesOnFromTheSaveTheHostFinished(t *testing.T) {
	const operation = "7be2d1f0-9f0e-4f0e-8a43-2a1f6f0f6f3d"
	prepare := func(t *testing.T) (agentFixture, *Document) {
		f := newAgentFixture(t, map[string]string{"a.txt": "before\n"})
		return f, f.open(t, "a.txt")
	}
	edited := func(d *Document) AgentEdit {
		edit := agentEdit(d, stoppedDraft)
		edit.OperationID = operation
		return edit
	}
	save := func(t *testing.T, f agentFixture, d *Document) error {
		result, err := f.service.ApplyAgentEdit(t.Context(), edited(d))
		if err != nil {
			return err
		}
		return result.PublicationError
	}
	for _, step := range stoppedSaves(t, prepare, save) {
		if !step.left.pending() {
			continue // The edit was not accepted, or its save has ended.
		}
		for _, next := range []string{"the same edit", "a publication"} {
			t.Run(step.name+", "+next, func(t *testing.T) {
				f, d := prepare(t)
				edit := edited(d)
				resume := step.stop(t, f)
				if err := save(t, f, d); err == nil {
					t.Fatal("the save did not stop")
				}
				resume()
				if next == "the same edit" {
					result, err := f.service.ApplyAgentEdit(t.Context(), edit)
					testutil.FailErr(t, "repeat the edit", err)
					if !result.Saved || result.PublicationError != nil {
						t.Fatalf("the repeated edit = %+v", result)
					}
				} else {
					published := 0
					testutil.FailErr(t, "publish drafts", f.service.VisitAgentPublications(t.Context(), f.project.ID, d.BranchID, edit.SessionID, edit.Turn, "call-2",
						func(_ DocumentPathState, load func(context.Context) (*Document, func(context.Context) (*Document, error), error)) error {
							_, publish, err := load(t.Context())
							if err != nil {
								return err
							}
							published++
							_, err = publish(t.Context())
							return err
						}))
					if published != 1 {
						t.Fatalf("offered %d drafts", published)
					}
				}
				saved, err := f.store.Get(t.Context(), d.ID)
				testutil.FailErr(t, "read the document", err)
				if saved.Dirty || saved.Diverged || f.disk(t, "a.txt") != stoppedDraft {
					t.Fatalf("document %+v, file %q", saved, f.disk(t, "a.txt"))
				}
			})
		}
	}
}

// Only text the caller has not seen is a conflict: a save goes on after other
// saves of the text it contains, and stops at text typed or imported later.
func TestASaveConflictsOnlyWithTextItsCallerHasNotSeen(t *testing.T) {
	for _, between := range []string{"nothing", "saves", "typing and its save", "an outside change"} {
		t.Run(between, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "before\n"})
			d := f.open(t, "a.txt")
			typed := func(text string) {
				current, err := f.store.Get(t.Context(), d.ID)
				testutil.FailErr(t, "read the document", err)
				d, err = f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
					DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: current.Revision}, Content: text, EOL: "lf"})
				testutil.FailErr(t, "type", err)
			}
			save := func(operation string, revision int64) error {
				_, err := f.service.Save(t.Context(), f.project, d.ID, "window", operation, "", 0, revision)
				return err
			}
			typed("one\n")
			earlier := d.Revision
			first, err := f.service.PinSave(t.Context(), f.project.ID, d.ID, "window", uuid.NewString())
			testutil.FailErr(t, "reserve the earlier text", err)
			typed("two\n")
			operation := uuid.NewString()
			pin, err := f.service.PinSave(t.Context(), f.project.ID, d.ID, "window", operation)
			testutil.FailErr(t, "reserve the save", err)
			conflict := false
			switch between {
			case "saves":
				if first.Revision != earlier {
					t.Fatalf("reserved revision %d, want %d", first.Revision, earlier)
				}
				testutil.FailErr(t, "save the earlier text", save(uuid.NewString(), earlier))
				testutil.FailErr(t, "save the same text", save(uuid.NewString(), pin.Revision))
			case "typing and its save":
				typed("three\n")
				testutil.FailErr(t, "save the later text", save(uuid.NewString(), d.Revision))
				conflict = true
			case "an outside change":
				f.write(t, "a.txt", "theirs\n")
				_, err := f.service.ObserveDisk(t.Context(), f.project, d.ID, "window")
				testutil.FailErr(t, "import the outside change", err)
				conflict = true
			}
			held := f.disk(t, "a.txt")
			err = save(operation, pin.Revision)
			if conflict {
				if !errors.Is(err, ErrRevisionConflict) || f.disk(t, "a.txt") != held {
					t.Fatalf("a save went over unseen text: %v, file %q", err, f.disk(t, "a.txt"))
				}
				return
			}
			testutil.FailErr(t, "save", err)
			if got := f.disk(t, "a.txt"); got != "two\n" {
				t.Fatalf("file %q", got)
			}
		})
	}
}

// An edit of several documents holds all of their files or none.
func TestAnEditOfSeveralDocumentsHoldsAllFilesOrNone(t *testing.T) {
	names := []string{"a.txt", "b.txt"}
	for _, busy := range names {
		t.Run(busy+" is busy", func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "before\n", "b.txt": "before\n"})
			mutations := projectsource.NewSourceMutationService(f.store.db, f.recorder.Store)
			f.service.SetSourceMutations(mutations)
			paths := mutations.Paths
			var edits []AgentEdit
			for _, name := range names {
				edits = append(edits, agentEdit(f.open(t, name), "after\n"))
			}
			release, err := paths.ReserveSourcePath(f.root, busy)
			testutil.FailErr(t, "hold "+busy, err)
			if _, err := f.service.applyAgentEdits(t.Context(), edits); !errors.Is(err, projectsource.ErrSourceBusy) {
				t.Fatalf("an edit went past the operation that holds %s: %v", busy, err)
			}
			for _, name := range names {
				if name != busy {
					free, err := paths.ReserveSourcePath(f.root, name)
					testutil.FailErr(t, "the edit let go of "+name, err)
					free()
				}
			}
			done := make(chan error, len(names))
			for i := range names {
				batch := []AgentEdit{edits[i], edits[1-i]}
				go func() {
					_, err := f.service.ApplyAgentEdits(t.Context(), batch)
					done <- err
				}()
			}
			release()
			for range names {
				testutil.FailErr(t, "the same edit in either order", <-done)
			}
			for _, name := range names {
				if got := f.disk(t, name); got != "after\n" {
					t.Fatalf("%s holds %q", name, got)
				}
			}
		})
	}
}
