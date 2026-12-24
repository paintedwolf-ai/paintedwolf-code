package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
)

const (
	busyTimeoutMS    = 10000
	journalSizeLimit = 64 << 20
)

// declarationStates is every persisted state. issueStates are the states
// whose files carry no usable declarations; the partial index covers them.
var (
	declarationStates = []DeclarationState{DeclarationStateComplete, DeclarationStateEmpty, DeclarationStateError, DeclarationStateOversized}
	issueStates       = []DeclarationState{DeclarationStateError, DeclarationStateOversized}
	issueStateList    = sqlStateList(issueStates)
	withIssueStates   = strings.NewReplacer("{issue_states}", issueStateList)

	// The issue queries read through the partial decl_files_issues index.
	selectFileIssuesSQL = withIssueStates.Replace(`SELECT path, state, error_msg FROM decl_files INDEXED BY decl_files_issues WHERE state IN ({issue_states}) ORDER BY path`)
	countFileIssuesSQL  = withIssueStates.Replace(`SELECT COUNT(*) FROM decl_files INDEXED BY decl_files_issues WHERE state IN ({issue_states})`)
)

// sqlStateList renders states as a SQL literal list such as 'error','oversized'.
func sqlStateList(states []DeclarationState) string {
	quoted := make([]string, len(states))
	for i, s := range states {
		quoted[i] = "'" + string(s) + "'"
	}
	return strings.Join(quoted, ",")
}

// schema is the derived SQLite schema for persisted per-revision source
// declarations. No source line text or credential values are stored.
// The incarnation belongs only to this derived database. It survives handle
// eviction but changes if the database is recreated, including inode reuse.
var schema = strings.NewReplacer("{states}", sqlStateList(declarationStates), "{issue_states}", issueStateList).Replace(`
CREATE TABLE IF NOT EXISTS decl_incarnation (
    id INTEGER PRIMARY KEY CHECK(id=1),
    token BLOB NOT NULL CHECK(length(token)=16)
);
INSERT INTO decl_incarnation(id, token)
    SELECT 1, randomblob(16) WHERE NOT EXISTS(SELECT 1 FROM decl_incarnation);
CREATE TABLE IF NOT EXISTS decl_meta (
	id INTEGER PRIMARY KEY CHECK(id=1),
	parser_version TEXT NOT NULL,
	revision INTEGER NOT NULL,
	total_files INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS decl_files (
	path TEXT PRIMARY KEY,
	revision_key TEXT NOT NULL,
	content_sha256 TEXT NOT NULL DEFAULT '',
	settled INTEGER NOT NULL DEFAULT 0,
	parser_version TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ({states})),
	error_msg TEXT NOT NULL DEFAULT '',
	write_gen INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS decl_files_issues ON decl_files(path) WHERE state IN ({issue_states});
CREATE TABLE IF NOT EXISTS decl_rows (
	name TEXT NOT NULL,
	fold_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	path TEXT NOT NULL,
	line INTEGER NOT NULL,
	ordinal INTEGER NOT NULL,
	revision_key TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS decl_by_name ON decl_rows(name, path, line, kind, ordinal);
CREATE INDEX IF NOT EXISTS decl_by_fold ON decl_rows(fold_key, path, line, kind, ordinal);
CREATE INDEX IF NOT EXISTS decl_by_path ON decl_rows(path);
`) + filefacts.Schema

// openDB opens and initializes a declaration SQLite database in a single DDL transaction.
func openDB(ctx context.Context, file string) (*sql.DB, error) {
	return connectDB(ctx, file, true)
}

