package editordoc

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func promotedSync(f externalFixture, path string, turn int) PromotedDocumentSync {
	return PromotedDocumentSync{
		RootID: f.rootID, Path: path, SessionID: "coord-session", JobID: "worker-job-42",
		Turn: turn, ToolCallID: "call-promote", ToolName: "promote_overlay",
	}
}

func holdPromoted(t *testing.T, f externalFixture, paths ...string) PromotedDocumentHold {
	t.Helper()
	refs := make([]PathRef, 0, len(paths))
	for _, path := range paths {
		refs = append(refs, PathRef{RootID: f.rootID, Path: path})
	}
	hold, err := f.service.HoldPromotedDocuments(t.Context(), f.project, refs)
	testutil.FailErr(t, "hold promoted documents", err)
	return hold
}

// promote stages and commits one promotion the way the worker promotion transaction does.
func promote(t *testing.T, f externalFixture, hold PromotedDocumentHold, syncs ...PromotedDocumentSync) map[PathRef]PromotedDocumentResult {
	t.Helper()
	for _, req := range syncs {
		body, err := os.ReadFile(filepath.Join(f.root, req.Path))
		if !errors.Is(err, os.ErrNotExist) {
			testutil.FailErr(t, "read landing", err)
			hold.ObserveLanded(t.Context(), PathRef{RootID: req.RootID, Path: req.Path}, textfile.SHA256(body))
		}
	}
	results := hold.Stage(t.Context(), syncs)
	testutil.FailErr(t, "commit promotion", f.store.Tx(t.Context(), func(tx *sql.Tx) error { return hold.CommitTx(t.Context(), tx) }))
	hold.Release(t.Context(), true)
	return results
}

func contributionCount(t *testing.T, f externalFixture, documentID string) int {
	t.Helper()
	var count int
	testutil.FailErr(t, "count contributions", f.store.db.QueryRowContext(t.Context(), `SELECT count(*) FROM source_text_contributions WHERE document_id=?`, documentID).Scan(&count))
	return count
}

func TestPromotedDocumentCommitsWithAgentAttribution(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	*f.changes = nil
	hold := holdPromoted(t, f, "a.txt")
	promotedContent := "base\npromoted line\n"
	f.write(t, "a.txt", promotedContent)

	results := promote(t, f, hold, promotedSync(f, "a.txt", 2))
	res, ok := results[PathRef{RootID: f.rootID, Path: "a.txt"}]
	if !ok || res.DocumentID != document.ID || res.TextBefore == nil || res.TextAfter == nil {
		t.Fatalf("promotion result = %+v found=%v", res, ok)
	}
	stored, err := f.store.Get(t.Context(), document.ID)
	testutil.FailErr(t, "reload document", err)
	if stored.Draft != promotedContent || stored.BaseContent != promotedContent || stored.Dirty {
		t.Fatalf("document not promoted: %+v", stored)
	}
	if stored.BaseSHA256 != textfile.SHA256([]byte(promotedContent)) {
		t.Fatalf("BaseSHA256=%q", stored.BaseSHA256)
	}
	if res.TextAfter.Revision != stored.Revision {
		t.Fatalf("text after revision=%d want %d", res.TextAfter.Revision, stored.Revision)
	}
	var origin, sessionID, jobID, toolCallID, toolName string
	var turn int
	row := f.store.db.QueryRowContext(t.Context(), `SELECT origin, session_id, job_id, turn, tool_call_id, tool_name FROM source_text_contributions WHERE document_id=? AND revision=?`, document.ID, stored.Revision)
	testutil.FailErr(t, "query contribution", row.Scan(&origin, &sessionID, &jobID, &turn, &toolCallID, &toolName))
	if origin != "agent" || sessionID != "coord-session" || jobID != "worker-job-42" || turn != 2 || toolCallID != "call-promote" || toolName != "promote_overlay" {
		t.Fatalf("contribution = %s %s %s %d %s %s", origin, sessionID, jobID, turn, toolCallID, toolName)
	}
	if len(*f.changes) == 0 {
		t.Fatal("committed promotion published no document change")
	}

	testutil.FailErr(t, "observe after promotion", f.service.ObserveExternal(t.Context(), f.project, nil))
	if n := contributionCount(t, f, document.ID); n != 1 {
		t.Fatalf("contributions = %d, want only the promotion", n)
	}
	after, err := f.store.Get(t.Context(), document.ID)
	testutil.FailErr(t, "reload after observe", err)
	if after.Revision != stored.Revision {
		t.Fatalf("observation advanced revision %d -> %d", stored.Revision, after.Revision)
	}
}

