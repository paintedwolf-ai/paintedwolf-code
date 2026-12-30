package editordoc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
)

func pinnedEdit(document *Document, content string) AgentEdit {
	in := agentEdit(document, content)
	in.ToolName = "write"
	in.Pin = &ExecutionPin{Revision: document.Revision, DiskSHA256: document.BaseSHA256, Absent: document.Absent}
	return in
}

func TestPinnedEditPublishesWithoutAgentReadAtCapturedRevision(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"config.json": "{\"a\":1}\n"})
	document := f.open(t, "config.json")
	result, err := f.service.ApplyAgentEdit(t.Context(), pinnedEdit(document, "{\"a\":2}\n"))
	testutil.FailErr(t, "apply pinned edit", err)
	if !result.Saved || f.disk(t, "config.json") != "{\"a\":2}\n" {
		t.Fatalf("result=%+v disk=%q", result, f.disk(t, "config.json"))
	}
	if reads := f.service.FreezeAgentReads(f.project.ID, "chat-1"); len(reads) != 0 {
		t.Fatalf("pinned edit seeded read bases: %+v", reads)
	}
}

// Typing after a program's capture is anchored with its change, as for a
// conversational edit, and the save publishes both.
func TestPinnedEditMergesTypingAfterCapture(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
	document := f.open(t, "a.txt")
	// The capture retains its revision, as a program's destination capture does.
	captured, err := f.service.Pin(t.Context(), f.project.ID, document.ID, document.Revision)
	testutil.FailErr(t, "retain captured revision", err)
	edit := pinnedEdit(captured, "ONE\ntwo\nthree\n")
	_, err = f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision}, Content: "one\ntwo\nthree\nhuman\n", EOL: "lf"})
	testutil.FailErr(t, "type after capture", err)
	previews, err := f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit})
	testutil.FailErr(t, "preview anchored edit", err)
	if previews[0].After != "ONE\ntwo\nthree\nhuman\n" {
		t.Fatalf("preview = %q", previews[0].After)
	}
	edit.ReviewedRevision = previews[0].Before.Revision
	result, err := f.service.ApplyAgentEdit(t.Context(), edit)
	testutil.FailErr(t, "apply anchored edit", err)
	if !result.Saved || f.disk(t, "a.txt") != "ONE\ntwo\nthree\nhuman\n" {
		t.Fatalf("result=%+v disk=%q", result, f.disk(t, "a.txt"))
	}
}

// A file changed outside the document is the conflict a program edit cannot merge.
func TestPinnedEditConflictsWhenTheFileChangedOutside(t *testing.T) {
	cases := map[string]func(t *testing.T, f agentFixture){
		"external disk write": func(t *testing.T, f agentFixture) { f.write(t, "a.txt", "one\ntwo\nthree\nexternal\n") },
		"deleted file": func(t *testing.T, f agentFixture) {
			testutil.FailErr(t, "delete", os.Remove(filepath.Join(f.root, "a.txt")))
		},
	}
	for name, move := range cases {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
			document := f.open(t, "a.txt")
			edit := pinnedEdit(document, "ONE\ntwo\nthree\n")
			move(t, f)
			before, err := f.store.Get(t.Context(), document.ID)
			testutil.FailErr(t, "read document", err)
			for _, step := range []string{"preview", "apply"} {
				var conflict *ExecutionConflict
				if step == "preview" {
					_, err = f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit})
				} else {
					_, err = f.service.ApplyAgentEdit(t.Context(), edit)
				}
				if !errors.As(err, &conflict) || conflict.Pinned != *edit.Pin || conflict.Path != "a.txt" || conflict.Current == conflict.Pinned {
					t.Fatalf("%s: err=%v", step, err)
				}
			}
			after, err := f.store.Get(t.Context(), document.ID)
			testutil.FailErr(t, "read document", err)
			if after.Revision != before.Revision || after.Draft != before.Draft || after.HeldAgentVersionID != "" {
				t.Fatalf("conflict changed the document: %+v", after)
			}
			if raw, err := os.ReadFile(filepath.Join(f.root, "a.txt")); err == nil && string(raw) == "ONE\ntwo\nthree\n" {
				t.Fatal("stale transform published")
			}
		})
	}
}