// Warm probes can lease an existing database but must not initialize one.
func connectDB(ctx context.Context, file string, initialize bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: file}
	mode := "rw"
	if initialize {
		mode = "rwc&_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)"
	}
	db, err := catalogdb.OpenCatalog(u.String() + fmt.Sprintf(
		"?mode=%s&_txlock=immediate&_pragma=busy_timeout(%d)&_pragma=cache_size(-4096)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(%d)&_pragma=temp_store(MEMORY)",
		mode, busyTimeoutMS, journalSizeLimit,
	))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if !initialize {
		return db, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// queryer is a database handle or a transaction.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// readMeta reads the singleton decl_meta record.
func readMeta(ctx context.Context, q queryer) (metaRecord, error) {
	var meta metaRecord
	err := q.QueryRowContext(ctx, "SELECT parser_version, revision, total_files FROM decl_meta WHERE id=1").
		Scan(&meta.parserVersion, &meta.revision, &meta.totalFiles)
	return meta, err
}

// ensureParserVersion checks decl_meta.parser_version and atomically discards
// stale persisted rows if the parser version changed.
func ensureParserVersion(ctx context.Context, db *sql.DB, parserVersion string) (metaRecord, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return metaRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	meta, err := readMeta(ctx, tx)
	created := errors.Is(err, sql.ErrNoRows)
	if err != nil && !created {
		return metaRecord{}, false, err
	}
	if meta.parserVersion == parserVersion && !created {
		return meta, false, nil
	}

	if !created {
		for _, stale := range []string{"DELETE FROM decl_rows", "DELETE FROM decl_files"} {
			if _, err := tx.ExecContext(ctx, stale); err != nil {
				return metaRecord{}, false, err
			}
		}
		if err := filefacts.Reset(ctx, tx); err != nil {
			return metaRecord{}, false, err
		}
	}
	next := metaRecord{parserVersion: parserVersion, revision: meta.revision + 1}
	if _, err := tx.ExecContext(ctx,
		"INSERT OR REPLACE INTO decl_meta(id, parser_version, revision, total_files) VALUES(1, ?, ?, 0)",
		next.parserVersion, next.revision,
	); err != nil {
		return metaRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return metaRecord{}, false, err
	}
	return next, !created, nil
}

const selectFilesSQL = "SELECT path, revision_key, content_sha256, settled, parser_version, state, error_msg, write_gen FROM decl_files"

func scanFileRecord(row interface{ Scan(dest ...any) error }) (fileRecord, error) {
	var rec fileRecord
	err := row.Scan(&rec.path, &rec.revisionKey, &rec.contentSHA256, &rec.settled, &rec.parserVersion, &rec.state, &rec.errorMsg, &rec.writeGen)
	return rec, err
}

// loadFiles loads all persisted decl_files entries and the maximum observed write_gen.
func loadFiles(ctx context.Context, db *sql.DB) (map[string]fileRecord, uint64, error) {
	rows, err := db.QueryContext(ctx, selectFilesSQL)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]fileRecord)
	var maxGen uint64
	for rows.Next() {
		rec, err := scanFileRecord(rows)
		if err != nil {
			return nil, maxGen, err
		}
		if rec.writeGen > maxGen {
			maxGen = rec.writeGen
		}
		out[rec.path] = rec
	}
	return out, maxGen, rows.Err()
}