func TestFailedPromotionLeavesDocumentUnchanged(t *testing.T) {
	for _, stage := range []string{"staged", "written"} {
		t.Run(stage, func(t *testing.T) {
			f := newExternalFixture(t, map[string]string{"a.txt": "base\n"})
			document := f.open(t, "a.txt")
			before := contributionCount(t, f, document.ID)
			*f.changes = nil
			hold := holdPromoted(t, f, "a.txt")
			f.write(t, "a.txt", "promoted\n")
			hold.ObserveLanded(t.Context(), PathRef{RootID: f.rootID, Path: "a.txt"}, textfile.SHA256([]byte("promoted\n")))
			if results := hold.Stage(t.Context(), []PromotedDocumentSync{promotedSync(f, "a.txt", 1)}); len(results) != 1 {
				t.Fatalf("staged results = %+v", results)
			}
			if stage == "written" {
				rollback := errors.New("promotion commit failed")
				err := f.store.Tx(t.Context(), func(tx *sql.Tx) error {
					if err := hold.CommitTx(t.Context(), tx); err != nil {
						return err
					}
					return rollback
				})
				if !errors.Is(err, rollback) {
					t.Fatalf("commit = %v", err)
				}
			}
			// The promotion rolls its bytes back before releasing the hold.
			f.write(t, "a.txt", "base\n")
			hold.Release(t.Context(), false)

			stored, err := f.store.Get(t.Context(), document.ID)
			testutil.FailErr(t, "reload document", err)
			if stored.Revision != document.Revision || stored.Draft != "base\n" || stored.BaseContent != "base\n" {
				t.Fatalf("failed promotion changed document: %+v", stored)
			}
			if n := contributionCount(t, f, document.ID); n != before {
				t.Fatalf("contributions = %d, want %d", n, before)
			}
			if len(*f.changes) != 0 {
				t.Fatalf("failed promotion published changes: %+v", *f.changes)
			}
			// The discarded import must not survive in the live replica.
			checkpoint, err := f.service.publicationCheckpoint(t.Context(), stored)
			testutil.FailErr(t, "read replica after failed promotion", err)
			if len(checkpoint) == 0 {
				t.Fatal("replica checkpoint missing")
			}
		})
	}
}

func TestHeldPromotionWinsExternalObservationRace(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base\n"})
	f.service.SetSourcePaths(projectsource.NewSourceMutationService(f.store.db, sourceledger.New(f.store.db, t.TempDir(), sourceledger.Timing{})).Paths)
	document := f.open(t, "a.txt")
	hold := holdPromoted(t, f, "a.txt")
	f.write(t, "a.txt", "base\npromoted\n")

	// The watcher observes the landed bytes before the promotion stages them.
	testutil.FailErr(t, "observe during promotion", f.service.ObserveExternal(t.Context(), f.project, []PathRef{{RootID: f.rootID, Path: "a.txt"}}))
	observed, err := f.store.Get(t.Context(), document.ID)
	testutil.FailErr(t, "reload observed document", err)
	if observed.Revision != document.Revision {
		t.Fatal("external observation imported bytes reserved by the promotion")
	}

	results := promote(t, f, hold, promotedSync(f, "a.txt", 4))
	res := results[PathRef{RootID: f.rootID, Path: "a.txt"}]
	if res.TextBefore == nil || res.TextAfter == nil {
		t.Fatalf("promotion lost text states: %+v", res)
	}
	var jobID string
	stored, err := f.store.Get(t.Context(), document.ID)
	testutil.FailErr(t, "reload promoted document", err)
	testutil.FailErr(t, "read job attribution", f.store.db.QueryRowContext(t.Context(), `SELECT job_id FROM source_text_contributions WHERE document_id=? AND revision=?`, document.ID, stored.Revision).Scan(&jobID))
	if jobID != "worker-job-42" {
		t.Fatalf("job_id = %q", jobID)
	}
}

