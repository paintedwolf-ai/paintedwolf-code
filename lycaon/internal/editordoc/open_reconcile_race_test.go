package editordoc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
)

func waitForDocumentLockWaiter(t *testing.T, locks *keyedLocks, key string, wantRefs int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		locks.mu.Lock()
		l := locks.locks[key]
		refs := 0
		if l != nil {
			refs = l.refs
		}
		locks.mu.Unlock()
		if refs >= wantRefs {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("timed out waiting for %d refs on lock key %q", wantRefs, key)
}

// TestOpenReloadsDocumentUnderLockAcrossConcurrentReconcile proves that Open
// never reconciles or projects a stale Document snapshot read before acquiring
// documentLockKey(d.ID) — which previously failed with
// "accepted document text does not match its CRDT journal".
func TestOpenReloadsDocumentUnderLockAcrossConcurrentReconcile(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "top\nmiddle alpha\nbottom\n"})
	opened := f.open(t, "a.txt")

	drafted, err := f.service.ReplaceSnapshot(t.Context(), opened.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{
			ClientID:         "cfs-driver",
			OperationID:      uuid.NewString(),
			ExpectedRevision: opened.Revision,
		},
		Content:  "top [draft]\nmiddle alpha\nbottom\n",
		EOL:      "lf",
		MixedEOL: false,
	})
	testutil.FailErr(t, "inject dirty draft", err)
	if !drafted.Dirty || drafted.Revision != 2 {
		t.Fatalf("drafted = %+v", drafted)
	}

	afterBytes := "top\nmiddle beta\nbottom\n"
	f.write(t, "a.txt", afterBytes)

	// Hold the document lock so concurrent Open reads revision 2 via GetByIdentity
	// and then blocks waiting on documentLockKey(drafted.ID).
	lockKey := documentLockKey(drafted.ID)
	unlockDoc := f.service.docLocks.lock(lockKey)

	type openResult struct {
		doc *Document
		err error
	}
	done := make(chan openResult, 1)
	go func() {
		d, openErr := f.service.Open(t.Context(), f.project, "a.txt", f.rootID, "", "cfs-driver", nil)
		done <- openResult{doc: d, err: openErr}
	}()

	waitForDocumentLockWaiter(t, &f.service.docLocks, lockKey, 2)

	// Advance the document + CRDT journal to revision 3 while Open is waiting on the doc lock.
	current, err := f.store.Get(t.Context(), drafted.ID)
	testutil.FailErr(t, "load current doc", err)
	testutil.FailErr(t, "reconcile disk while open waits", f.service.reconcileDocumentDisk(t.Context(), f.project, current, ""))
	unlockDoc()

	res := <-done
	testutil.FailErr(t, "concurrent reopen must not fail with CRDT journal mismatch", res.err)

	wantHashBytes := sha256.Sum256([]byte(afterBytes))
	wantHash := hex.EncodeToString(wantHashBytes[:])
	if res.doc.ID != drafted.ID || res.doc.FileID != drafted.FileID {
		t.Fatalf("reopened identity changed: got id=%s file_id=%s", res.doc.ID, res.doc.FileID)
	}
	if res.doc.Revision != 3 || !res.doc.Dirty {
		t.Fatalf("reopened state = rev=%d dirty=%v, want rev=3 dirty=true", res.doc.Revision, res.doc.Dirty)
	}
	if res.doc.Draft != "top [draft]\nmiddle beta\nbottom\n" {
		t.Fatalf("reopened draft = %q, want %q", res.doc.Draft, "top [draft]\nmiddle beta\nbottom\n")
	}
	if res.doc.BaseContent != afterBytes || res.doc.BaseSHA256 != wantHash {
		t.Fatalf("reopened base = %q (%s), want %q (%s)", res.doc.BaseContent, res.doc.BaseSHA256, afterBytes, wantHash)
	}
}

// TestOpenAbsentReloadsDocumentUnderLockAcrossConcurrentReconcile proves the
// same reload-under-lock invariant for openAbsentDocument.
func TestOpenAbsentReloadsDocumentUnderLockAcrossConcurrentReconcile(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "top\nmiddle alpha\nbottom\n"})
	opened := f.open(t, "a.txt")

	drafted, err := f.service.ReplaceSnapshot(t.Context(), opened.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{
			ClientID:         "cfs-driver",
			OperationID:      uuid.NewString(),
			ExpectedRevision: opened.Revision,
		},
		Content:  "top [draft]\nmiddle alpha\nbottom\n",
		EOL:      "lf",
		MixedEOL: false,
	})
	testutil.FailErr(t, "inject dirty draft", err)

	// Delete the file so Open takes the openAbsentDocument path.
	testutil.FailErr(t, "remove a.txt", os.Remove(filepath.Join(f.root, "a.txt")))

	lockKey := documentLockKey(drafted.ID)
	unlockDoc := f.service.docLocks.lock(lockKey)

	type openResult struct {
		doc *Document
		err error
	}
	done := make(chan openResult, 1)
	go func() {
		d, openErr := f.service.Open(t.Context(), f.project, "a.txt", f.rootID, "", "cfs-driver", nil)
		done <- openResult{doc: d, err: openErr}
	}()

	waitForDocumentLockWaiter(t, &f.service.docLocks, lockKey, 2)

	current, err := f.store.Get(t.Context(), drafted.ID)
	testutil.FailErr(t, "load current doc", err)
	testutil.FailErr(t, "mark absent while open waits", f.service.markAbsent(t.Context(), current))
	unlockDoc()

	res := <-done
	testutil.FailErr(t, "concurrent absent reopen must not fail", res.err)
	if !res.doc.Absent || !res.doc.Dirty || res.doc.Draft != "top [draft]\nmiddle alpha\nbottom\n" {
		t.Fatalf("unexpected absent doc = %+v", res.doc)
	}
}

