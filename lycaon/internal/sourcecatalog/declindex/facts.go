package declindex

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
)

// FactFile is a file that a question about stored facts can use.
type FactFile struct {
	Path, Digest string
	State        DeclarationState
	Draft        bool
}

// FactSnapshot is one state of the stored facts, with the unsaved text of open
// documents in place of their files.
type FactSnapshot struct {
	Reader *filefacts.Reader
	// Files are in path order.
	Files []FactFile
	// Partial says that Files can lack some, or that a listed file could not
	// be read.
	Partial bool
}

// ErrUnfilled reports that too many files have no stored facts yet.
var ErrUnfilled = errors.New("sourcecatalog: stored facts are incomplete")

// ReadFacts brings the rows of req's files up to date and gives read one state
// of them. What read learned holds only when ReadFacts returns no error. With
// more than maxUnread files to read first it returns ErrUnfilled; zero reads all.
func (m *Manager) ReadFacts(ctx context.Context, key string, req Query, maxUnread int, read func(FactSnapshot) error) (DeclarationResult, error) {
	if m != nil && maxUnread > 0 {
		store, err := m.StoreFor(key, req.ProjectID, req.RootID, req.RootPath)
		if err != nil {
			return DeclarationResult{}, err
		}
		if store.isWarming() {
			return DeclarationResult{}, ErrUnfilled
		}
	}
	req.readFacts, req.maxUnread = read, maxUnread
	return m.Enumerate(ctx, key, req)
}

// readFacts puts the facts of unsaved documents into the transaction of the
// question. It is always rolled back, so they are never stored.
func readFacts(ctx context.Context, db *sql.DB, req Query, extractor DeclarationExtractor, drafts map[string][]byte, partial bool, keep func(relPath string) bool) (err error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: len(drafts) == 0})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	snapshot := FactSnapshot{Partial: partial}
	if err := listFactFiles(ctx, tx, func(f FactFile) {
		if keep(f.Path) {
			snapshot.Files = append(snapshot.Files, f)
		}
	}); err != nil {
		return err
	}
	if len(drafts) > 0 {
		added, err := putDrafts(ctx, tx, extractor, drafts)
		if err != nil {
			return err
		}
		snapshot.Files = append(snapshot.Files, added...)
		slices.SortFunc(snapshot.Files, func(a, b FactFile) int { return strings.Compare(a.Path, b.Path) })
	}
	snapshot.Reader = filefacts.NewReader(ctx, tx)
	defer func() { err = errors.Join(err, snapshot.Reader.Close()) }()
	return req.readFacts(snapshot)
}

func listFactFiles(ctx context.Context, tx *sql.Tx, visit func(FactFile)) error {
	rows, err := tx.QueryContext(ctx, "SELECT path, content_sha256, state FROM decl_files ORDER BY path")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f FactFile
		if err := rows.Scan(&f.Path, &f.Digest, &f.State); err != nil {
			return err
		}
		visit(f)
	}
	return rows.Err()
}

func putDrafts(ctx context.Context, tx *sql.Tx, extractor DeclarationExtractor, drafts map[string][]byte) (files []FactFile, err error) {
	w := filefacts.NewWriter(ctx, tx)
	defer func() { err = errors.Join(err, w.Close()) }()
	for _, path := range slices.Sorted(maps.Keys(drafts)) {
		ext := extractor.ExtractDeclarations(ctx, path, drafts[path])
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := putFacts(w, fileUpdate{path: path, facts: ext.Facts}); err != nil {
			return nil, err
		}
		files = append(files, FactFile{Path: path, Digest: contentSHA256Hex(drafts[path]), State: DeclarationStateComplete, Draft: true})
	}
	return files, nil
}