func TestReleaseReobservesHeldPathsNotImported(t *testing.T) {
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"a.txt": "base\n", "b.txt": "base\n", "c.txt": "base\n"})
	f.service.SetSourcePaths(projectsource.NewSourceMutationService(f.store.db, sourceledger.New(f.store.db, t.TempDir(), sourceledger.Timing{})).Paths)
	names := []string{"a.txt", "b.txt", "c.txt"}
	var ids []string
	for _, name := range names {
		ids = append(ids, f.open(t, name).ID)
	}
	hold := holdPromoted(t, f, names...)
	defer hold.Release(ctx, false)
	// No import requested for a, different bytes for b, and a failed read for c.
	const landed = "changed while held\n"
	f.write(t, "b.txt", "different\n")
	testutil.FailErr(t, "remove c", os.Remove(filepath.Join(f.root, "c.txt")))
	var syncs []PromotedDocumentSync
	for _, name := range names[1:] {
		hold.ObserveLanded(ctx, PathRef{RootID: f.rootID, Path: name}, textfile.SHA256([]byte(landed)))
		syncs = append(syncs, promotedSync(f, name, 1))
	}
	for _, name := range names {
		f.write(t, name, landed)
	}
	if results := hold.Stage(ctx, syncs); len(results) != 0 {
		t.Fatalf("unconfirmed worker imports = %+v", results)
	}
	testutil.FailErr(t, "commit promotion", f.store.Tx(ctx, func(tx *sql.Tx) error { return hold.CommitTx(ctx, tx) }))
	hold.Release(ctx, true)
	for _, id := range ids {
		stored, err := f.store.Get(ctx, id)
		testutil.FailErr(t, "reload document", err)
		if stored.BaseContent != landed {
			t.Fatalf("held path %q was not re-observed: %q", stored.Path, stored.BaseContent)
		}
	}
}

func TestPromotedDocumentMergesDirtyDraft(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	_, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision},
		Content:         "base\nuser edits\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "replace snapshot", err)
	hold := holdPromoted(t, f, "a.txt")
	promotedContent := "promoted base\n"
	f.write(t, "a.txt", promotedContent)

	if results := promote(t, f, hold, promotedSync(f, "a.txt", 3)); len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	stored, err := f.store.Get(t.Context(), document.ID)
	testutil.FailErr(t, "reload document", err)
	if !stored.Dirty || stored.BaseContent != promotedContent || stored.BaseSHA256 != textfile.SHA256([]byte(promotedContent)) ||
		stored.Draft != "promoted base\nuser edits\n" {
		t.Fatalf("dirty draft not merged over promoted base: %+v", stored)
	}
}

func TestPromotedDocumentIgnoresUntrackedPath(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base\n"})
	hold := holdPromoted(t, f, "untracked.txt")
	if results := promote(t, f, hold, promotedSync(f, "untracked.txt", 1)); len(results) != 0 {
		t.Fatalf("untracked path staged: %+v", results)
	}
}

