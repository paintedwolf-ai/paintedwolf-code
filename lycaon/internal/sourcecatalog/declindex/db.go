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

	// The issue query reads through the partial decl_files_issues index.
	selectFileIssuesSQL = withIssueStates.Replace(`SELECT path, state, error_msg FROM decl_files INDEXED BY decl_files_issues WHERE state IN ({issue_states}) ORDER BY path`)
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
	physical_dir TEXT NOT NULL DEFAULT '',
	revision INTEGER NOT NULL,
	total_files INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS decl_files (
	path TEXT PRIMARY KEY,
	revision_key TEXT NOT NULL,
	parser_version TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ({states})),
	error_msg TEXT NOT NULL DEFAULT '',
	verified_seq INTEGER NOT NULL DEFAULT 0,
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
	u := url.URL{Scheme: "file", Path: file}
	db, err := catalogdb.OpenCatalog(u.String() + fmt.Sprintf(
		"?mode=rwc&_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)&_txlock=immediate&_pragma=busy_timeout(%d)&_pragma=cache_size(-4096)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(%d)&_pragma=temp_store(MEMORY)",
		busyTimeoutMS, journalSizeLimit,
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
	if err := ensurePhysicalDirColumn(ctx, tx); err != nil {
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

// ensurePhysicalDirColumn upgrades an older cache file in place with an empty
// physical_dir so the first open under a known place discards its stale rows.
func ensurePhysicalDirColumn(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info(decl_meta)")
	if err != nil {
		return err
	}
	hasCol := false
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == "physical_dir" {
			hasCol = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if hasCol {
		return nil
	}
	_, err = tx.ExecContext(ctx, "ALTER TABLE decl_meta ADD COLUMN physical_dir TEXT NOT NULL DEFAULT ''")
	return err
}

// readMeta reads the singleton decl_meta record.
func readMeta(ctx context.Context, db *sql.DB) (metaRecord, error) {
	var meta metaRecord

	err := db.QueryRowContext(ctx,
		"SELECT parser_version, physical_dir, revision, total_files FROM decl_meta WHERE id=1",
	).Scan(&meta.parserVersion, &meta.physicalDir, &meta.revision, &meta.totalFiles)
	if err != nil {
		return metaRecord{}, err
	}

	return meta, nil
}

// ensureParserVersion checks decl_meta.parser_version and atomically discards
// stale persisted rows if the parser version changed.
func ensureParserVersion(ctx context.Context, db *sql.DB, parserVersion string) (metaRecord, bool, error) {
	return ensureParserAndPlace(ctx, db, parserVersion, "")
}

// ensureParserAndPlace checks decl_meta.parser_version and decl_meta.physical_dir
// and atomically discards stale persisted rows when either changed or when a
// known physicalDir finds a missing physical_dir on disk.
func ensureParserAndPlace(ctx context.Context, db *sql.DB, parserVersion, physicalDir string) (metaRecord, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return metaRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var meta metaRecord

	err = tx.QueryRowContext(ctx,
		"SELECT parser_version, physical_dir, revision, total_files FROM decl_meta WHERE id=1",
	).Scan(&meta.parserVersion, &meta.physicalDir, &meta.revision, &meta.totalFiles)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO decl_meta(id, parser_version, physical_dir, revision, total_files) VALUES(1, ?, ?, 1, 0)",
			parserVersion, physicalDir,
		); err != nil {
			return metaRecord{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return metaRecord{}, false, err
		}
		return metaRecord{parserVersion: parserVersion, physicalDir: physicalDir, revision: 1}, false, nil
	}
	if err != nil {
		return metaRecord{}, false, err
	}

	placeMatches := physicalDir == "" || meta.physicalDir == physicalDir
	if meta.parserVersion == parserVersion && placeMatches {
		return meta, false, nil
	}

	// Parser version or physical folder changed: discard all stale rows and files transactionally.
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_rows"); err != nil {
		return metaRecord{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_files"); err != nil {
		return metaRecord{}, false, err
	}
	newRev := meta.revision + 1
	if _, err := tx.ExecContext(ctx,
		"UPDATE decl_meta SET parser_version=?, physical_dir=?, revision=?, total_files=0 WHERE id=1",
		parserVersion, physicalDir, newRev,
	); err != nil {
		return metaRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return metaRecord{}, false, err
	}
	return metaRecord{parserVersion: parserVersion, physicalDir: physicalDir, revision: newRev}, true, nil
}

// loadFiles loads all persisted decl_files entries and the maximum observed write_gen.
func loadFiles(ctx context.Context, db *sql.DB) (map[string]fileRecord, uint64, error) {
	rows, err := db.QueryContext(ctx, "SELECT path, revision_key, parser_version, state, error_msg, verified_seq, write_gen FROM decl_files")
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]fileRecord)
	var maxGen uint64
	for rows.Next() {
		var rec fileRecord
		var state string
		if err := rows.Scan(&rec.path, &rec.revisionKey, &rec.parserVersion, &state, &rec.errorMsg, &rec.verifiedSeq, &rec.writeGen); err != nil {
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
func loadFilesForPaths(ctx context.Context, db *sql.DB, paths []string) (map[string]fileRecord, error) {
	out := make(map[string]fileRecord, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	stmt, err := db.PrepareContext(ctx,
		"SELECT path, revision_key, parser_version, state, error_msg, verified_seq, write_gen FROM decl_files WHERE path = ?",
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range paths {
		var rec fileRecord
		var state string
		err := stmt.QueryRowContext(ctx, p).Scan(
			&rec.path, &rec.revisionKey, &rec.parserVersion,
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
// older scan finishing last can never overwrite newer rows.
func applyUpdates(ctx context.Context, db *sql.DB, parserVersion string, scanGen uint64, updates []fileUpdate, tombstones []string, fastInsert bool) (uint64, []string, error) {
	return applyUpdatesAt(ctx, db, parserVersion, "", scanGen, updates, tombstones, fastInsert)
}

func applyUpdatesAt(ctx context.Context, db *sql.DB, parserVersion, physicalDir string, scanGen uint64, updates []fileUpdate, tombstones []string, fastInsert bool) (uint64, []string, error) {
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
	useFastInsert := false
	if fastInsert && len(tombstones) == 0 && len(updates) > 0 {
		disjoint, err := batchPathsDisjoint(ctx, tx, updates)
		if err != nil {
			return 0, nil, err
		}
		useFastInsert = disjoint
	}

	if useFastInsert {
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
				publishedPaths = append(publishedPaths, rel)
			}
		}

		if len(updates) > 0 {
			checkGen, err := tx.PrepareContext(ctx, "SELECT write_gen FROM decl_files WHERE path=?")
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = checkGen.Close() }()

			upsertFile, err := tx.PrepareContext(ctx,
				`INSERT INTO decl_files(path, revision_key, parser_version, state, error_msg, verified_seq, write_gen)
			 VALUES(?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(path) DO UPDATE SET
			   revision_key=excluded.revision_key,
			   parser_version=excluded.parser_version,
			   state=excluded.state,
			   error_msg=excluded.error_msg,
			   verified_seq=excluded.verified_seq,
			   write_gen=excluded.write_gen`)
			if err != nil {
				return 0, nil, err
			}
			defer func() { _ = upsertFile.Close() }()

			batcher := newDeclRowBatcher(ctx, tx)
			for _, u := range updates {
				var existingGen uint64
				err := checkGen.QueryRowContext(ctx, u.path).Scan(&existingGen)
				existed := err == nil
				if existed && existingGen > u.writeGen {
					// Newer generation already published for this path: do not overwrite.
					continue
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return 0, nil, err
				}
				if existed {
					if _, err := delRows.ExecContext(ctx, u.path); err != nil {
						return 0, nil, err
					}
				}
				if _, err := upsertFile.ExecContext(ctx, u.path, u.revisionKey, parserVersion, string(u.state), u.errorMsg, u.verifiedSeq, u.writeGen); err != nil {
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
	if physicalDir != "" {
		if err := tx.QueryRowContext(ctx,
			`UPDATE decl_meta SET physical_dir=?, revision=revision+1, total_files=(SELECT COUNT(*) FROM decl_files) WHERE id=1 AND parser_version=? RETURNING revision`, physicalDir, parserVersion,
		).Scan(&revision); err != nil {
			return 0, nil, err
		}
	} else {
		if err := tx.QueryRowContext(ctx,
			`UPDATE decl_meta SET revision=revision+1, total_files=(SELECT COUNT(*) FROM decl_files) WHERE id=1 AND parser_version=? RETURNING revision`, parserVersion,
		).Scan(&revision); err != nil {
			return 0, nil, err
		}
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
		if !callerAdmitsFile(r.Path, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, pathAllowed) {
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
