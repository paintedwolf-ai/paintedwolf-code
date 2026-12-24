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

// A save may stop at any of its steps, and another program may then write to
// the file. Whether the save is repeated, or recovered at the next start and
// then repeated, it ends as if it had not stopped: the file holds the draft and
// history the text the save replaced, once. Another program's text stays.
func TestAStoppedSaveEndsAsIfItHadNotStopped(t *testing.T) {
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
	steps := map[string]func(*testing.T, agentFixture) (context.Context, func()){
		"recording the intent": journal("INSERT", string(MutationPrepared)),
		"writing the file": func(t *testing.T, f agentFixture) (context.Context, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			f.service.beforePublish = func(context.Context, *Document, *Mutation) { cancel() }
			return ctx, func() { f.service.beforePublish = nil }
		},
		"recording the write":  journal("UPDATE", string(MutationFileApplied)),
		"recording the change": journal("UPDATE", string(MutationComplete)),
	}
	const before, draft, theirs = "before\n", "draft\n", "theirs\n"
	for step, stop := range steps {
		for _, created := range []bool{false, true} {
			for _, restarted := range []bool{false, true} {
				for _, changed := range []bool{false, true} {
					name := step
					for label, on := range map[string]bool{", new file": created, ", restarted": restarted, ", file changed": changed} {
						if on {
							name += label
						}
					}
					t.Run(name, func(t *testing.T) {
						f := newAgentFixture(t, map[string]string{"a.txt": before})
						d := f.open(t, "a.txt")
						if created {
							testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(f.root, "a.txt")))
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
						if changed {
							f.write(t, "a.txt", theirs)
						}
						f.recorder.records = nil
						if restarted {
							testutil.FailErr(t, "stop the service", f.service.Close(t.Context()))
							f.service = New(f.store, f.recorder, f.recorder.History, fixedRoots{p: f.project}, documentcore.New)
							closeServiceAtCleanup(t, f.service)
							testutil.FailErr(t, "recover at start", f.service.Recover(t.Context()))
						}
						saved, err := save(t.Context())

						if changed {
							if err == nil && !saved.Diverged {
								t.Fatalf("the save hides another program's text: %+v", saved)
							}
							kept, getErr := f.store.Get(t.Context(), d.ID)
							testutil.FailErr(t, "read the draft", getErr)
							if disk := f.disk(t, "a.txt"); disk != theirs || kept.Draft != draft {
								t.Fatalf("file %q, draft %q", disk, kept.Draft)
							}
							return
						}
						testutil.FailErr(t, "repeat the save", err)
						if disk := f.disk(t, "a.txt"); disk != draft || saved.Dirty || saved.Diverged || saved.Absent {
							t.Fatalf("file %q, document %+v", disk, saved)
						}
						if len(f.recorder.records) != 1 {
							t.Fatalf("history has %d changes: %+v", len(f.recorder.records), f.recorder.records)
						}
						replaced := before
						if created {
							replaced = ""
						}
						if record := f.recorder.records[0]; string(record.Before) != replaced || string(record.After) != draft {
							t.Fatalf("history replaced %q with %q, want %q with %q", record.Before, record.After, replaced, draft)
						}
					})
				}
			}
		}
	}
}

// A write can report a failure after its bytes are in place, for example when
// the folder cannot be synced. The save then counts as made: it is recorded
// once, with the text it replaced.
func TestAWriteThatFailsAfterItLandedIsASave(t *testing.T) {
	for name, replaced := range map[string]string{"new file": "", "existing file": "before\n"} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "before\n"})
			d := f.open(t, "a.txt")
			if replaced == "" {
				testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(f.root, "a.txt")))
				_, err := f.service.ObserveDisk(t.Context(), f.project, d.ID, "window")
				testutil.FailErr(t, "observe the removal", err)
				d, err = f.store.Get(t.Context(), d.ID)
				testutil.FailErr(t, "read the document", err)
			}
			d, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
				DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: "draft\n", EOL: "lf"})
			testutil.FailErr(t, "type", err)
			f.service.afterPublish = func() error { return errors.New("sync the folder") }

			saved, err := f.service.Save(t.Context(), f.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
			testutil.FailErr(t, "save", err)
			if disk := f.disk(t, "a.txt"); disk != "draft\n" || saved.Dirty || saved.Diverged || saved.Absent {
				t.Fatalf("file %q, document %+v", disk, saved)
			}
			if len(f.recorder.records) != 1 || string(f.recorder.records[0].Before) != replaced || string(f.recorder.records[0].After) != "draft\n" {
				t.Fatalf("history %+v, want %q replaced once", f.recorder.records, replaced)
			}
		})
	}
}