func TestPromotionHoldsOnlyTheExactDocument(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"z": "base\n", " z": "other\n", " ": "space\n", "z ": "tail\n"})
	doc := f.open(t, "z")
	before := contributionCount(t, f, doc.ID)
	hold := holdPromoted(t, f, " z", " ", "z ")
	var syncs []PromotedDocumentSync
	for _, name := range []string{" z", " ", "z "} {
		f.write(t, name, "neighbour\n")
		syncs = append(syncs, promotedSync(f, name, 2))
	}
	if results := promote(t, f, hold, syncs...); len(results) != 0 {
		t.Fatalf("neighbours staged against open document: %+v", results)
	}
	got, err := f.store.Get(t.Context(), doc.ID)
	testutil.FailErr(t, "read open document", err)
	if got.Draft != doc.Draft || got.Revision != doc.Revision || contributionCount(t, f, doc.ID) != before {
		t.Fatal("a neighbouring landing changed the open document or its attribution")
	}
	hold = holdPromoted(t, f, "z", " z")
	f.write(t, "z", "landed\n")
	f.write(t, " z", "other landing\n")
	results := promote(t, f, hold, promotedSync(f, " z", 3), promotedSync(f, "z", 3))
	result := results[PathRef{RootID: f.rootID, Path: "z"}]
	if len(results) != 1 || result.DocumentID != doc.ID || result.TextAfter == nil {
		t.Fatalf("selected document staged under %+v", results)
	}
	got, err = f.store.Get(t.Context(), doc.ID)
	testutil.FailErr(t, "read promoted document", err)
	if got.Path != "z" || got.Draft != "landed\n" {
		t.Fatalf("landed path %q and content %q", got.Path, got.Draft)
	}
	var job string
	testutil.FailErr(t, "read landed author", f.store.db.QueryRowContext(t.Context(),
		"SELECT job_id FROM source_text_contributions WHERE document_id=? AND revision=?", doc.ID, got.Revision).Scan(&job))
	if job != "worker-job-42" {
		t.Fatalf("author on z = %q", job)
	}
}

func TestDuplicatePromotionRejectedBeforeAnyWrite(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"z": "base\n"})
	f.open(t, "z")
	ref := PathRef{RootID: f.rootID, Path: "z"}
	hold, err := f.service.HoldPromotedDocuments(t.Context(), f.project, []PathRef{ref, ref})
	if err == nil {
		hold.Release(t.Context(), false)
		t.Fatal("accepted two imports for the same document")
	}
	body, err := os.ReadFile(filepath.Join(f.root, "z"))
	testutil.FailErr(t, "read project", err)
	if string(body) != "base\n" {
		t.Fatalf("refused promotion changed file to %q", body)
	}
	next := holdPromoted(t, f, "z")
	f.write(t, "z", "next\n")
	if got := promote(t, f, next, promotedSync(f, "z", 3)); len(got) != 1 {
		t.Fatal("a refused promotion left the document reserved")
	}
}

func TestDocumentLockSetAcquiresEachKeyOnce(t *testing.T) {
	s := &Service{}
	opener := documentOpener{s: s}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2 {
			unlock := opener.lockDocuments([]string{"b", "a", "a", " b "})
			unlock()
		}
	}()
	select {
	case <-done:
		if len(s.docLocks.locks) != 0 {
			t.Fatalf("remaining document locks = %d", len(s.docLocks.locks))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate keys prevented document lock acquisition or release")
	}
}

func TestEditorSavesOnlyTheSelectedName(t *testing.T) {
	names := []string{" z", "z ", " ", "@types"}
	if filepath.Separator != '\\' {
		names = append(names, `a\b`)
	}
	for _, name := range names {
		for _, order := range []string{"land-open-save", "open-land-save", "open-save-land"} {
			t.Run(fmt.Sprintf("%q/%s", name, order), func(t *testing.T) {
				checkEditorLandingOrder(t, name, order)
			})
		}
	}
}

