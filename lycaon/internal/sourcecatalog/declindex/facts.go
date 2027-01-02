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
	// Files are in path order. Those that the reader calls unread have no digest.
	Files []FactFile
	// Partial says that Files can lack some, or that a listed file could not
	// be read.
	Partial bool
}

// ErrUnfilled reports that nothing reads the facts of these files.
var ErrUnfilled = errors.New("sourcecatalog: stored facts are incomplete")

// FactQuery is what a question about facts says beside the files it selects.
type FactQuery struct {
	// AdmitsDir keeps a walk out of directories that hold no admitted file.
	AdmitsDir func(relPath string) bool
	// AdmitsKey names the admission of the files. What one question proved
	// about them serves the next one with the same key.
	AdmitsKey string
	// Drafts holds the unsaved text of open documents by path.
	Drafts map[string][]byte
	// Unwatched checks every file, because the watch may not have caught up.
	Unwatched bool
	// MaxUnread is how many files are read before the answer. With more to read,
	// read is told which facts are missing, and is called again with those that
	// it asks for with filefacts.ErrUnread. Zero reads all.
	MaxUnread int
	// WaitForFill leaves every missing file to the shared background read.
	WaitForFill bool
	read        func(FactSnapshot) error
	unread      *filefacts.Unread
	screen      func(string) string
}

// keepsFailures reports whether files that failed and have not changed stay
// failed. A lookup cannot try them again. A question leaves that to the
// background, because a parse that ran out of time would take as long each time.
func (q Query) keepsFailures() bool {
	return q.WarmOnly || q.facts.read != nil && !q.BackgroundWarm
}

// ReadFacts brings the rows of req's files up to date and gives read one state
// of them. What read learned holds only when ReadFacts returns no error. The
// admission alone decides which files those are, so directories that wait to be
// asked for are read as well.
func (m *Manager) ReadFacts(ctx context.Context, key string, req Query, facts FactQuery, read func(FactSnapshot) error) (DeclarationResult, error) {
	screen, err := m.screenFunc(ctx)
	if err != nil {
		return DeclarationResult{}, err
	}
	facts.read = read
	facts.screen = screen
	req.facts, req.Boundary = facts, Boundary{}
	if facts.Unwatched {
		req.OpenCleanIndex, req.WatchState = nil, nil
	}
	return m.Enumerate(ctx, key, req)
}

// readFacts puts the facts of unsaved documents into the transaction of the
// question. It is always rolled back, so they are never stored.
func readFacts(ctx context.Context, db *sql.DB, q FactQuery, extractor DeclarationExtractor, partial bool, keep, admits func(relPath string) bool) (err error) {
	drafts := maps.Clone(q.Drafts)
	maps.DeleteFunc(drafts, func(path string, _ []byte) bool { return !admits(path) })
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: len(drafts) == 0})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	snapshot := FactSnapshot{Partial: partial}
	if err := listFactFiles(ctx, tx, func(f FactFile) {
		if _, unsaved := drafts[f.Path]; !unsaved && keep(f.Path) && !q.unread.Has(f.Path) {
			snapshot.Files = append(snapshot.Files, f)
		}
	}); err != nil {
		return err
	}
	for _, path := range q.unread.Paths() {
		if _, unsaved := drafts[path]; !unsaved {
			snapshot.Files = append(snapshot.Files, FactFile{Path: path})
		}
	}
	if len(drafts) > 0 {
		if q.screen == nil {
			return ErrSecretMatcherUnavailable
		}
		added, err := putDrafts(ctx, tx, extractor, drafts, q.screen)
		if err != nil {
			return err
		}
		snapshot.Files = append(snapshot.Files, added...)
	}
	slices.SortFunc(snapshot.Files, func(a, b FactFile) int { return strings.Compare(a.Path, b.Path) })
	snapshot.Reader = filefacts.NewReader(ctx, tx)
	snapshot.Reader.Unread = q.unread
	defer func() { err = errors.Join(err, snapshot.Reader.Close()) }()
	return q.read(snapshot)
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

func putDrafts(ctx context.Context, tx *sql.Tx, extractor DeclarationExtractor, drafts map[string][]byte, screen func(string) string) (files []FactFile, err error) {
	w := filefacts.NewWriter(ctx, tx)
	w.SetScreen(screen)
	defer func() { err = errors.Join(err, w.Close()) }()
	for _, path := range slices.Sorted(maps.Keys(drafts)) {
		ext := extractor.ExtractDeclarations(ctx, path, drafts[path])
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		state, _ := ext.outcome()
		if state == DeclarationStateError {
			ext.Facts = nil
		}
		if err := putFacts(w, fileUpdate{path: path, facts: ext.Facts}); err != nil {
			return nil, err
		}
		files = append(files, FactFile{Path: path, Digest: contentSHA256Hex(drafts[path]), State: state, Draft: true})
	}
	return files, nil
}
