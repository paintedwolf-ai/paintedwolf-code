package declindex

import (
	"context"
	"database/sql"
	"strings"
)

const (
	// SQLite max host parameters is typically 32766; 256 rows * 8 cols = 2048 params.
	declFileInsertBatchSize = 256
	declRowInsertBatchSize  = 256
)

// insertFilesFast inserts a batch of file records into a transactionally verified
// empty store, avoiding per-file SELECT write_gen round-trips.
func insertFilesFast(ctx context.Context, tx *sql.Tx, parserVersion string, updates []fileUpdate, screen func(string) string) ([]string, error) {
	published := make([]string, 0, len(updates))
	const cols = 8
	args := make([]any, 0, declFileInsertBatchSize*cols)
	var b strings.Builder

	for start := 0; start < len(updates); start += declFileInsertBatchSize {
		end := min(start+declFileInsertBatchSize, len(updates))
		chunk := updates[start:end]

		b.Reset()
		b.WriteString("INSERT INTO decl_files(path, revision_key, content_sha256, settled, parser_version, state, error_msg, write_gen) VALUES ")
		args = args[:0]
		for i, u := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?,?,?,?,?)")
			args = append(args, u.path, u.revisionKey, u.contentSHA256, u.settled, parserVersion, string(u.state), screenString(screen, u.errorMsg), u.writeGen)
			published = append(published, u.path)
		}
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return nil, err
		}
	}
	return published, nil
}

// declRowBatcher streams declaration rows into multi-row INSERT statements
// using a fixed-size buffer without duplicating the caller's row slices.
type declRowBatcher struct {
	ctx    context.Context
	tx     *sql.Tx
	screen func(string) string
	buf    [declRowInsertBatchSize]DeclarationRow
	n      int
	args   []any
	sql    strings.Builder
}

func newDeclRowBatcher(ctx context.Context, tx *sql.Tx, screen func(string) string) *declRowBatcher {
	return &declRowBatcher{
		ctx:    ctx,
		tx:     tx,
		screen: screen,
		args:   make([]any, 0, declRowInsertBatchSize*7),
	}
}

func (w *declRowBatcher) Add(rows []DeclarationRow) error {
	for _, r := range rows {
		w.buf[w.n] = r
		w.n++
		if w.n == declRowInsertBatchSize {
			if err := w.Flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *declRowBatcher) Flush() error {
	if w.n == 0 {
		return nil
	}
	w.sql.Reset()
	w.sql.WriteString("INSERT INTO decl_rows(name, fold_key, kind, path, line, ordinal, revision_key) VALUES ")
	w.args = w.args[:0]
	for i := range w.n {
		if i > 0 {
			w.sql.WriteByte(',')
		}
		w.sql.WriteString("(?,?,?,?,?,?,?)")
		r := w.buf[i]
		name := screenString(w.screen, r.Name)
		foldKey := r.FoldKey
		if name != r.Name {
			foldKey = strings.ToLower(name)
		} else {
			foldKey = screenString(w.screen, foldKey)
		}
		w.args = append(w.args, name, foldKey, screenString(w.screen, r.Kind), screenString(w.screen, r.Path), r.Line, r.Ordinal, r.RevisionKey)
	}
	w.n = 0
	_, err := w.tx.ExecContext(w.ctx, w.sql.String(), w.args...)
	return err
}

// batchPathsDisjoint reports whether updates contains no duplicate paths and
// none of its paths already exist in decl_files within tx. This keeps multi-row
// fast insertion transactionally sound across every batch of a cold scan while
// falling back to write_gen-guarded upserts whenever an overlapping scan has
// already committed any path in the batch.
func batchPathsDisjoint(ctx context.Context, tx *sql.Tx, updates []fileUpdate) (bool, error) {
	seen := make(map[string]struct{}, len(updates))
	for _, u := range updates {
		if _, dup := seen[u.path]; dup {
			return false, nil
		}
		seen[u.path] = struct{}{}
	}
	var sb strings.Builder
	args := make([]any, 0, declFileInsertBatchSize)
	for start := 0; start < len(updates); start += declFileInsertBatchSize {
		end := min(start+declFileInsertBatchSize, len(updates))
		chunk := updates[start:end]
		sb.Reset()
		sb.WriteString("SELECT EXISTS(SELECT 1 FROM decl_files WHERE path IN (")
		args = args[:0]
		for i, u := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('?')
			args = append(args, u.path)
		}
		sb.WriteString("))")
		var exists int
		if err := tx.QueryRowContext(ctx, sb.String(), args...).Scan(&exists); err != nil {
			return false, err
		}
		if exists != 0 {
			return false, nil
		}
	}
	return true, nil
}