func checkEditorLandingOrder(t *testing.T, name, order string) {
	t.Helper()
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"z": "other\n", name: "selected\n"})
	other := f.open(t, "z")
	var doc *Document
	want := "selected\n"
	for _, step := range strings.Split(order, "-") {
		var err error
		switch step {
		case "open":
			doc, err = f.service.Open(ctx, f.project, name, f.rootID, "", "window", nil)
			testutil.FailErr(t, "open selected name", err)
		case "land":
			hold := holdPromoted(t, f, name)
			want = "landed\n"
			f.write(t, name, want)
			results := promote(t, f, hold, promotedSync(f, name, 2))
			if doc != nil && results[PathRef{RootID: f.rootID, Path: name}].DocumentID != doc.ID {
				t.Fatalf("landing missed document %q: %+v", name, results)
			}
		case "save":
			want = "saved\n"
			doc, err = f.service.ReplaceSnapshot(ctx, doc.ID, f.project.ID, SnapshotReplacement{
				DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
				Content:         want,
				EOL:             "lf",
			})
			testutil.FailErr(t, "edit selected document", err)
			_, err = f.service.Save(ctx, f.project, doc.ID, "window", uuid.NewString(), "", 0, doc.Revision)
			testutil.FailErr(t, "save selected document", err)
		default:
			t.Fatalf("unknown step %q", step)
		}
		if doc != nil {
			doc, err = f.store.Get(ctx, doc.ID)
			testutil.FailErr(t, "read selected document", err)
			if doc.Path != name || doc.Draft != want {
				t.Fatalf("after %s: selected %q, got %q with %q", step, name, doc.Path, doc.Draft)
			}
		}
		neighbour, err := f.store.Get(ctx, other.ID)
		testutil.FailErr(t, "read neighbour", err)
		if neighbour.Draft != other.Draft || neighbour.Revision != other.Revision {
			t.Fatalf("after %s: changed neighbour %q", step, other.Path)
		}
		for path, content := range map[string]string{"z": other.Draft, name: want} {
			body, err := os.ReadFile(filepath.Join(f.root, path))
			testutil.FailErr(t, "read project file", err)
			if string(body) != content {
				t.Fatalf("after %s: file %q contains %q, want %q", step, path, body, content)
			}
		}
	}
}

func TestPromotionReleaseObservesOnlyTheSelectedName(t *testing.T) {
	selected := " z"
	f := newExternalFixture(t, map[string]string{"z": "first\n", selected: "second\n"})
	first := f.open(t, "z")
	second := f.open(t, selected)
	hold := holdPromoted(t, f, selected)
	f.write(t, "z", "unselected\n")
	f.write(t, selected, "selected\n")
	hold.Release(t.Context(), false)
	for id, want := range map[string]string{first.ID: "first\n", second.ID: "selected\n"} {
		got, err := f.store.Get(t.Context(), id)
		testutil.FailErr(t, "read observed document", err)
		if got.Draft != want {
			t.Errorf("document %q after release = %q, want %q", got.Path, got.Draft, want)
		}
	}
}

func TestWorkerLandingAfterRelativeOpen(t *testing.T) {
	ctx := t.Context()
	selected := " z"
	f := newExternalFixture(t, map[string]string{selected: "selected\n", "z": "other\n"})
	doc := f.open(t, "./ z")
	if doc.Path != selected || doc.Draft != "selected\n" {
		t.Fatalf("open returned path %q bytes %q", doc.Path, doc.Draft)
	}
	hold := holdPromoted(t, f, selected)
	defer hold.Release(ctx, false)
	f.write(t, selected, "landed\n")
	results := promote(t, f, hold, promotedSync(f, selected, 2))
	got, err := f.store.Get(ctx, doc.ID)
	testutil.FailErr(t, "read promoted document", err)
	if got.Path != selected || got.Draft != "landed\n" {
		t.Fatalf("promoted path %q bytes %q, results %+v", got.Path, got.Draft, results)
	}
}
