package workspace

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
)

// saveChat creates one chat folder whose ledger records the named databases.
func saveChat(t *testing.T, dir string, databases ...string) {
	t.Helper()
	testutil.FailErr(t, "chat folder", os.MkdirAll(dir, 0o700))
	testutil.FailErr(t, "create ledger", createLedger(t.Context(), dir))
	ledger, err := openLedger(t.Context(), dir, "rw")
	testutil.FailErr(t, "ledger", err)
	defer func() { _ = ledger.Close() }()
	for _, name := range databases {
		_, err := ledger.ExecContext(t.Context(), "INSERT INTO activations VALUES(?,1)", name)
		testutil.FailErr(t, "record database", err)
		savedRows(t, filepath.Join(dir, name+".sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('"+name+"')")
	}
}

// savedRows runs a statement if there is one and reads what the file holds.
func savedRows(t *testing.T, path, statement string) []string {
	t.Helper()
	db := openSaved(t, path)
	defer func() { testutil.FailErr(t, "close "+path, db.Close()) }()
	if statement != "" {
		_, err := db.ExecContext(t.Context(), statement)
		testutil.FailErr(t, "write "+path, err)
	}
	rows, err := db.QueryContext(t.Context(), "SELECT value FROM saved ORDER BY rowid")
	testutil.FailErr(t, "read "+path, err)
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value string
		testutil.FailErr(t, "row", rows.Scan(&value))
		values = append(values, value)
	}
	testutil.FailErr(t, "rows", rows.Err())
	return values
}

func openSaved(t *testing.T, path string) *sql.DB {
	t.Helper()
	uri, err := sqlconn.FileURI(path)
	testutil.FailErr(t, "database address", err)
	db, err := sql.Open("sqlite", uri.String())
	testutil.FailErr(t, "open database", err)
	db.SetMaxOpenConns(1)
	return db
}

func copySaved(ctx context.Context, source, destination string) (map[string]bool, error) {
	files := map[string]bool{}
	err := CopySaved(ctx, source, destination, func(path string) error {
		rel, err := filepath.Rel(destination, path)
		files[rel] = true
		return err
	})
	return files, err
}

func TestCopyHoldsWhatItsLedgerRecords(t *testing.T) {
	source, destination := t.TempDir(), t.TempDir()
	saveChat(t, filepath.Join(source, "one"), "a", "b")
	saveChat(t, filepath.Join(source, "two"), "c")
	savedRows(t, filepath.Join(source, "two", "unrecorded.sqlite"), "CREATE TABLE saved(value)")
	testutil.FailErr(t, "empty folder", os.Mkdir(filepath.Join(source, "empty"), 0o700))
	saveChat(t, filepath.Join(source, "lost"), "d")
	testutil.FailErr(t, "lose the ledger", os.Remove(filepath.Join(source, "lost", ledgerName)))
	saveChat(t, filepath.Join(source, "blank"), "e")
	testutil.FailErr(t, "blank the ledger", os.WriteFile(filepath.Join(source, "blank", ledgerName), nil, 0o600))

	files, err := copySaved(t.Context(), source, destination)
	testutil.FailErr(t, "copy", err)
	want := map[string]bool{"one/bindings.sqlite": true, "one/a.sqlite": true, "one/b.sqlite": true, "two/bindings.sqlite": true, "two/c.sqlite": true, "lost/d.sqlite": true, "blank/bindings.sqlite": true, "blank/e.sqlite": true}
	if !maps.Equal(files, want) {
		t.Fatalf("copied %v, want %v", files, want)
	}
	for _, name := range []string{"one/a", "one/b", "two/c", "lost/d", "blank/e"} {
		if got := savedRows(t, filepath.Join(destination, name+".sqlite"), ""); !slices.Equal(got, []string{filepath.Base(name)}) {
			t.Errorf("%s holds %v", name, got)
		}
	}
	if files, err := copySaved(t.Context(), filepath.Join(source, "missing"), destination); err != nil || len(files) != 0 {
		t.Fatalf("copy without saved investigations = %v, %v", files, err)
	}
}

