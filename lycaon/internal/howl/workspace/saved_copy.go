package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// A write transaction and a copy of the same file exclude each other. SQLite
// would refuse one of the two, and a chat must not lose a commit to a backup.
// Both may reach the file through different links, so a claim names its real path.
var fileClaims = struct {
	sync.Mutex
	held map[string]*fileClaim
}{held: map[string]*fileClaim{}}

type fileClaim struct {
	copying bool
	done    chan struct{}
}

func claimFile(ctx context.Context, path string, copying bool) (func(), error) {
	path = fspath.CanonicalPath(path)
	if path == "" {
		return nil, ErrUnavailable
	}
	for {
		fileClaims.Lock()
		prior := fileClaims.held[path]
		if prior == nil {
			claim := &fileClaim{copying: copying, done: make(chan struct{})}
			fileClaims.held[path] = claim
			fileClaims.Unlock()
			return sync.OnceFunc(func() {
				fileClaims.Lock()
				defer fileClaims.Unlock()
				delete(fileClaims.held, path)
				close(claim.done)
			}), nil
		}
		fileClaims.Unlock()
		if !copying && !prior.copying {
			return nil, ErrBusy
		}
		select {
		case <-prior.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// claimWrite waits for a copy to end. A second writer is refused.
func claimWrite(ctx context.Context, path string) (func(), error) { return claimFile(ctx, path, false) }

// CopySaved writes a consistent copy of every chat's saved investigations below
// destination and reports each file. Each chat's existing databases are claimed
// before its ledger (matching the writer lock order so a backup and a writer or
// handover cannot deadlock), the ledger is copied first while those databases
// remain claimed, and each database is then copied and released. A review saved
// in a database's outbox before CopySaved begins is therefore present in the
// copied ledger, the copied database, or both (where handover deduplicates by
// ID), and every database the copied ledger records is present in the copy. A
// chat deleted meanwhile leaves nothing.
func CopySaved(ctx context.Context, source, destination string, copied func(path string) error) error {
	return copySavedWithHook(ctx, source, destination, copied, nil)
}

func copySavedWithHook(ctx context.Context, source, destination string, copied func(path string) error, onStep func(step string)) error {
	chats, err := os.ReadDir(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, chat := range chats {
		if !chat.IsDir() {
			continue
		}
		from, to := filepath.Join(source, chat.Name()), filepath.Join(destination, chat.Name())
		files, err := copyChat(ctx, from, to, onStep)
		if _, gone := os.Lstat(from); errors.Is(gone, os.ErrNotExist) {
			if err := os.RemoveAll(to); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("copy saved investigations of %s: %w", chat.Name(), err)
		}
		for _, file := range files {
			if err := copied(file); err != nil {
				return err
			}
		}
	}
	return nil
}

type chatDBEntry struct {
	name    string
	key     string
	srcPath string
	free    func()
}

// listChatDatabases lists non-empty regular SQLite database files in one chat
// folder, excluding the ledger itself. File names come only from the folder
// listing, never from ledger contents.
func listChatDatabases(from string) ([]chatDBEntry, error) {
	entries, err := os.ReadDir(from)
	if err != nil {
		return nil, err
	}
	var dbs []chatDBEntry
	for _, entry := range entries {
		name := entry.Name()
		key, image := strings.CutSuffix(name, ".sqlite")
		if !image || key == "" || name == ledgerName {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		dbs = append(dbs, chatDBEntry{
			name:    name,
			key:     key,
			srcPath: filepath.Join(from, name),
		})
	}
	return dbs, nil
}

// copyListedDatabases copies each listed database that has not yet been copied
// and is recorded by known (or all of them when known is nil), releasing any
// pre-acquired file claim as each entry finishes.
func copyListedDatabases(ctx context.Context, dbs []chatDBEntry, to string, known, copiedKeys map[string]bool) ([]string, error) {
	var files []string
	for i := range dbs {
		db := &dbs[i]
		if !copiedKeys[db.key] && (known == nil || known[db.key]) {
			dst := filepath.Join(to, db.name)
			var err error
			if db.free != nil {
				err = copyClaimedFile(ctx, db.srcPath, dst)
			} else {
				err = copyFile(ctx, db.srcPath, dst)
			}
			if err != nil {
				return nil, err
			}
			files = append(files, dst)
			copiedKeys[db.key] = true
		}
		if db.free != nil {
			db.free()
			db.free = nil
		}
	}
	return files, nil
}

// copyChat keeps the databases the chat's ledger records, or all of them if the
// ledger is lost, damaged or empty and cannot say. Existing databases are
// claimed in sorted order before the ledger is claimed and copied, so a
// concurrent outbox handover cannot remove a review from a database before
// either the database or the ledger captures it, and lock order matches writers
// (database before ledger).
func copyChat(ctx context.Context, from, to string, onStep func(step string)) ([]string, error) {
	notify := func(step string) {
		if onStep != nil {
			onStep(step)
		}
	}
	dbs, err := listChatDatabases(from)
	if err != nil {
		return nil, err
	}
	defer func() {
		for i := len(dbs) - 1; i >= 0; i-- {
			if dbs[i].free != nil {
				dbs[i].free()
			}
		}
	}()

	notify("before_claim_dbs")
	for i := range dbs {
		free, err := claimFile(ctx, dbs[i].srcPath, true)
		if err != nil {
			return nil, err
		}
		dbs[i].free = free
	}
	notify("after_claim_dbs")

	var files []string
	var known map[string]bool
	ledgerSrc := filepath.Join(from, ledgerName)
	if _, err := os.Lstat(ledgerSrc); err == nil {
		ledgerDst := filepath.Join(to, ledgerName)
		if err := copyFile(ctx, ledgerSrc, ledgerDst); err != nil {
			return nil, err
		}
		if known, err = activated(ctx, ledgerDst); err != nil && !damaged(err) {
			return nil, err
		}
		files = append(files, ledgerDst)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	notify("after_copy_ledger")

	copiedKeys := make(map[string]bool, len(dbs))
	copied, err := copyListedDatabases(ctx, dbs, to, known, copiedKeys)
	if err != nil {
		return nil, err
	}
	files = append(files, copied...)
	notify("after_copy_dbs")

	// A database activated between the first listing and copying the ledger
	// appears in known without having been claimed above. Re-list the folder
	// so every copied file name still comes strictly from the folder listing.
	if known != nil {
		later, err := listChatDatabases(from)
		if err != nil {
			return nil, err
		}
		extras, err := copyListedDatabases(ctx, later, to, known, copiedKeys)
		if err != nil {
			return nil, err
		}
		files = append(files, extras...)
	}
	return files, nil
}

// damaged reports a file SQLite cannot read as a database.
func damaged(err error) bool {
	var refused *sqlite.Error
	return errors.As(err, &refused) && (refused.Code()&0xff == sqlite3.SQLITE_NOTADB || refused.Code()&0xff == sqlite3.SQLITE_CORRUPT)
}

// activated lists the databases a copied ledger records, or nil if the ledger
// has no such record yet.
func activated(ctx context.Context, ledger string) (known map[string]bool, err error) {
	uri, err := ledgerURI(ledger, "ro")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var recorded bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='activations')").Scan(&recorded); err != nil || !recorded {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SELECT owner FROM activations")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	known = map[string]bool{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		known[key] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return known, nil
}

// copyFile reads through SQLite, which finishes an interrupted transaction and
// keeps its locks on the file. A file SQLite cannot read as a database holds no
// such lock and is kept byte for byte, so damage in one chat neither stops a
// backup nor loses what could still be rescued.
func copyFile(ctx context.Context, from, to string) error {
	free, err := claimFile(ctx, from, true)
	if err != nil {
		return err
	}
	defer free()
	return copyClaimedFile(ctx, from, to)
}

func copyClaimedFile(ctx context.Context, from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	if err := copyDatabase(ctx, from, to); !damaged(err) {
		return err
	}
	return copyBytes(from, to)
}

func copyDatabase(ctx context.Context, from, to string) (err error) {
	uri, err := ledgerURI(from, "rw")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	return conn.Raw(func(raw any) (err error) {
		source, ok := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("SQLite driver does not support online backup")
		}
		backup, err := source.NewBackup(to)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, backup.Finish()) }()
		for more := true; more; {
			if err := ctx.Err(); err != nil {
				return err
			}
			if more, err = backup.Step(256); err != nil {
				return err
			}
		}
		return nil
	})
}

func copyBytes(from, to string) (err error) {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return fssync.File(out)
}