// A document opened while a save recreates its deleted file has that file.
func TestOpenDuringTheSaveOfADeletedFileFindsTheFile(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "one\n"})
	opened := f.open(t, "a.txt")
	testutil.FailErr(t, "delete the file", os.Remove(filepath.Join(f.root, "a.txt")))
	testutil.FailErr(t, "observe the file", f.service.ObserveExternal(t.Context(), f.project, nil))
	absent, err := f.store.Get(t.Context(), opened.ID)
	testutil.FailErr(t, "read the document", err)
	other := make(chan error, 1)
	f.service.beforePublish = func(context.Context, *Document, *Mutation) {
		go func() {
			_, err := f.service.Open(t.Context(), f.project, "a.txt", f.rootID, "", "other window", nil)
			other <- err
		}()
		waitForDocumentLockWaiter(t, &f.service.docLocks, documentLockKey(opened.ID), 2)
	}
	_, err = f.service.Save(t.Context(), f.project, opened.ID, "window", uuid.NewString(), "", 0, absent.Revision)
	testutil.FailErr(t, "save", err)
	testutil.FailErr(t, "open meanwhile", <-other)
	stored, err := f.store.Get(t.Context(), opened.ID)
	testutil.FailErr(t, "read the document again", err)
	if stored.Absent {
		t.Fatal("the document counts as deleted while its file is there")
	}
}

// Reopening a name must recheck the row after taking its document lock. A
// concurrent eviction or rename can invalidate the result of GetByIdentity.
func TestOpenDiscardsDocumentIdentityChangedWhileWaiting(t *testing.T) {
	for _, tt := range []struct {
		name   string
		absent bool
		change string
	}{
		{"observed and evicted", false, "DELETE FROM editor_documents WHERE id=?"},
		{"observed and renamed", false, "UPDATE editor_documents SET path='renamed.txt' WHERE id=?"},
		{"absent and evicted", true, "DELETE FROM editor_documents WHERE id=?"},
		{"absent and renamed", true, "UPDATE editor_documents SET path='renamed.txt' WHERE id=?"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newExternalFixture(t, map[string]string{"a.txt": "saved\n"})
			old := f.open(t, "a.txt")
			if tt.absent {
				testutil.FailErr(t, "remove source", os.Remove(filepath.Join(f.root, "a.txt")))
			}

			key := documentLockKey(old.ID)
			unlock := f.service.docLocks.lock(key)
			t.Cleanup(func() {
				if unlock != nil {
					unlock()
				}
			})
			type result struct {
				doc *Document
				err error
			}
			done := make(chan result, 1)
			go func() {
				doc, err := f.service.Open(t.Context(), f.project, "a.txt", f.rootID, "", "second-window", nil)
				done <- result{doc: doc, err: err}
			}()
			waitForDocumentLockWaiter(t, &f.service.docLocks, key, 2)
			_, err := f.store.db.ExecContext(t.Context(), tt.change, old.ID)
			testutil.FailErr(t, "change the retained document under lock", err)
			unlock()
			unlock = nil

			got := <-done
			if tt.absent {
				if !errors.Is(got.err, projectsource.ErrSourceNotFound) || got.doc != nil {
					t.Fatalf("absent open returned stale document %+v with error %v", got.doc, got.err)
				}
				return
			}
			testutil.FailErr(t, "open observed source at its original name", got.err)
			if got.doc == nil || got.doc.ID == old.ID || got.doc.Path != "a.txt" || got.doc.Draft != "saved\n" {
				t.Fatalf("observed open returned stale or invalid document %+v", got.doc)
			}
		})
	}
}

// beforeInsert runs a step just before a new document's row is written, or
// before the write transaction numbered after that row.
type beforeInsert struct {
	db.Handle
	step func()
	// writes counts the transactions to let pass once the row is there; negative
	// takes the step before the row itself.
	writes   int
	inserted bool
}

func (h *beforeInsert) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	if step := h.step; step != nil && h.inserted {
		if h.writes == 0 {
			h.step = nil
			step()
		}
		h.writes--
	}
	return h.Handle.BeginTx(ctx, options)
}

