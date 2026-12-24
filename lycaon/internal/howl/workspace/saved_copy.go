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
// destination and reports each file. A chat's ledger is copied before its
// databases, so the copy never records a database it does not hold. A review
// that is applied between the two is in neither. A chat deleted meanwhile leaves
// nothing.
func CopySaved(ctx context.Context, source, destination string, copied func(path string) error) error {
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
		files, err := copyChat(ctx, from, to)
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

// copyChat keeps the databases the chat's ledger records, or all of them if the
// ledger is lost, damaged or empty and cannot say.
func copyChat(ctx context.Context, from, to string) ([]string, error) {
	var files []string
	var known map[string]bool
	if _, err := os.Lstat(filepath.Join(from, ledgerName)); err == nil {
		ledger := filepath.Join(to, ledgerName)
		if err := copyFile(ctx, filepath.Join(from, ledgerName), ledger); err != nil {
			return nil, err
		}
		if known, err = activated(ctx, ledger); err != nil && !damaged(err) {
			return nil, err
		}
		files = append(files, ledger)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		key, image := strings.CutSuffix(entry.Name(), ".sqlite")
		if !image || entry.Name() == ledgerName || known != nil && !known[key] {
			continue
		}
		if info, err := entry.Info(); err != nil {
			return nil, err
		} else if !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		path := filepath.Join(to, entry.Name())
		if err := copyFile(ctx, filepath.Join(from, entry.Name()), path); err != nil {
			return nil, err
		}
		files = append(files, path)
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