func TestCopyAndWriteExcludeEachOther(t *testing.T) {
	source, destination := t.TempDir(), t.TempDir()
	chat := filepath.Join(source, "chat")
	saveChat(t, chat, "a")
	path := filepath.Join(chat, "a.sqlite")

	d := NewDirectory(chat, nil)
	release, err := d.acquire(t.Context(), "a")
	testutil.FailErr(t, "begin write", err)
	db := openSaved(t, path)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), "BEGIN EXCLUSIVE; INSERT INTO saved VALUES('second')")
	testutil.FailErr(t, "write", err)

	type result struct {
		files map[string]bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		files, err := copySaved(t.Context(), source, destination)
		done <- result{files, err}
	}()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := copySaved(canceled, source, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled copy = %v", err)
	}
	_, err = db.ExecContext(t.Context(), "COMMIT")
	testutil.FailErr(t, "commit during a copy", err)
	release()
	copied := <-done
	testutil.FailErr(t, "copy after the write", copied.err)
	if got := savedRows(t, filepath.Join(destination, "chat", "a.sqlite"), ""); !slices.Equal(got, []string{"a", "second"}) {
		t.Fatalf("copy holds %v", got)
	}

	free, err := claimFile(t.Context(), path, true)
	testutil.FailErr(t, "copy in progress", err)
	acquired := make(chan error, 1)
	go func() {
		release, err := NewDirectory(chat, nil).acquire(t.Context(), "a")
		if err == nil {
			release()
		}
		acquired <- err
	}()
	free()
	testutil.FailErr(t, "write after a copy", <-acquired)

	free, err = claimFile(t.Context(), filepath.Join(chat, ledgerName), true)
	testutil.FailErr(t, "ledger copy in progress", err)
	defer free()
	for mode, want := range map[string]error{"ro": nil, "rw": context.Canceled} {
		ran := false
		if err := d.inTurn(canceled, mode, func() error { ran = true; return nil }); !errors.Is(err, want) || ran != (want == nil) {
			t.Errorf("%s during a copy of the ledger: ran %t, %v", mode, ran, err)
		}
	}
}

// A person can keep the data folder behind a link, and only the host's writers
// resolve it before they open a database.
func TestClaimHoldsBehindALinkedFolder(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "link")
	testutil.FailErr(t, "data folder", os.Mkdir(filepath.Join(root, "data"), 0o700))
	testutil.FailErr(t, "link", os.Symlink("data", link))
	direct := filepath.Join(root, "data", "saved")
	linked := filepath.Join(link, "saved")
	saveChat(t, filepath.Join(direct, "chat"), "a")
	path := filepath.Join("chat", "a.sqlite")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for name, claim := range map[string]struct {
		held, other string
		copying     bool
	}{
		"a write holds off a copy": {held: direct, other: linked},
		"a copy holds off a write": {held: linked, other: direct, copying: true},
	} {
		t.Run(name, func(t *testing.T) {
			free, err := claimFile(t.Context(), filepath.Join(claim.held, path), claim.copying)
			testutil.FailErr(t, "claim", err)
			defer free()
			if second, err := claimFile(canceled, filepath.Join(claim.other, path), !claim.copying); !errors.Is(err, context.Canceled) {
				if err == nil {
					second()
				}
				t.Fatalf("claim through the other path = %v, want it to wait", err)
			}
		})
	}
	files, err := copySaved(t.Context(), linked, t.TempDir())
	if err != nil || !files[path] {
		t.Fatalf("copy through the link = %v, %v", files, err)
	}
}

// Other databases of the chat are saved while a copy reads one of them.
func TestWaitForACopyHoldsNoOtherDatabase(t *testing.T) {
	chat := filepath.Join(t.TempDir(), "chat")
	saveChat(t, chat, "a", "b")
	synctest.Test(t, func(t *testing.T) {
		d := NewDirectory(chat, nil)
		copied, err := claimFile(t.Context(), filepath.Join(chat, "a.sqlite"), true)
		testutil.FailErr(t, "copy of a", err)
		waiting := make(chan error, 1)
		go func() {
			release, err := d.acquire(t.Context(), "a")
			if err == nil {
				release()
			}
			waiting <- err
		}()
		synctest.Wait()
		if !d.publishMu.TryLock() {
			t.Error("the wait for the copy keeps the chat's other databases from being saved")
		} else {
			d.publishMu.Unlock()
		}
		copied()
		testutil.FailErr(t, "write a after its copy", <-waiting)
	})
}