func (h *beforeInsert) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if step := h.step; step != nil && strings.HasPrefix(query, "INSERT INTO editor_documents ") {
		if h.writes < 0 {
			h.step = nil
			step()
		} else {
			h.inserted = true
		}
	}
	return h.Handle.ExecContext(ctx, query, args...)
}

// The record of an outside move can bring the typed text to a path while that
// path is being opened, before any write of the open. The open then shows that
// document, and the one it made itself is gone.
func TestOpenTakesTheDocumentThatMovesHereMeanwhile(t *testing.T) {
	opens := map[string]func(*stepFixture) (*Document, error){
		"person": func(f *stepFixture) (*Document, error) {
			return f.service.Open(t.Context(), f.project, "b.txt", f.rootID, "", "window", nil)
		},
		"agent": func(f *stepFixture) (*Document, error) {
			d, _, err := f.service.OpenText(t.Context(), f.project.ID, f.project.BranchForRoot(f.rootID), f.rootID, "b.txt")
			return d, err
		},
	}
	for name, open := range opens {
		t.Run(name, func(t *testing.T) {
			for writes := -1; ; writes++ {
				if !openMeetsMove(t, writes, open) {
					if writes < 2 {
						t.Fatalf("the open made only %d writes after its row", writes)
					}
					return
				}
			}
		})
	}
}

// openMeetsMove records the move at the given write of the open. It reports
// false once the open has no such write.
func openMeetsMove(t *testing.T, writes int, open func(*stepFixture) (*Document, error)) bool {
	t.Helper()
	f := newStepFixture(t)
	testutil.FailErr(t, "move the file", os.Rename(filepath.Join(f.root, "a.txt"), filepath.Join(f.root, "b.txt")))
	database := f.store.db
	handle := &beforeInsert{Handle: database, writes: writes}
	handle.step = func() { f.recordMove(t, database) }
	f.store.db = handle

	opened, err := open(f)
	testutil.FailErr(t, "open the new path", err)
	if handle.step != nil {
		return false
	}
	if opened.ID != f.id || opened.Path != "b.txt" || opened.Draft != "base\nmine\n" || !opened.Dirty || opened.Absent {
		t.Fatalf("move at write %d: opened = %+v, want the typed document %s at b.txt", writes, opened, f.id)
	}
	documents, err := f.store.ListProject(t.Context(), f.project.ID, f.rootID)
	testutil.FailErr(t, "list the documents", err)
	if len(documents) != 1 {
		t.Fatalf("move at write %d: %d documents, want one", writes, len(documents))
	}
	return true
}

// recordMove records that a.txt is at b.txt now.
func (f *stepFixture) recordMove(t *testing.T, database db.Handle) {
	t.Helper()
	place := db.EditorPlace{ProjectID: f.project.ID, BranchID: f.project.BranchForRoot(f.rootID).String(), RootID: f.rootID, Path: "a.txt"}
	to := place
	to.Path = "b.txt"
	_, err := db.MoveEditorDocuments(t.Context(), db.New(database), db.EditorDocumentMove{From: place, To: to, At: time.Now()})
	testutil.FailErr(t, "record the move", err)
}

// beforeRegistration runs a step just before a window's replica is stored, and
// ends a search for a free replica number that goes on after that.
type beforeRegistration struct {
	db.Handle
	step     func()
	giveUp   context.CancelFunc
	attempts int
}

func (h *beforeRegistration) run() {
	if step := h.step; step != nil {
		h.step = nil
		step()
	}
}

func (h *beforeRegistration) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	h.run()
	return h.Handle.BeginTx(ctx, options)
}

func (h *beforeRegistration) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if strings.HasPrefix(query, "INSERT INTO editor_replicas ") {
		h.run()
		if h.attempts++; h.attempts > 2 {
			h.giveUp()
		}
	}
	return h.Handle.ExecContext(ctx, query, args...)
}

// A document that gives way to a moved one while a window joins it has no free
// replica number to find.
func TestJoiningADocumentThatEndsMeanwhileIsRefused(t *testing.T) {
	f := newStepFixture(t)
	testutil.FailErr(t, "write the other file", os.WriteFile(filepath.Join(f.root, "b.txt"), []byte("other\n"), 0o600))
	other, err := f.service.Open(t.Context(), f.project, "b.txt", f.rootID, "", "window", nil)
	testutil.FailErr(t, "open the other file", err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	database := f.store.db
	handle := &beforeRegistration{Handle: database, step: func() { f.recordMove(t, database) }, giveUp: cancel}
	f.store.db = handle

	_, err = f.service.Join(ctx, other.ID, f.project.ID, ReplicaJoin{ClientID: "window", Incarnation: uuid.NewString(), Epoch: other.Epoch})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("join = %v after %d searches, want %v", err, handle.attempts, ErrNotFound)
	}
	if handle.step != nil {
		t.Fatal("the join stored no replica, so the move did not fall inside it")
	}
}