// loadFilesForPaths loads persisted decl_files entries for a bounded path slice.
func loadFilesForPaths(ctx context.Context, db *sql.DB, paths []string) (map[string]fileRecord, error) {
	out := make(map[string]fileRecord, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	stmt, err := db.PrepareContext(ctx, selectFilesSQL+" WHERE path=?")
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range paths {
		rec, err := scanFileRecord(stmt.QueryRowContext(ctx, p))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[rec.path] = rec
	}
	return out, nil
}

// applyUpdates atomically replaces per-file declarations and removes tombstoned
// paths in a single SQLite transaction, enforcing monotonic write_gen so an
// older scan finishing last can never overwrite newer rows. The revision
// advances only when an answer changes, not when a scan confirms one.
func applyUpdates(ctx context.Context, db *sql.DB, parserVersion string, scanGen uint64, updates []fileUpdate, tombstones []string, fastInsert bool) (uint64, []string, error) {
	if len(updates) == 0 && len(tombstones) == 0 {
		var rev uint64
		_ = db.QueryRowContext(ctx, "SELECT revision FROM decl_meta WHERE id=1").Scan(&rev)
		return rev, nil, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	facts := filefacts.NewWriter(ctx, tx)
	defer func() { _ = facts.Close() }()

	var publishedPaths []string
	changed, useFastInsert := false, false
	if fastInsert && len(tombstones) == 0 && len(updates) > 0 {
		disjoint, err := batchPathsDisjoint(ctx, tx, updates)
		if err != nil {
			return 0, nil, err
		}
		useFastInsert = disjoint
	}

	if useFastInsert {
		changed = true
		publishedPaths, err = insertFilesFast(ctx, tx, parserVersion, updates)
		if err != nil {
			return 0, nil, err
		}
		batcher := newDeclRowBatcher(ctx, tx)
		for _, u := range updates {
			if err := putFacts(facts, u); err != nil {
				return 0, nil, err
			}
			if u.state != DeclarationStateComplete {
				continue
			}
			if err := batcher.Add(u.rows); err != nil {
				return 0, nil, err
			}
		}
		if err := batcher.Flush(); err != nil {
			return 0, nil, err
		}
	} else {
		delRows, err := tx.PrepareContext(ctx, "DELETE FROM decl_rows WHERE path=?")
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = delRows.Close() }()

		delFileGuarded, err := tx.PrepareContext(ctx, "DELETE FROM decl_files WHERE path=? AND write_gen<=?")
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = delFileGuarded.Close() }()

		for _, rel := range tombstones {
			res, err := delFileGuarded.ExecContext(ctx, rel, scanGen)
			if err != nil {
				return 0, nil, err
			}
			if affected, _ := res.RowsAffected(); affected > 0 {
				if _, err := delRows.ExecContext(ctx, rel); err != nil {
					return 0, nil, err
				}
				if err := facts.Remove(rel); err != nil {
					return 0, nil, err
				}
				changed = true
				publishedPaths = append(publishedPaths, rel)
			}
		}

		if len(updates) > 0 {
			current, err := tx.PrepareContext(ctx, selectFilesSQL+" WHERE path=?")
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = current.Close() }()

			upsertFile, err := tx.PrepareContext(ctx,
				`INSERT INTO decl_files(path, revision_key, content_sha256, settled, parser_version, state, error_msg, write_gen)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(path) DO UPDATE SET
			   revision_key=excluded.revision_key,
			   content_sha256=excluded.content_sha256,
			   settled=excluded.settled,
			   parser_version=excluded.parser_version,
			   state=excluded.state,
			   error_msg=excluded.error_msg,
			   write_gen=excluded.write_gen`)
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = upsertFile.Close() }()

			batcher := newDeclRowBatcher(ctx, tx)
			for _, u := range updates {
				rec, err := scanFileRecord(current.QueryRowContext(ctx, u.path))
				existed := err == nil
				if existed && rec.writeGen > u.writeGen {
					// Newer generation already published for this path: do not overwrite.
					continue
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return 0, nil, err
				}
				confirmed := existed && rec.answersAs(parserVersion, u)
				if existed && !confirmed {
					if _, err := delRows.ExecContext(ctx, u.path); err != nil {
						return 0, nil, err
					}
				}
				if _, err := upsertFile.ExecContext(ctx, u.path, u.revisionKey, u.contentSHA256, u.settled, parserVersion, string(u.state), u.errorMsg, u.writeGen); err != nil {
					return 0, nil, err
				}
				publishedPaths = append(publishedPaths, u.path)
				if confirmed {
					continue
				}
				changed = true
				if err := putFacts(facts, u); err != nil {
					return 0, nil, err
				}
				// Never persist declaration rows for errored/partial/oversized files.
				if u.state != DeclarationStateComplete {
					continue
				}
				if err := batcher.Add(u.rows); err != nil {
					return 0, nil, err
				}
			}
			if err := batcher.Flush(); err != nil {
				return 0, nil, err
			}
		}
	}

	var revision uint64
	if !changed {
		meta, err := readMeta(ctx, tx)
		if err != nil {
			return 0, nil, err
		}
		revision = meta.revision
	} else if err := tx.QueryRowContext(ctx,
		`UPDATE decl_meta SET revision=revision+1, total_files=(SELECT COUNT(*) FROM decl_files) WHERE id=1 AND parser_version=? RETURNING revision`, parserVersion,
	).Scan(&revision); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return revision, publishedPaths, nil
}

func putFacts(w *filefacts.Writer, u fileUpdate) error {
	if u.facts == nil {
		return w.Remove(u.path)
	}
	return w.Put(u.facts)
}

// answersAs reports that an update repeats what the stored record already
// answers. Declaration rows carry the file's revision key, so only a file
// without rows keeps its answer when that key moves.
func (rec fileRecord) answersAs(parserVersion string, u fileUpdate) bool {
	return rec.parserVersion == parserVersion && rec.state == u.state && rec.errorMsg == u.errorMsg &&
		rec.contentSHA256 == u.contentSHA256 &&
		(u.state != DeclarationStateComplete || rec.revisionKey == u.revisionKey)
}