// Only damage lets a copy keep more than the ledger records. A ledger that
// cannot be read for another reason ends the copy.
func TestCopyReturnsAnUnreadableLedger(t *testing.T) {
	source := t.TempDir()
	chat := filepath.Join(source, "chat")
	saveChat(t, chat, "a")
	ledger, err := openLedger(t.Context(), chat, "rw")
	testutil.FailErr(t, "ledger", err)
	_, err = ledger.ExecContext(t.Context(), "ALTER TABLE activations RENAME COLUMN owner TO other")
	testutil.FailErr(t, "change the ledger", errors.Join(err, ledger.Close()))
	if files, err := copySaved(t.Context(), source, t.TempDir()); err == nil {
		t.Fatalf("copied %v from a ledger that cannot be read", files)
	}
}

func TestCopyKeepsDamagedFiles(t *testing.T) {
	damage := bytes.Repeat([]byte("not a database "), 512)
	for _, name := range []string{"a.sqlite", ledgerName} {
		t.Run(name, func(t *testing.T) {
			source, destination := t.TempDir(), t.TempDir()
			saveChat(t, filepath.Join(source, "chat"), "a", "b")
			saveChat(t, filepath.Join(source, "other"), "c")
			testutil.FailErr(t, "damage", os.WriteFile(filepath.Join(source, "chat", name), damage, 0o600))
			_, err := copySaved(t.Context(), source, destination)
			testutil.FailErr(t, "copy beside damage", err)
			got, err := os.ReadFile(filepath.Join(destination, "chat", name))
			testutil.FailErr(t, "read damaged copy", err)
			if !bytes.Equal(got, damage) {
				t.Error("the damaged file changed")
			}
			for _, intact := range []string{"chat/b", "other/c"} {
				if got := savedRows(t, filepath.Join(destination, intact+".sqlite"), ""); !slices.Equal(got, []string{filepath.Base(intact)}) {
					t.Errorf("%s holds %v", intact, got)
				}
			}
		})
	}
}

