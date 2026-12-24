package editordoc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/projectsource"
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

// A save may stop at any of its steps. Whoever changes the document next names
// the revision they saw, before the host finished that save. It ends as if it
// had not stopped: nobody is told of a conflict, the file holds the draft and
// the next change, and history has each text that was replaced, once. A file that holds anything else stays as it is, a part of the
// draft included. A file that cannot be read is no answer: the save waits.
func TestAStoppedSaveEndsAsIfItHadNotStopped(t *testing.T) {
	const before, draft, added = "before\n", "draft\n", "agent\n"
	foreign := map[string]string{"another program's text": "theirs\n", "a part of the draft": draft[:3]}
	for step, stop := range saveSteps() {
		for _, created := range []bool{false, true} {
			for _, next := range []string{"the same save", "a new save", "a restart", "an agent's edit", "an agent's save"} {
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
						want := draft
						if next == "an agent's edit" {
							want += added
						}
						proceed := func() (*Document, error) {
							switch next {
							case "an agent's edit":
								edit := agentEdit(d, want)
								edit.ReviewedRevision = d.Revision
								result, err := f.service.ApplyAgentEdit(t.Context(), edit)
								if err != nil {
									return nil, err
								}
								return result.Document, result.PublicationError
							case "an agent's save":
								if err := f.service.SaveForAgentOperation(t.Context(), f.project.ID, d.BranchID, d.RootID, d.Path, false, AgentCall{SessionID: "chat-1", ToolName: "command"}); err != nil {
									return nil, err
								}
								return f.store.Get(t.Context(), d.ID)
							case "a new save":
								operation = uuid.NewString()
							}
							return save(t.Context())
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
							if step != "recording the intent" && !errors.Is(err, ErrFileUnread) {
								t.Fatalf("the waiting save is reported as %v", err)
							}
							if kept, err := f.store.Get(t.Context(), d.ID); err != nil || !kept.Dirty || kept.Draft != draft {
								t.Fatalf("the text that waits is not shown as unsaved: %+v, %v", kept, err)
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
							if disk := f.disk(t, "a.txt"); disk != text || !strings.HasPrefix(kept.Draft, draft) {
								t.Fatalf("file %q, draft %q", disk, kept.Draft)
							}
							return
						}
						testutil.FailErr(t, "save again", err)
						if disk := f.disk(t, "a.txt"); disk != want || saved.Dirty || saved.Diverged || saved.Absent {
							t.Fatalf("file %q, document %+v", disk, saved)
						}
						replaced := before
						if created {
							replaced = ""
						}
						history := []string{replaced}
						for _, record := range f.recorder.records {
							if string(record.Before) == string(record.After) {
								continue
							}
							if last := history[len(history)-1]; string(record.Before) != last {
								t.Fatalf("history replaced %q, the file held %q", record.Before, last)
							}
							history = append(history, string(record.After))
						}
						texts := []string{replaced, draft}
						if want != draft && step == "recording the intent" {
							texts = []string{replaced, want}
						} else if want != draft {
							texts = append(texts, want)
						}
						if !slices.Equal(history, texts) {
							t.Fatalf("history went through %q, want %q", history, texts)
						}
					})
				}
			}
		}
	}
}

// The host may finish the save of an agent's accepted edit before the agent
// repeats the edit or its program publishes the draft.
func TestAnAgentGoesOnFromTheSaveTheHostFinished(t *testing.T) {
	const text = "agent\n"
	for step, stop := range saveSteps() {
		if step == "recording the intent" {
			continue // The edit is accepted together with its intent.
		}
		for _, next := range []string{"the same edit", "a publication"} {
			t.Run(step+", "+next, func(t *testing.T) {
				f := newAgentFixture(t, map[string]string{"a.txt": "before\n"})
				d := f.open(t, "a.txt")
				edit := agentEdit(d, text)
				ctx, resume := stop(t, f)
				if result, err := f.service.ApplyAgentEdit(ctx, edit); err == nil && result.Saved {
					t.Fatalf("the save did not stop: %+v", result)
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
				if saved.Dirty || saved.Diverged || f.disk(t, "a.txt") != text {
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
