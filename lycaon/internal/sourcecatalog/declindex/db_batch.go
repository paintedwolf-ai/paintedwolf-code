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
func insertFilesFast(ctx context.Context, tx *sql.Tx, parserVersion string, updates []fileUpdate) ([]string, error) {
	published := make([]string, 0, len(updates))
	const cols = 8
	args := make([]any, 0, declFileInsertBatchSize*cols)
	var b strings.Builder

	for start := 0; start < len(updates); start += declFileInsertBatchSize {
		end := min(start+declFileInsertBatchSize, len(updates))
		chunk := updates[start:end]

		b.Reset()
		b.WriteString("INSERT INTO decl_files(path, revision_key, content_sha256, parser_version, state, error_msg, verified_seq, write_gen) VALUES ")
		args = args[:0]
		for i, u := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?,?,?,?,?)")
			args = append(args, u.path, u.revisionKey, u.contentSHA256, parserVersion, string(u.state), u.errorMsg, u.verifiedSeq, u.writeGen)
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
	ctx  context.Context
	tx   *sql.Tx
	buf  [declRowInsertBatchSize]DeclarationRow
	n    int
	args []any
	sql  strings.Builder
}

func newDeclRowBatcher(ctx context.Context, tx *sql.Tx) *declRowBatcher {
	return &declRowBatcher{
		ctx:  ctx,
		tx:   tx,
		args: make([]any, 0, declRowInsertBatchSize*7),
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
		w.args = append(w.args, r.Name, r.FoldKey, r.Kind, r.Path, r.Line, r.Ordinal, r.RevisionKey)
	}
	w.n = 0
	_, err := w.tx.ExecContext(w.ctx, w.sql.String(), w.args...)
	return err
}