func TestCopySavedPreservesOutboxReviewAcrossHandoverAtEveryStep(t *testing.T) {
	steps := []string{"before_claim_dbs", "after_claim_dbs", "after_copy_ledger", "after_copy_dbs"}
	for _, triggerStep := range steps {
		t.Run(triggerStep, func(t *testing.T) {
			source, destination := t.TempDir(), t.TempDir()
			chat := filepath.Join(source, "chat")
			saveChat(t, chat, "a")
			dbPath := filepath.Join(chat, "a.sqlite")

			// Seed a committed review in a.sqlite's howl_outbox before backup begins.
			dbA := openSaved(t, dbPath)
			_, err := dbA.ExecContext(t.Context(), `
				CREATE TABLE howl_outbox(id TEXT NOT NULL PRIMARY KEY, payload TEXT NOT NULL);
				INSERT INTO howl_outbox VALUES('plan-1', '{"plan":"plan-1"}');
			`)
			testutil.FailErr(t, "seed howl_outbox", errors.Join(err, dbA.Close()))

			dir := NewDirectory(chat, nil)
			handoverDone := make(chan error, 1)
			handover := func() {
				// Handover writes the review into the ledger (under ledger write turn),
				// then clears howl_outbox from a.sqlite (under a.sqlite write claim).
				enqueued := make(chan error, 1)
				go func() {
					err := dir.useLedger(t.Context(), "rw", func(ledger *sql.DB) error {
						_, err := ledger.ExecContext(t.Context(),
							`INSERT OR IGNORE INTO reviews(owner, plan, target, state, payload, hunks) VALUES('a', 'plan-1', 'root-1', 'pending', X'7b7d', 1)`)
						return err
					})
					enqueued <- err
					if err != nil {
						handoverDone <- err
						return
					}
					release, err := dir.acquire(t.Context(), "a")
					if err != nil {
						handoverDone <- err
						return
					}
					defer release()
					db := openSaved(t, dbPath)
					_, delErr := db.ExecContext(t.Context(), `DELETE FROM howl_outbox WHERE id = 'plan-1'`)
					handoverDone <- errors.Join(delErr, db.Close())
				}()
				// Wait for the ledger enqueue step to complete before letting copyChat continue
				// at every step (the ledger is never held when copyChatHook runs, so this cannot
				// deadlock and exercises every handover race window deterministically).
				testutil.FailErr(t, "handover enqueue", <-enqueued)
				// Also test a newly activated database arriving right before claiming.
				if triggerStep == "before_claim_dbs" {
					releaseB, err := dir.acquire(t.Context(), "b")
					testutil.FailErr(t, "acquire b", err)
					err = dir.useLedger(t.Context(), "rw", func(ledger *sql.DB) error {
						_, err := ledger.ExecContext(t.Context(), `INSERT INTO activations VALUES('b', 1)`)
						return err
					})
					testutil.FailErr(t, "activate b", err)
					savedRows(t, filepath.Join(chat, "b.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('b')")
					releaseB()
				}
			}

			triggered := false
			err = copySavedWithHook(t.Context(), source, destination, func(string) error { return nil }, func(step string) {
				if step == triggerStep && !triggered {
					triggered = true
					handover()
				}
			})
			testutil.FailErr(t, "CopySaved at "+triggerStep, err)
			if !triggered {
				t.Fatalf("hook never reached step %q", triggerStep)
			}
			testutil.FailErr(t, "concurrent handover at "+triggerStep, <-handoverDone)

			// Restore: verify every database named by the copied ledger exists in the copy,
			// and replay any outbox rows into the restored ledger (deduplicated by plan ID).
			restoredChat := filepath.Join(destination, "chat")
			restoredLedgerPath := filepath.Join(restoredChat, ledgerName)
			known, err := activated(t.Context(), restoredLedgerPath)
			testutil.FailErr(t, "activated in restored ledger", err)
			if len(known) == 0 {
				t.Fatalf("restored ledger has no activations")
			}
			restoredLedger, err := openLedger(t.Context(), restoredChat, "rw")
			testutil.FailErr(t, "open restored ledger", err)
			defer func() { _ = restoredLedger.Close() }()

			for key := range known {
				copiedDBPath := filepath.Join(restoredChat, key+".sqlite")
				if _, err := os.Stat(copiedDBPath); err != nil {
					t.Fatalf("database %q named by restored ledger is missing: %v", key, err)
				}
				if got := savedRows(t, copiedDBPath, ""); !slices.Equal(got, []string{key}) {
					t.Fatalf("restored database %q rows = %v, want [%s]", key, got, key)
				}
				db := openSaved(t, copiedDBPath)
				var hasOutbox bool
				testutil.FailErr(t, "check outbox table", db.QueryRowContext(t.Context(),
					`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='howl_outbox')`).Scan(&hasOutbox))
				if hasOutbox {
					func() {
						rows, err := db.QueryContext(t.Context(), `SELECT id FROM howl_outbox`)
						testutil.FailErr(t, "read restored outbox", err)
						defer func() { _ = rows.Close() }()
						for rows.Next() {
							var planID string
							testutil.FailErr(t, "scan outbox id", rows.Scan(&planID))
							_, err = restoredLedger.ExecContext(t.Context(),
								`INSERT OR IGNORE INTO reviews(owner, plan, target, state, payload, hunks) VALUES(?, ?, 'root-1', 'pending', X'7b7d', 1)`,
								key, planID)
							testutil.FailErr(t, "replay outbox into restored ledger", err)
						}
						testutil.FailErr(t, "outbox rows", rows.Err())
					}()
				}
				testutil.FailErr(t, "close restored db", db.Close())
			}

			var offered int
			testutil.FailErr(t, "count offered reviews", restoredLedger.QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM reviews WHERE plan = 'plan-1'`).Scan(&offered))
			if offered != 1 {
				t.Fatalf("after restore at step %s: plan-1 offered %d times, want 1", triggerStep, offered)
			}
		})
	}
}

func TestCopyChatIgnoresUnsafeLedgerOwnersAndCopiesLateDatabase(t *testing.T) {
	sourceRoot := t.TempDir()
	chat := filepath.Join(sourceRoot, "chat")
	otherChat := filepath.Join(sourceRoot, "other")
	saveChat(t, chat, "a")
	saveChat(t, otherChat, "secret")

	// Place files outside chat that unsafe ledger owners would target, and make
	// them unreadable so any attempt to read outside chat fails immediately.
	escapeFile := filepath.Join(sourceRoot, "escape.sqlite")
	savedRows(t, escapeFile, "CREATE TABLE saved(value); INSERT INTO saved VALUES('escape')")
	otherSecret := filepath.Join(otherChat, "secret.sqlite")
	testutil.FailErr(t, "chmod escape", os.Chmod(escapeFile, 0o000))
	t.Cleanup(func() { _ = os.Chmod(escapeFile, 0o600) })
	testutil.FailErr(t, "chmod other secret", os.Chmod(otherSecret, 0o000))
	t.Cleanup(func() { _ = os.Chmod(otherSecret, 0o600) })

	// Also place a file named ".sqlite" inside chat to verify an empty owner
	// cannot match it.
	savedRows(t, filepath.Join(chat, ".sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('empty')")

	ledgerBase := strings.TrimSuffix(ledgerName, ".sqlite")
	ledger, err := openLedger(t.Context(), chat, "rw")
	testutil.FailErr(t, "open ledger", err)
	for _, badOwner := range []string{"../escape", "../other/secret", ledgerBase, ""} {
		_, err := ledger.ExecContext(t.Context(), "INSERT INTO activations VALUES(?, 1)", badOwner)
		testutil.FailErr(t, "insert bad owner "+badOwner, err)
	}
	testutil.FailErr(t, "close ledger", ledger.Close())

	destRoot := t.TempDir()
	destChat := filepath.Join(destRoot, "saved", "chat")

	// Activate and create database "b" between the first listing and copying
	// the ledger to verify late databases are still copied via the second listing.
	dir := NewDirectory(chat, nil)
	lateAdded := false
	files, err := copyChat(t.Context(), chat, destChat, func(step string) {
		if step == "before_claim_dbs" && !lateAdded {
			lateAdded = true
			releaseB, err := dir.acquire(t.Context(), "b")
			testutil.FailErr(t, "acquire b", err)
			err = dir.useLedger(t.Context(), "rw", func(l *sql.DB) error {
				_, err := l.ExecContext(t.Context(), "INSERT INTO activations VALUES('b', 1)")
				return err
			})
			testutil.FailErr(t, "activate b", err)
			savedRows(t, filepath.Join(chat, "b.sqlite"), "CREATE TABLE saved(value); INSERT INTO saved VALUES('b')")
			releaseB()
		}
	})
	testutil.FailErr(t, "copyChat", err)
	if !lateAdded {
		t.Fatal("late database hook never ran")
	}

	wantReported := map[string]int{
		filepath.Join(destChat, ledgerName): 1,
		filepath.Join(destChat, "a.sqlite"): 1,
		filepath.Join(destChat, "b.sqlite"): 1,
	}
	gotReported := map[string]int{}
	for _, f := range files {
		gotReported[f]++
	}
	if !maps.Equal(gotReported, wantReported) {
		t.Fatalf("reported files = %v, want %v", gotReported, wantReported)
	}

	// Walk the entire destination tree to verify nothing was written outside destChat.
	gotOnDisk := map[string]bool{}
	testutil.FailErr(t, "walk destRoot", filepath.WalkDir(destRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(destRoot, path)
		if err != nil {
			return err
		}
		gotOnDisk[filepath.ToSlash(rel)] = true
		return nil
	}))
	wantOnDisk := map[string]bool{
		"saved/chat/" + ledgerName: true,
		"saved/chat/a.sqlite":      true,
		"saved/chat/b.sqlite":      true,
	}
	if !maps.Equal(gotOnDisk, wantOnDisk) {
		t.Fatalf("files on disk under destRoot = %v, want %v", gotOnDisk, wantOnDisk)
	}

	for _, name := range []string{"a", "b"} {
		if got := savedRows(t, filepath.Join(destChat, name+".sqlite"), ""); !slices.Equal(got, []string{name}) {
			t.Errorf("copied %s holds %v, want [%s]", name, got, name)
		}
	}
}
