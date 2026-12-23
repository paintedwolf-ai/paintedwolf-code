package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	catalogdb "github.com/lycaon/lycaon/internal/db"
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
	updated_at INTEGER NOT NULL,
	catalog_instance INTEGER NOT NULL DEFAULT 0,
	catalog_revision INTEGER NOT NULL DEFAULT 0,
	verified_seq INTEGER NOT NULL DEFAULT 0,
	verified_scope INTEGER NOT NULL DEFAULT 0,
	complete_snapshot INTEGER NOT NULL DEFAULT 0,
	total_files INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS decl_files (
	path TEXT PRIMARY KEY,
	revision_key TEXT NOT NULL,
	content_sha256 TEXT NOT NULL DEFAULT '',
	parser_version TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ({states})),
	error_msg TEXT NOT NULL DEFAULT '',
	verified_seq INTEGER NOT NULL DEFAULT 0,
	verified_by TEXT NOT NULL DEFAULT '',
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
`)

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
	if err := ensureContentDigestColumn(ctx, tx); err != nil {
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

func ensureContentDigestColumn(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info(decl_files)")
	if err != nil {
		return err
	}
	hasCol := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == "content_sha256" {
			hasCol = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if hasCol {
		return nil
	}
	_, err = tx.ExecContext(ctx, "ALTER TABLE decl_files ADD COLUMN content_sha256 TEXT NOT NULL DEFAULT ''")
	return err
}

// readMeta reads the singleton decl_meta record.
func readMeta(ctx context.Context, db *sql.DB) (metaRecord, error) {
	var meta metaRecord

	err := db.QueryRowContext(ctx,
		"SELECT parser_version, revision, updated_at, total_files FROM decl_meta WHERE id=1",
	).Scan(&meta.parserVersion, &meta.revision, &meta.updatedAt, &meta.totalFiles)
	if err != nil {
		return metaRecord{}, err
	}

	return meta, nil
}

// ensureParserVersion checks decl_meta.parser_version and atomically discards
// stale persisted rows if the parser version changed.
func ensureParserVersion(ctx context.Context, db *sql.DB, parserVersion string) (metaRecord, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return metaRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var meta metaRecord

	err = tx.QueryRowContext(ctx,
		"SELECT parser_version, revision, updated_at, total_files FROM decl_meta WHERE id=1",
	).Scan(&meta.parserVersion, &meta.revision, &meta.updatedAt, &meta.totalFiles)
	if errors.Is(err, sql.ErrNoRows) {
		now := time.Now().UnixNano()
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO decl_meta(id, parser_version, revision, updated_at, catalog_instance, catalog_revision, verified_seq, verified_scope, complete_snapshot, total_files) VALUES(1, ?, 1, ?, 0, 0, 0, 0, 0, 0)",
			parserVersion, now,
		); err != nil {
			return metaRecord{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return metaRecord{}, false, err
		}
		return metaRecord{parserVersion: parserVersion, revision: 1, updatedAt: now}, false, nil
	}
	if err != nil {
		return metaRecord{}, false, err
	}

	if meta.parserVersion == parserVersion {
		return meta, false, nil
	}

	// Parser version changed: discard all stale rows and files transactionally.
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_rows"); err != nil {
		return metaRecord{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_files"); err != nil {
		return metaRecord{}, false, err
	}
	now := time.Now().UnixNano()
	newRev := meta.revision + 1
	if _, err := tx.ExecContext(ctx,
		"UPDATE decl_meta SET parser_version=?, revision=?, updated_at=?, catalog_instance=0, catalog_revision=0, verified_seq=0, verified_scope=0, complete_snapshot=0, total_files=0 WHERE id=1",
		parserVersion, newRev, now,
	); err != nil {
		return metaRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return metaRecord{}, false, err
	}
	return metaRecord{parserVersion: parserVersion, revision: newRev, updatedAt: now}, true, nil
}

// selectFilesSQL reads decl_files for one Store. Invalidation sequences restart
// with every Store, so one recorded by another proves nothing here.
const selectFilesSQL = "SELECT path, revision_key, content_sha256, parser_version, state, error_msg, CASE WHEN verified_by = ? THEN verified_seq ELSE 0 END, write_gen FROM decl_files"

// loadFiles loads all persisted decl_files entries and the maximum observed write_gen.
func loadFiles(ctx context.Context, db *sql.DB, reader string) (map[string]fileRecord, uint64, error) {
	rows, err := db.QueryContext(ctx, selectFilesSQL, reader)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]fileRecord)
	var maxGen uint64
	for rows.Next() {
		var rec fileRecord
		var state string
		if err := rows.Scan(&rec.path, &rec.revisionKey, &rec.contentSHA256, &rec.parserVersion, &state, &rec.errorMsg, &rec.verifiedSeq, &rec.writeGen); err != nil {
			return nil, maxGen, err
		}
		rec.state = DeclarationState(state)
		if rec.writeGen > maxGen {
			maxGen = rec.writeGen
		}
		out[rec.path] = rec
	}
	return out, maxGen, rows.Err()
}

// loadFilesForPaths loads persisted decl_files entries for a bounded path slice.
func loadFilesForPaths(ctx context.Context, db *sql.DB, reader string, paths []string) (map[string]fileRecord, error) {
	out := make(map[string]fileRecord, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	stmt, err := db.PrepareContext(ctx, selectFilesSQL+" WHERE path = ?")
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range paths {
		var rec fileRecord
		var state string
		err := stmt.QueryRowContext(ctx, reader, p).Scan(
			&rec.path, &rec.revisionKey, &rec.contentSHA256, &rec.parserVersion,
			&state, &rec.errorMsg, &rec.verifiedSeq, &rec.writeGen,
		)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rec.state = DeclarationState(state)
		out[rec.path] = rec
	}
	return out, nil
}

// applyUpdates atomically replaces per-file declarations and removes tombstoned
// paths in a single SQLite transaction, enforcing monotonic write_gen so an
// older scan finishing last can never overwrite newer rows. The revision
// advances only when a file's facts change, not when a scan confirms them.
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

	var publishedPaths []string
	changed := false
	useFastInsert := false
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
				changed = true
				publishedPaths = append(publishedPaths, rel)
			}
		}

		if len(updates) > 0 {
			current, err := tx.PrepareContext(ctx, "SELECT revision_key, content_sha256, parser_version, state, error_msg, write_gen FROM decl_files WHERE path=?")
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = current.Close() }()

			confirmFile, err := tx.PrepareContext(ctx, "UPDATE decl_files SET revision_key=?, verified_seq=?, verified_by=?, write_gen=? WHERE path=?")
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = confirmFile.Close() }()

			upsertFile, err := tx.PrepareContext(ctx,
				`INSERT INTO decl_files(path, revision_key, content_sha256, parser_version, state, error_msg, verified_seq, verified_by, write_gen)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(path) DO UPDATE SET
			   revision_key=excluded.revision_key,
			   content_sha256=excluded.content_sha256,
			   parser_version=excluded.parser_version,
			   state=excluded.state,
			   error_msg=excluded.error_msg,
			   verified_seq=excluded.verified_seq,
			   verified_by=excluded.verified_by,
			   write_gen=excluded.write_gen`)
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = upsertFile.Close() }()

			batcher := newDeclRowBatcher(ctx, tx)
			for _, u := range updates {
				var rec fileRecord
				err := current.QueryRowContext(ctx, u.path).Scan(&rec.revisionKey, &rec.contentSHA256, &rec.parserVersion, &rec.state, &rec.errorMsg, &rec.writeGen)
				existed := err == nil
				if existed && rec.writeGen > u.writeGen {
					// Newer generation already published for this path: do not overwrite.
					continue
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return 0, nil, err
				}
				// Declaration rows carry the file's revision key. A file without
				// rows keeps its answer when only its key moves.
				sameRows := u.state != DeclarationStateComplete || u.contentSHA256 != "" && rec.revisionKey == u.revisionKey
				if existed && sameRows && rec.contentSHA256 == u.contentSHA256 &&
					rec.parserVersion == parserVersion && rec.state == u.state && rec.errorMsg == u.errorMsg {
					if _, err := confirmFile.ExecContext(ctx, u.revisionKey, u.verifiedSeq, u.verifiedBy, u.writeGen, u.path); err != nil {
						return 0, nil, err
					}
					publishedPaths = append(publishedPaths, u.path)
					continue
				}
				changed = true
				if existed {
					if _, err := delRows.ExecContext(ctx, u.path); err != nil {
						return 0, nil, err
					}
				}
				if _, err := upsertFile.ExecContext(ctx, u.path, u.revisionKey, u.contentSHA256, parserVersion, string(u.state), u.errorMsg, u.verifiedSeq, u.verifiedBy, u.writeGen); err != nil {
					return 0, nil, err
				}
				publishedPaths = append(publishedPaths, u.path)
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
	now := time.Now().UnixNano()
	if !changed {
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM decl_meta WHERE id=1 AND parser_version=?", parserVersion).Scan(&revision); err != nil {
			return 0, nil, err
		}
	} else if err := tx.QueryRowContext(ctx,
		`UPDATE decl_meta SET revision=revision+1, updated_at=?, complete_snapshot=0, total_files=(SELECT COUNT(*) FROM decl_files) WHERE id=1 AND parser_version=? RETURNING revision`, now, parserVersion,
	).Scan(&revision); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return revision, publishedPaths, nil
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

// queryPersisted queries persisted decl_rows filtered by req, draftPaths, subtree, and caller admission.
func queryPersisted(ctx context.Context, db *sql.DB, req Query, draftPaths map[string]struct{}, subtree string, pathAllowed func(string, Scope) bool) ([]DeclarationRow, int64, int64, error) {
	var (
		query      string
		args       []any
		subseqNeed string
		subseqFold bool
	)
	switch {
	case req.Name != "" && !req.FoldCase:
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name=? ORDER BY name, path, line, kind, ordinal"
		args = []any{req.Name}
	case req.Name != "" && req.FoldCase:
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key=? ORDER BY name, path, line, kind, ordinal"
		args = []any{strings.ToLower(req.Name)}
	case req.Prefix != "" && !req.FoldCase:
		if upper, ok := prefixUpperBound(req.Prefix); ok {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name>=? AND name<? ORDER BY name, path, line, kind, ordinal"
			args = []any{req.Prefix, upper}
		} else {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name>=? ORDER BY name, path, line, kind, ordinal"
			args = []any{req.Prefix}
		}
	case req.Prefix != "" && req.FoldCase:
		folded := strings.ToLower(req.Prefix)
		if upper, ok := prefixUpperBound(folded); ok {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key>=? AND fold_key<? ORDER BY name, path, line, kind, ordinal"
			args = []any{folded, upper}
		} else {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key>=? ORDER BY name, path, line, kind, ordinal"
			args = []any{folded}
		}
	case req.Subseq != "":
		col := "name"
		needle := req.Subseq
		if req.FoldCase {
			col = "fold_key"
			needle = strings.ToLower(req.Subseq)
		}
		subseqNeed = needle
		subseqFold = req.FoldCase
		// Strictly linear O(N) SQLite prefilter using distinct runes (no GLOB
		// wildcard backtracking on repeated characters), followed by O(len)
		// ordered-rune subsequence verification in Go below.
		distinct := distinctRunes(needle, 4)
		var conds []string
		for _, r := range distinct {
			conds = append(conds, "instr("+col+", ?) > 0")
			args = append(args, string(r))
		}
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows WHERE " + strings.Join(conds, " AND ") + " ORDER BY name, path, line, kind, ordinal"
	default:
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name ORDER BY name, path, line, kind, ordinal"
	}

	rows, err := db.QueryContext(ctx, query, args...)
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
			if subseqFold {
				hay = r.FoldKey
			}
			ok, steps := runeSubseqMatchSteps(hay, subseqNeed)
			subseqSteps += steps
			if !ok {
				continue
			}
		}
		if _, shadowed := draftPaths[r.Path]; shadowed {
			continue
		}
		if !PathInSubtree(r.Path, subtree) {
			continue
		}
		if !callerAdmitsFile(r.Path, req.Scope, req.Boundary, req.Admits, req.AdmitsDir, pathAllowed) {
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