func TestPinnedEditConflictsWhenExternalChangeWasObserved(t *testing.T) {
	cases := map[string]func(t *testing.T, f agentFixture){
		"external disk write observed": func(t *testing.T, f agentFixture) {
			f.write(t, "a.txt", "one\ntwo\nthree\nexternal\n")
			testutil.FailErr(t, "observe external write", f.service.ObserveExternal(t.Context(), f.project, []PathRef{{RootID: f.rootID, Path: "a.txt"}}))
		},
		"external delete observed": func(t *testing.T, f agentFixture) {
			testutil.FailErr(t, "delete", os.Remove(filepath.Join(f.root, "a.txt")))
			testutil.FailErr(t, "observe external delete", f.service.ObserveExternal(t.Context(), f.project, []PathRef{{RootID: f.rootID, Path: "a.txt"}}))
		},
	}
	for name, move := range cases {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
			document := f.open(t, "a.txt")
			captured, err := f.service.Pin(t.Context(), f.project.ID, document.ID, document.Revision)
			testutil.FailErr(t, "pin revision", err)
			edit := pinnedEdit(captured, "ONE\ntwo\nthree\n")
			move(t, f)
			for _, step := range []string{"preview", "apply"} {
				var conflict *ExecutionConflict
				if step == "preview" {
					_, err = f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit})
				} else {
					_, err = f.service.ApplyAgentEdit(t.Context(), edit)
				}
				if !errors.As(err, &conflict) || conflict.Pinned != *edit.Pin || conflict.Path != "a.txt" {
					t.Fatalf("%s after ObserveExternal: err=%v, want ExecutionConflict", step, err)
				}
			}
		})
	}

	t.Run("save through document stays non-conflicting", func(t *testing.T) {
		f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
		document := f.open(t, "a.txt")
		captured, err := f.service.Pin(t.Context(), f.project.ID, document.ID, document.Revision)
		testutil.FailErr(t, "pin revision", err)
		edit := pinnedEdit(captured, "ONE\ntwo\nthree\n")
		typed, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{
			DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision},
			Content:         "one\ntwo\nthree\nhuman\n",
			EOL:             "lf",
		})
		testutil.FailErr(t, "type before save", err)
		_, err = f.service.Save(t.Context(), f.project, document.ID, "window", uuid.NewString(), "", 0, typed.Revision)
		testutil.FailErr(t, "save through document", err)
		result, err := f.service.ApplyAgentEdit(t.Context(), edit)
		testutil.FailErr(t, "apply pinned edit after document save", err)
		if !result.Saved || f.disk(t, "a.txt") != "ONE\ntwo\nthree\nhuman\n" {
			t.Fatalf("result=%+v disk=%q", result, f.disk(t, "a.txt"))
		}
	})
}

func TestPinnedEditRefusesReviewBehindItsCapture(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.typeDraft(t, f.open(t, "a.txt"), "typed\n")
	edit := pinnedEdit(document, "next\n")
	edit.ReviewedRevision = document.Revision - 1
	if _, err := f.service.ApplyAgentEdit(t.Context(), edit); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("err=%v", err)
	}
	edit = pinnedEdit(document, "next\n")
	edit.ExpectedRevision = document.Revision - 1
	if _, err := f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit}); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("pinned edit anchored at another revision: %v", err)
	}
	if f.disk(t, "a.txt") != "base\n" {
		t.Fatal("refused edit published")
	}
}

func TestPinnedEditConflictsWhenAbsentPinOrUnrevisionedBaseMeetsExistingDocument(t *testing.T) {
	t.Run("absent pin meets existing document", func(t *testing.T) {
		f := newAgentFixture(t, map[string]string{"created.txt": "user-created\n"})
		document := f.open(t, "created.txt")
		edit := agentEdit(document, "python-overwrite\n")
		edit.ToolName = "python"
		edit.Pin = &ExecutionPin{Revision: document.Revision, Absent: true}

		for _, step := range []string{"preview", "apply"} {
			var (
				conflict *ExecutionConflict
				err      error
			)
			if step == "preview" {
				_, err = f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit})
			} else {
				_, err = f.service.ApplyAgentEdit(t.Context(), edit)
			}
			if !errors.As(err, &conflict) || !conflict.Pinned.Absent || conflict.Current.Absent {
				t.Fatalf("%s: expected ExecutionConflict for absent pin on existing doc, got err=%v", step, err)
			}
		}
		if f.disk(t, "created.txt") != "user-created\n" {
			t.Fatalf("disk text changed after conflict: %q", f.disk(t, "created.txt"))
		}
		stored, err := f.store.Get(t.Context(), document.ID)
		testutil.FailErr(t, "read stored document", err)
		if stored.Draft != "user-created\n" || stored.Revision != document.Revision {
			t.Fatalf("editor document changed after conflict: %+v", stored)
		}
	})

	t.Run("unrevisioned pin meets existing document", func(t *testing.T) {
		for _, absent := range []bool{true, false} {
			f := newAgentFixture(t, map[string]string{"existing.txt": "user-existing\n"})
			document := f.open(t, "existing.txt")
			edit := agentEdit(document, "python-overwrite\n")
			edit.ToolName = "python"
			edit.ExpectedRevision = 0
			edit.Pin = &ExecutionPin{Revision: 0, Absent: absent}

			var conflict *ExecutionConflict
			if _, err := f.service.ApplyAgentEdit(t.Context(), edit); !errors.As(err, &conflict) {
				t.Fatalf("absent=%v: expected ExecutionConflict for zero revision pin, got err=%v", absent, err)
			}
			if f.disk(t, "existing.txt") != "user-existing\n" {
				t.Fatalf("absent=%v: disk text changed after conflict: %q", absent, f.disk(t, "existing.txt"))
			}
		}
	})
}

