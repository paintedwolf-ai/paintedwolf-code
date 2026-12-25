package editordoc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

// movedFile is a document with unsaved text whose file a person moves from
// a.txt to b.txt.
type movedFile struct {
	agentFixture
	mutations *projectsource.SourceMutationService
	document  *Document
	seen      *Document
}

func newMovedFile(t *testing.T) *movedFile {
	t.Helper()
	f := &movedFile{agentFixture: newAgentFixture(t, map[string]string{"a.txt": "before\n", "other.txt": "before\n"})}
	f.mutations = projectsource.NewSourceMutationService(f.store.db, f.recorder.Store)
	f.service.SetSourceMutations(f.mutations)
	d := f.open(t, "a.txt")
	d, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: "draft\n", EOL: "lf"})
	testutil.FailErr(t, "type", err)
	f.document = d
	return f
}

func (f *movedFile) move(ctx context.Context) error {
	_, err := f.mutations.Rename(ctx, uuid.NewString(), f.project, projectsource.SourceRenameRequest{RootID: f.rootID, From: "a.txt", To: "b.txt"})
	return err
}

// stopMove ends a move with a panic before it changes a file.
func (f *movedFile) stopMove(t *testing.T) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("the move did not stop")
		}
	}()
	_ = f.move(projectsource.WithSourceEffect(t.Context(), func() error { panic("stopped") }))
}

