package editordoc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

// saveSteps stop a save at each of its steps. Each returns the context to save
// with and the way to let the next save through.
func saveSteps() map[string]func(*testing.T, agentFixture) (context.Context, func()) {
	journal := func(event, status string) func(*testing.T, agentFixture) (context.Context, func()) {
		return func(t *testing.T, f agentFixture) (context.Context, func()) {
			_, err := f.store.db.ExecContext(t.Context(), `CREATE TRIGGER stop_save BEFORE `+event+` ON editor_mutations WHEN NEW.status='`+status+`' BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
			testutil.FailErr(t, "stop the save at "+status, err)
			return t.Context(), func() {
				_, err := f.store.db.ExecContext(t.Context(), `DROP TRIGGER stop_save`)
				testutil.FailErr(t, "let the save go on", err)
			}
		}
	}
	recordTheWrite := journal("UPDATE", string(MutationFileApplied))
	return map[string]func(*testing.T, agentFixture) (context.Context, func()){
		"recording the intent": journal("INSERT", string(MutationPrepared)),
		"writing the file": func(t *testing.T, f agentFixture) (context.Context, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			f.service.beforePublish = func(context.Context, *Document, *Mutation) { cancel() }
			return ctx, func() { f.service.beforePublish = nil }
		},
		"syncing the folder": func(t *testing.T, f agentFixture) (context.Context, func()) {
			f.service.afterPublish = func() error { return errors.New("the folder cannot be synced") }
			ctx, resume := recordTheWrite(t, f)
			return ctx, func() { f.service.afterPublish = nil; resume() }
		},
		"recording the write":  recordTheWrite,
		"recording the change": journal("UPDATE", string(MutationComplete)),
	}
}

// A save may stop at any of its steps. Whether the same save is repeated, the
// document is saved anew, or the app starts again in between, it ends as if it
// had not stopped: the file holds the draft, and history has the text the save
// replaced, once. A file that holds anything else stays as it is, a part of the
// draft included. A file that cannot be read is no answer: the save waits.
func TestAStoppedSaveEndsAsIfItHadNotStopped(t *testing.T) {
	const before, draft = "before\n", "draft\n"
	foreign := map[string]string{"another program's text": "theirs\n", "a part of the draft": draft[:3]}
	for step, stop := range saveSteps() {
		for _, created := range []bool{false, true} {
			for _, next := range []string{"the same save", "a new save", "a restart"} {
				for _, file := range []string{"as the save left it", "another program's text", "a part of the draft", "unreadable for a while"} {
					name := step + ", " + next + ", " + file
					if created {
						name += ", new file"
					}
					t.Run(name, func(t *testing.T) {
						f := newAgentFixture(t, map[string]string{"a.txt": before})
						path := filepath.Join(f.root, "a.txt")
						d := f.open(t, "a.txt")
						if created {
							testutil.FailErr(t, "remove the file", os.Remove(path))
							_, err := f.service.ObserveDisk(t.Context(), f.project, d.ID, "window")
							testutil.FailErr(t, "observe the removal", err)
							d, err = f.store.Get(t.Context(), d.ID)
							testutil.FailErr(t, "read the document", err)
						}
						d, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
							DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: draft, EOL: "lf"})
						testutil.FailErr(t, "type", err)
						operation := uuid.NewString()
						save := func(ctx context.Context) (*Document, error) {
							return f.service.Save(ctx, f.project, d.ID, "window", operation, "", 0, d.Revision)
						}

						ctx, resume := stop(t, f)
						if saved, err := save(ctx); err == nil {
							t.Fatalf("the save did not stop: %+v", saved)
						}
						resume()
						f.recorder.records = nil
						proceed := func() (*Document, error) {
							if next != "a new save" {
								return save(t.Context())
							}
							operation = uuid.NewString()
							saved, err := save(t.Context())
							if errors.Is(err, ErrRevisionConflict) {
								// Finishing the earlier save moved the document on.
								d, err = f.store.Get(t.Context(), d.ID)
								testutil.FailErr(t, "read the document", err)
								operation = uuid.NewString()
								saved, err = save(t.Context())
							}
							return saved, err
						}
						text, isForeign := foreign[file]
						if isForeign {
							f.write(t, "a.txt", text)
						}
						unreadable := false
						if file == "unreadable for a while" {
							_, statErr := os.Stat(path)
							unreadable = statErr == nil
						}
						if unreadable {
							testutil.FailErr(t, "lock the file", os.Chmod(path, 0))
						}
						if next == "a restart" {
							testutil.FailErr(t, "stop the service", f.service.Close(t.Context()))
							f.service = New(f.store, f.recorder, f.recorder.History, fixedRoots{p: f.project}, documentcore.New)
							closeServiceAtCleanup(t, f.service)
							testutil.FailErr(t, "recover at start", f.service.Recover(t.Context()))
						}
						if unreadable {
							saved, err := proceed()
							if err == nil {
								t.Fatalf("a save of an unreadable file ended: %+v", saved)
							}
							if len(f.recorder.records) != 0 {
								t.Fatalf("history took an unanswered save: %+v", f.recorder.records)
							}
							testutil.FailErr(t, "unlock the file", os.Chmod(path, 0o644))
						}
						saved, err := proceed()

						if isForeign {
							if err == nil && !saved.Diverged {
								t.Fatalf("the save hides what the file holds: %+v", saved)
							}
							kept, getErr := f.store.Get(t.Context(), d.ID)
							testutil.FailErr(t, "read the draft", getErr)
							if disk := f.disk(t, "a.txt"); disk != text || kept.Draft != draft {
								t.Fatalf("file %q, draft %q", disk, kept.Draft)
							}
							return
						}
						testutil.FailErr(t, "save again", err)
						if disk := f.disk(t, "a.txt"); disk != draft || saved.Dirty || saved.Diverged || saved.Absent {
							t.Fatalf("file %q, document %+v", disk, saved)
						}
						replaced := before
						if created {
							replaced = ""
						}
						changes := 0
						for _, record := range f.recorder.records {
							if string(record.Before) == string(record.After) {
								continue
							}
							changes++
							if string(record.Before) != replaced || string(record.After) != draft {
								t.Fatalf("history replaced %q with %q, want %q with %q", record.Before, record.After, replaced, draft)
							}
						}
						if changes != 1 {
							t.Fatalf("history has %d changes: %+v", changes, f.recorder.records)
						}
					})
				}
			}
		}
	}
}