// settleFiles marks rows whose digest was confirmed after their margin. The
// guards leave a row alone if another scan replaced it since it was read. The
// inventory's revision does not move, because no declaration changed.
func settleFiles(ctx context.Context, db *sql.DB, recs []fileRecord) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, "UPDATE decl_files SET settled=1 WHERE path=? AND write_gen=? AND revision_key=? AND content_sha256=?")
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, rec := range recs {
		if _, err := stmt.ExecContext(ctx, rec.path, rec.writeGen, rec.revisionKey, rec.contentSHA256); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// loadFileIssues scans ONLY errored or oversized files via the partial
// decl_files_issues index (0 rows on a healthy repository), avoiding an O(N)
// full decl_files load on the warm selective fast path.
func loadFileIssues(ctx context.Context, db *sql.DB) ([]fileIssue, error) {
	rows, err := db.QueryContext(ctx, selectFileIssuesSQL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []fileIssue
	for rows.Next() {
		var item fileIssue
		var state string
		if err := rows.Scan(&item.path, &state, &item.errorMsg); err != nil {
			return nil, err
		}
		item.state = DeclarationState(state)
		out = append(out, item)
	}
	return out, rows.Err()
}

func distinctRunes(s string, maxCount int) []rune {
	var out []rune
	for _, r := range s {
		if !slices.Contains(out, r) {
			out = append(out, r)
			if len(out) >= maxCount {
				break
			}
		}
	}
	return out
}

func runeSubseqMatch(haystack, needle string) bool {
	ok, _ := runeSubseqMatchSteps(haystack, needle)
	return ok
}

func runeSubseqMatchSteps(haystack, needle string) (bool, int64) {
	if needle == "" {
		return true, 0
	}
	nr := []rune(needle)
	ni := 0
	var steps int64
	for _, hr := range haystack {
		steps++
		if hr == nr[ni] {
			ni++
			if ni == len(nr) {
				return true, steps
			}
		}
	}
	return false, steps
}

// prefixUpperBound computes the smallest byte string strictly greater than all
// strings starting with prefix, or ("", false) when all bytes are 0xFF.
func prefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			out := make([]byte, i+1)
			copy(out, b[:i])
			out[i] = b[i] + 1
			return string(out), true
		}
	}
	return "", false
}

// queryPersisted returns the stored declarations that req names in the files
// that keep accepts, with the rows examined and the subsequence steps taken.
func queryPersisted(ctx context.Context, q queryer, req Query, keep func(relPath string) bool) ([]DeclarationRow, int64, int64, error) {
	var (
		args       []any
		subseqNeed string
	)
	column, index, fold := "name", "decl_by_name", func(s string) string { return s }
	if req.FoldCase {
		column, index, fold = "fold_key", "decl_by_fold", strings.ToLower
	}
	where := ""
	switch {
	case req.Name != "":
		where, args = " WHERE "+column+"=?", []any{fold(req.Name)}
	case req.Prefix != "":
		prefix := fold(req.Prefix)
		where, args = " WHERE "+column+">=?", []any{prefix}
		if upper, ok := prefixUpperBound(prefix); ok {
			where, args = where+" AND "+column+"<?", append(args, upper)
		}
	case req.Subseq != "":
		index = ""
		subseqNeed = fold(req.Subseq)
		// The prefilter tests distinct runes and stays linear; a GLOB pattern
		// would backtrack on repeated characters.
		var conds []string
		for _, r := range distinctRunes(subseqNeed, 4) {
			conds = append(conds, "instr("+column+", ?) > 0")
			args = append(args, string(r))
		}
		where = " WHERE " + strings.Join(conds, " AND ")
	default:
		index = "decl_by_name"
	}
	from := " FROM decl_rows"
	if index != "" {
		from += " INDEXED BY " + index
	}
	query := "SELECT name, fold_key, kind, path, line, ordinal, revision_key" + from + where + " ORDER BY name, path, line, kind, ordinal"

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { _ = rows.Close() }()

	var out []DeclarationRow
	var examined int64
	var subseqSteps int64
	for rows.Next() {
		var r DeclarationRow
		if err := rows.Scan(&r.Name, &r.FoldKey, &r.Kind, &r.Path, &r.Line, &r.Ordinal, &r.RevisionKey); err != nil {
			return nil, examined, subseqSteps, err
		}
		examined++
		if subseqNeed != "" {
			hay := r.Name
			if req.FoldCase {
				hay = r.FoldKey
			}
			ok, steps := runeSubseqMatchSteps(hay, subseqNeed)
			subseqSteps += steps
			if !ok {
				continue
			}
		}
		if !keep(r.Path) {
			continue
		}
		if req.RowBudget != nil {
			if err := req.RowBudget(DeclarationRowBytes(r)); err != nil {
				return nil, examined, subseqSteps, err
			}
		}
		out = append(out, r)
	}
	return out, examined, subseqSteps, rows.Err()
}