func TestPublishAgentEditsSavesHeldAgentDraftWithoutTouchingHumanDraft(t *testing.T) {
	f := newAgentFixture(t, nil)
	dir := filepath.Join(f.root, "dir")
	testutil.FailErr(t, "make directory", os.Mkdir(dir, 0o755))
	f.write(t, "dir/a.txt", "base\n")
	f.write(t, "dir/human.txt", "human-base\n")
	document := f.open(t, "dir/a.txt")
	humanDoc := f.open(t, "dir/human.txt")
	_, err := f.service.ReplaceSnapshot(t.Context(), humanDoc.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: humanDoc.Revision},
		Content:         "human-unsaved\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "human types", err)
	testutil.FailErr(t, "lock directory", os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	result, err := f.service.ApplyAgentEdit(t.Context(), pinnedEdit(document, "accepted\n"))
	testutil.FailErr(t, "accept pinned edit", err)
	if result.Saved || result.PublicationError == nil || result.HeldVersionID == "" || result.Document.Draft != "accepted\n" {
		t.Fatalf("result=%+v", result)
	}
	testutil.FailErr(t, "unlock directory", os.Chmod(dir, 0o755))
	testutil.FailErr(t, "publish agent edits", f.service.VisitAgentPublications(t.Context(), f.project.ID, f.project.SourceBranch, "chat-1", 1, "call-1", publishTestDraft))
	if f.disk(t, "dir/a.txt") != "accepted\n" {
		t.Fatalf("agent edit was not published to disk: %q", f.disk(t, "dir/a.txt"))
	}
	if f.disk(t, "dir/human.txt") != "human-base\n" {
		t.Fatalf("human draft was overwritten on disk: %q", f.disk(t, "dir/human.txt"))
	}
}

func TestPublishAgentEditsPreservesMixedAndOtherSessionDrafts(t *testing.T) {
	for _, scenario := range []string{"human contribution", "another session"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\n"})
			doc := f.open(t, "a.txt")
			if scenario == "human contribution" {
				typed, err := f.service.ReplaceSnapshot(t.Context(), doc.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision}, Content: "one\nhuman\n", EOL: "lf"})
				testutil.FailErr(t, "human edit", err)
				doc = typed
			}
			testutil.FailErr(t, "hold save", os.Chmod(f.root, 0o555))
			t.Cleanup(func() { _ = os.Chmod(f.root, 0o755) })
			content := "agent\ntwo\n"
			if scenario == "human contribution" {
				content = "agent\nhuman\n"
			}
			edit := agentEdit(doc, content)
			if scenario == "another session" {
				edit.SessionID = "chat-2"
			}
			applied, err := f.service.ApplyAgentEdit(t.Context(), edit)
			testutil.FailErr(t, "accept held agent edit", err)
			if applied.Saved || applied.HeldVersionID == "" {
				t.Fatalf("held edit=%+v", applied)
			}
			testutil.FailErr(t, "permit save", os.Chmod(f.root, 0o755))
			testutil.FailErr(t, "publish only own pure agent drafts", f.service.VisitAgentPublications(t.Context(), f.project.ID, f.project.SourceBranch, "chat-1", 1, "command-call", publishTestDraft))
			if f.disk(t, "a.txt") != "one\ntwo\n" {
				t.Fatal("command published protected draft")
			}
			stored, err := f.store.Get(t.Context(), doc.ID)
			testutil.FailErr(t, "protected draft", err)
			if !stored.Dirty || stored.Draft != applied.Document.Draft || stored.HeldAgentVersionID != applied.HeldVersionID {
				t.Fatalf("protected draft changed=%+v", stored)
			}
		})
	}
}

func publishTestDraft(_ DocumentPathState, load func(context.Context) (*Document, func(context.Context) (*Document, error), error)) error {
	_, publish, err := load(context.Background())
	if err != nil {
		return err
	}
	_, err = publish(context.Background())
	return err
}