// A document's file may be moved while its text is unsaved, and the move may
// stop anywhere. The next change of the document ends the move, or follows it,
// and lands in the file where it then is. Nobody is told of a conflict.
func TestAChangeEndsTheMoveOfItsFileAndFollowsIt(t *testing.T) {
	moves := map[string]struct {
		run  func(*testing.T, *movedFile)
		path string
	}{
		"stopped before it changed the file": {func(t *testing.T, f *movedFile) { f.stopMove(t) }, "a.txt"},
		"stopped before it was recorded": {func(t *testing.T, f *movedFile) {
			_, err := f.store.db.ExecContext(t.Context(), `CREATE TRIGGER stop_move BEFORE UPDATE ON source_mutations WHEN NEW.status='committed' BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
			testutil.FailErr(t, "stop the move", err)
			if err := f.move(t.Context()); err == nil {
				t.Fatal("the move did not stop")
			}
			_, err = f.store.db.ExecContext(t.Context(), `DROP TRIGGER stop_move`)
			testutil.FailErr(t, "let the move go on", err)
		}, "b.txt"},
		"done": {func(t *testing.T, f *movedFile) { testutil.FailErr(t, "move", f.move(t.Context())) }, "b.txt"},
		"done after a save stopped": {func(t *testing.T, f *movedFile) {
			// The save records its intent, and the record of its write is refused.
			refuseFrom, _, resume := saveWrites(t, f.agentFixture, []string{"editor_mutations"})
			refuseFrom(2)
			if _, err := f.service.Save(t.Context(), f.project, f.document.ID, "window", uuid.NewString(), "", 0, f.document.Revision); err == nil {
				t.Fatal("the save did not stop")
			}
			resume()
			testutil.FailErr(t, "move", f.move(t.Context()))
		}, "b.txt"},
	}
	changes := map[string]func(*testing.T, *movedFile) (string, error){
		"a save": func(t *testing.T, f *movedFile) (string, error) {
			_, err := f.service.Save(t.Context(), f.project, f.document.ID, "window", uuid.NewString(), "", 0, f.document.Revision)
			return "draft\n", err
		},
		"a reserved save": func(t *testing.T, f *movedFile) (string, error) {
			operation := uuid.NewString()
			pinned, err := f.service.PinSave(t.Context(), f.project.ID, f.document.ID, "window", operation)
			testutil.FailErr(t, "reserve the save", err)
			_, err = f.service.Save(t.Context(), f.project, f.document.ID, "window", operation, "", 0, pinned.Revision)
			return "draft\n", err
		},
		"an agent's edit": func(t *testing.T, f *movedFile) (string, error) {
			edit := agentEdit(f.document, "draft\nagent\n")
			edit.ReviewedRevision = f.document.Revision
			result, err := f.service.ApplyAgentEdit(t.Context(), edit)
			if err == nil {
				err = result.PublicationError
			}
			return "draft\nagent\n", err
		},
	}
	for state, move := range moves {
		for name, change := range changes {
			for _, restart := range []bool{false, true} {
				t.Run(state+", "+name+map[bool]string{true: " after a restart"}[restart], func(t *testing.T) {
					f := newMovedFile(t)
					move.run(t, f)
					if restart {
						testutil.FailErr(t, "stop the service", f.service.Close(t.Context()))
						f.service = New(f.store, f.recorder, f.recorder.History, fixedRoots{p: f.project}, documentcore.New)
						closeServiceAtCleanup(t, f.service)
						f.service.SetSourceMutations(f.mutations)
						testutil.FailErr(t, "recover file operations", f.mutations.Recover(t.Context()))
						testutil.FailErr(t, "recover documents", f.service.Recover(t.Context()))
					}
					want, err := change(t, f)
					testutil.FailErr(t, "change the document", err)
					d, err := f.store.Get(t.Context(), f.document.ID)
					testutil.FailErr(t, "read the document", err)
					if d.Path != move.path || d.Dirty || d.Diverged || f.disk(t, move.path) != want {
						t.Fatalf("the change is not in %s: %+v", move.path, d)
					}
					for _, gone := range []string{"a.txt", "b.txt"} {
						if _, err := os.Lstat(filepath.Join(f.root, gone)); gone != move.path && !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("%s holds a second copy: %v", gone, err)
						}
					}
				})
			}
		}
	}
}

// A save that meets a running move waits for its end and lands where the file went.
func TestASaveWaitsForTheRunningMoveOfItsFile(t *testing.T) {
	f := newMovedFile(t)
	running, resume := make(chan struct{}), make(chan struct{})
	moved := make(chan error, 1)
	go func() {
		moved <- f.move(projectsource.WithSourceEffect(t.Context(), func() error { close(running); <-resume; return nil }))
	}()
	<-running
	saved := make(chan error, 1)
	go func() {
		_, err := f.service.Save(t.Context(), f.project, f.document.ID, "window", uuid.NewString(), "", 0, f.document.Revision)
		saved <- err
	}()
	close(resume)
	testutil.FailErr(t, "move", <-moved)
	testutil.FailErr(t, "save", <-saved)
	if got := f.disk(t, "b.txt"); got != "draft\n" {
		t.Fatalf("b.txt holds %q", got)
	}
}

// A move with a part done needs a person. Until then every change says so and
// the text stays in the document.
func TestAPartlyDoneMoveIsNamedAndTheTextIsKept(t *testing.T) {
	f := newMovedFile(t)
	f.stopMove(t)
	_, err := f.store.db.ExecContext(t.Context(), `UPDATE source_mutations SET status=?, plan_json=json_set(plan_json,'$.hold_started',json('true'))`, projectsource.SourceMutationFailed)
	testutil.FailErr(t, "leave a part of the move", err)
	for name, change := range waitingChanges() {
		var unfinished *projectsource.UnfinishedOperationError
		if err := change(t.Context(), f, t); !errors.As(err, &unfinished) || unfinished.Path != "a.txt" {
			t.Fatalf("%s reports %v", name, err)
		}
	}
	d, err := f.store.Get(t.Context(), f.document.ID)
	testutil.FailErr(t, "read the document", err)
	if d.Draft != "draft\n" || !d.Dirty || f.disk(t, "a.txt") != "before\n" {
		t.Fatalf("the text is not kept as unsaved: %+v", d)
	}
}

// waitingChanges are the entrances that wait for the file of a.txt.
func waitingChanges() map[string]func(context.Context, *movedFile, *testing.T) error {
	edits := func(f *movedFile, t *testing.T) []AgentEdit {
		if f.seen == nil {
			f.seen = f.open(t, "other.txt")
		}
		first := agentEdit(f.document, "draft\nagent\n")
		first.ReviewedRevision = f.document.Revision
		return []AgentEdit{first, agentEdit(f.seen, "agent\n")}
	}
	return map[string]func(context.Context, *movedFile, *testing.T) error{
		"a save": func(ctx context.Context, f *movedFile, _ *testing.T) error {
			_, err := f.service.Save(ctx, f.project, f.document.ID, "window", uuid.NewString(), "", 0, f.document.Revision)
			return err
		},
		"an agent's edit": func(ctx context.Context, f *movedFile, t *testing.T) error {
			_, err := f.service.ApplyAgentEdit(ctx, edits(f, t)[0])
			return err
		},
		"an agent's edit of two files": func(ctx context.Context, f *movedFile, t *testing.T) error {
			_, err := f.service.ApplyAgentEdits(ctx, edits(f, t))
			return err
		},
		"an agent's save": func(ctx context.Context, f *movedFile, _ *testing.T) error {
			err := f.service.SaveForAgentOperation(ctx, f.project.ID, f.document.BranchID, f.rootID, "a.txt", false, AgentCall{SessionID: "chat-1", ToolName: "command"})
			var failed *PublicationFailure
			if errors.As(err, &failed) {
				return failed.Err
			}
			return err
		},
	}
}

// A stopped move whose file another operation holds is finished when that
// operation lets go, for whoever opens or changes the document.
func TestAStoppedMoveIsFinishedOnceItsFileIsFree(t *testing.T) {
	entrances := waitingChanges()
	entrances["opening the path"] = func(ctx context.Context, f *movedFile, _ *testing.T) error {
		_, err := f.service.Open(ctx, f.project, "a.txt", f.rootID, "", "window", nil)
		return err
	}
	entrances["opening the document"] = func(ctx context.Context, f *movedFile, _ *testing.T) error {
		_, err := f.service.OpenByID(ctx, f.project.ID, f.document.ID, "", "window", nil)
		return err
	}
	for name, enter := range entrances {
		t.Run(name, func(t *testing.T) {
			f := newMovedFile(t)
			f.seen = f.open(t, "other.txt")
			f.stopMove(t)
			release, err := f.mutations.Paths.ReserveSourcePath(f.root, "a.txt")
			testutil.FailErr(t, "hold the file", err)
			entered := make(chan error, 1)
			go func() { entered <- enter(t.Context(), f, t) }()
			_, err = f.service.Save(t.Context(), f.project, f.seen.ID, "window", uuid.NewString(), "", 0, f.seen.Revision)
			testutil.FailErr(t, "save another document meanwhile", err)
			release()
			testutil.FailErr(t, "go on once the file is free", <-entered)
		})
	}
}

// A change waits for its file until the operation that holds it ends, however it
// ends, or until its own request or the app does. While it waits it holds
// nothing: people type in the same document and others save theirs.
func TestAWaitForAFileEndsAndHoldsNothing(t *testing.T) {
	hold := func(t *testing.T, f *movedFile) (running <-chan struct{}, end func(error)) {
		started, stop := make(chan struct{}), make(chan error)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = recover() }()
			_ = f.move(projectsource.WithSourceEffect(context.WithoutCancel(t.Context()), func() error {
				close(started)
				if err := <-stop; err != nil {
					return err
				}
				panic("the holder stopped")
			}))
		}()
		return started, func(err error) { stop <- err; <-done }
	}
	for name, change := range waitingChanges() {
		for _, event := range []string{"the operation fails", "the holder panics", "the request ends", "the app closes"} {
			t.Run(name+", "+event, func(t *testing.T) {
				f := newMovedFile(t)
				f.seen = f.open(t, "other.txt")
				running, end := hold(t, f)
				<-running
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				changed := make(chan error, 1)
				go func() { changed <- change(ctx, f, t) }()
				_, err := f.service.Save(t.Context(), f.project, f.seen.ID, "window", uuid.NewString(), "", 0, f.seen.Revision)
				testutil.FailErr(t, "save another document meanwhile", err)
				_, err = f.service.PinSave(t.Context(), f.project.ID, f.document.ID, "window", uuid.NewString())
				testutil.FailErr(t, "use the same document meanwhile", err)
				switch event {
				case "the operation fails":
					end(errors.New("the disk refused"))
					testutil.FailErr(t, "go on once the file is free", <-changed)
				case "the holder panics":
					end(nil)
					testutil.FailErr(t, "go on once the file is free", <-changed)
				case "the request ends":
					cancel()
					if err := <-changed; !errors.Is(err, context.Canceled) {
						t.Fatalf("the wait outlived its request: %v", err)
					}
					end(nil)
				case "the app closes":
					testutil.FailErr(t, "close the app", f.service.Close(t.Context()))
					if err := <-changed; err == nil {
						t.Fatal("a change landed in a held file")
					}
					end(nil)
				}
			})
		}
	}
}

// A store may hold several unfinished saves of one document. They end in the
// order they were made. One that was made on another base than the file has now
// changes nothing: its text stays in the document, shown as unsaved and as
// different from the file.
func TestSeveralUnfinishedSavesEndInTheirOrder(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, follows := range []bool{false, true} {
			t.Run(map[bool]string{false: "a new save", true: "a restart"}[restart]+map[bool]string{true: ", on each other's base"}[follows], func(t *testing.T) {
				f := newAgentFixture(t, map[string]string{"a.txt": "before\n"})
				d := f.open(t, "a.txt")
				for _, text := range []string{"first\n", "second\n"} {
					var err error
					d, err = f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
						DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: text, EOL: "lf"})
					testutil.FailErr(t, "type "+text, err)
					d, err = f.store.Get(t.Context(), d.ID)
					testutil.FailErr(t, "read the draft", err)
					testutil.FailErr(t, "project the draft", f.service.replicaProjection(t.Context(), d, nil))
					m, err := f.service.prepareSaveMutation(t.Context(), d, uuid.NewString(), saveActor{Origin: "user", ClientID: "window"})
					testutil.FailErr(t, "prepare the save", err)
					if follows && text == "second\n" {
						m.ExpectedSHA256, m.BeforeBytes = textfile.SHA256([]byte("first\n")), []byte("first\n")
					}
					testutil.FailErr(t, "leave the save unfinished", f.store.InsertMutation(t.Context(), m))
				}
				if restart {
					testutil.FailErr(t, "recover", f.service.Recover(t.Context()))
				} else {
					_, err := f.service.Save(t.Context(), f.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
					if follows {
						testutil.FailErr(t, "save", err)
					} else if err == nil {
						t.Fatal("a save hid that an earlier one ended without reaching the file")
					}
				}
				d, err := f.store.Get(t.Context(), d.ID)
				testutil.FailErr(t, "read the document", err)
				want := "first\n"
				if follows {
					want = "second\n"
				}
				if got := f.disk(t, "a.txt"); got != want || d.Draft != "second\n" || d.Dirty == follows || d.Diverged == follows {
					t.Fatalf("file %q, document %+v", got, d)
				}
				pending, err := f.store.PendingMutations(t.Context(), d.ID)
				if err != nil || len(pending) != 0 {
					t.Fatalf("%d saves are still unfinished: %v", len(pending), err)
				}
			})
		}
	}
}
