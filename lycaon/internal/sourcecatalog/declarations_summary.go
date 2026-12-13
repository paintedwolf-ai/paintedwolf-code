package sourcecatalog

import (
	"context"
	"database/sql"
	"strings"
)

// WarmDeclarationPrefixResult holds a single-snapshot warm declaration
// aggregate summary, the matching prefix rows from that same snapshot, and a
// pre-Accept revalidation function that detects any concurrent catalog,
// watcher, retirement, or revision change before the caller commits.
type WarmDeclarationPrefixResult struct {
	TotalRows      int64
	LogicalBytes   int64
	MaxRecordBytes int64
	BaseOrdinal    int64
	Rows           []DeclarationRow
	Revalidate     func(context.Context) bool
	Close          func()
}

// QueryWarmDeclarationsWithSummary executes the metadata/coverage verification,
// exact caller-admission proof, full-stream byte/record aggregate, and indexed
// prefix row query inside ONE read-only SQLite snapshot transaction.
// Returns (zero, false, nil) whenever any precondition (warmth, completeness,
// admission parity, ASCII/no-escape safety, or memory budget) is unmet so the
// caller falls back cleanly to full EnumerateDeclarations.
func (c *TreeStores) QueryWarmDeclarationsWithSummary(
	ctx context.Context,
	req DeclarationQuery,
	extFields, lineNumber bool,
) (WarmDeclarationPrefixResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	if len(req.Drafts) > 0 || normalizeDir(req.SubtreePrefix) != "." || req.Prefix == "" {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	extractor := req.Extractor
	if extractor == nil {
		extractor = c.defaultDeclarationExtractor()
	}
	if extractor == nil {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	parserVersion := strings.TrimSpace(extractor.ParserVersion())
	if parserVersion == "" {
		parserVersion = "v1"
	}
	store, err := c.declarationStoreFor(req.ProjectID, req.Root)
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	if store.isRetired() || c.isRootFenced(req.ProjectID, store.root.Path) {
		return WarmDeclarationPrefixResult{}, false, nil
	}

	policy := c.policyFor(ctx, store.root.Path).forRoot(store.root)

	store.writeMu.Lock()
	db, err := openDeclarationDB(ctx, store.file)
	if err != nil {
		store.writeMu.Unlock()
		return WarmDeclarationPrefixResult{}, false, err
	}
	store.writeMu.Unlock()
	keepDB := false
	defer func() {
		if !keepDB {
			_ = db.Close()
		}
	}()

	reader, _, rErr := c.OpenIndex(ctx, req.ProjectID, store.root, 0)
	if rErr != nil || reader == nil {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	keepReader := false
	defer func() {
		if !keepReader {
			_ = reader.Close()
		}
	}()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	meta, ok, err := readDeclMetaTx(ctx, tx, parserVersion)
	if err != nil || !ok {
		return WarmDeclarationPrefixResult{}, false, err
	}
	dirty := store.snapshotDirty()
	proof, frontier, pErr := reader.ValidateScopeCoverage(ctx, ".")
	if pErr != nil || !proof.Clean() || len(frontier) > 0 {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	reqScopeMask := declScopeMask(req.Scope)
	if !meta.completeSnapshot ||
		meta.catalogInstance != proof.Instance ||
		meta.catalogRevision != proof.Revision ||
		(reqScopeMask&^meta.verifiedScope) != 0 ||
		dirty.hasAnyAfter(meta.verifiedSeq) {
		return WarmDeclarationPrefixResult{}, false, nil
	}

	// Verify zero file errors/oversized files and exact admission parity across
	// every indexed file inside the same snapshot transaction.
	admittedOK, err := verifyDeclFilesAdmittedTx(ctx, tx, req.Scope, policy, req.Admits, req.AdmitsDir)
	if err != nil || !admittedOK {
		return WarmDeclarationPrefixResult{}, false, err
	}

	totalRows, logicalBytes, maxRecordBytes, asciiSafe, err := aggregateDeclRowsTx(ctx, tx, extFields, lineNumber)
	if err != nil || !asciiSafe {
		return WarmDeclarationPrefixResult{}, false, err
	}

	rows, baseOrdinal, err := queryDeclPrefixTx(ctx, tx, req)
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}

	snapRevision := meta.revision
	snapVerifiedSeq := meta.verifiedSeq
	snapInstance := proof.Instance
	snapCatalogRev := proof.Revision

	keepDB = true
	keepReader = true
	revalidate := func(rctx context.Context) bool {
		if rctx.Err() != nil || store.isRetired() || c.isRootFenced(req.ProjectID, store.root.Path) {
			return false
		}
		if store.snapshotDirty().hasAnyAfter(snapVerifiedSeq) {
			return false
		}
		p, f, err := reader.ValidateScopeCoverage(rctx, ".")
		if err != nil || !p.Clean() || len(f) > 0 || p.Instance != snapInstance || p.Revision != snapCatalogRev {
			return false
		}
		var curRev uint64
		if err := db.QueryRowContext(rctx, "SELECT revision FROM decl_meta WHERE id=1").Scan(&curRev); err != nil {
			return false
		}
		return curRev == snapRevision
	}
	closeFn := func() {
		_ = reader.Close()
		_ = db.Close()
	}
	return WarmDeclarationPrefixResult{
		TotalRows:      totalRows,
		LogicalBytes:   logicalBytes,
		MaxRecordBytes: maxRecordBytes,
		BaseOrdinal:    baseOrdinal,
		Rows:           rows,
		Revalidate:     revalidate,
		Close:          closeFn,
	}, true, nil
}

func readDeclMetaTx(ctx context.Context, tx *sql.Tx, parserVersion string) (declMetaRecord, bool, error) {
	var (
		meta     declMetaRecord
		complete int
	)
	err := tx.QueryRowContext(
		ctx,
		"SELECT parser_version, revision, updated_at, catalog_instance, catalog_revision, verified_seq, verified_scope, complete_snapshot, total_files FROM decl_meta WHERE id=1",
	).Scan(
		&meta.parserVersion, &meta.revision, &meta.updatedAt,
		&meta.catalogInstance, &meta.catalogRevision, &meta.verifiedSeq,
		&meta.verifiedScope, &complete, &meta.totalFiles,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return declMetaRecord{}, false, nil
		}
		return declMetaRecord{}, false, err
	}
	meta.completeSnapshot = complete != 0
	if meta.parserVersion != parserVersion {
		return declMetaRecord{}, false, nil
	}
	return meta, true, nil
}

func verifyDeclFilesAdmittedTx(
	ctx context.Context,
	tx *sql.Tx,
	scope FileScope,
	policy walkPolicy,
	admits, admitsDir func(string) bool,
) (bool, error) {
	var issueCount int64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM decl_files INDEXED BY decl_files_issues WHERE state IN ('error','oversized')",
	).Scan(&issueCount); err != nil {
		return false, err
	}
	if issueCount > 0 {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT path FROM decl_files")
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return false, err
		}
		if !declarationCallerAdmitsFile(p, scope, policy, admits, admitsDir) {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func aggregateDeclRowsTx(ctx context.Context, tx *sql.Tx, extFields, lineNumber bool) (totalRows, logicalBytes, maxRecordBytes int64, asciiSafe bool, err error) {
	extInt := 0
	if extFields {
		extInt = 1
	}
	lineInt := 0
	if lineNumber {
		lineInt = 1
	}
	const summarySQL = `
SELECT
  COUNT(*),
  COALESCE(SUM(
    length(CAST(name AS BLOB)) + length(CAST(path AS BLOB)) + length(CAST(line AS TEXT)) + 3
    + CASE WHEN ? = 1 THEN
        2
        + CASE WHEN kind != '' THEN 6 + length(CAST(kind AS BLOB)) ELSE 0 END
        + CASE WHEN ? = 1 AND line > 0 THEN 6 + length(CAST(line AS TEXT)) ELSE 0 END
      ELSE 0 END
  ), 0),
  COALESCE(MAX(
    length(CAST(name AS BLOB)) + length(CAST(path AS BLOB)) + length(CAST(line AS TEXT)) + 2
    + CASE WHEN ? = 1 THEN
        2
        + CASE WHEN kind != '' THEN 6 + length(CAST(kind AS BLOB)) ELSE 0 END
        + CASE WHEN ? = 1 AND line > 0 THEN 6 + length(CAST(line AS TEXT)) ELSE 0 END
      ELSE 0 END
  ), 0),
  COALESCE(SUM(
    CASE WHEN name GLOB '*[^ -~]*' OR path GLOB '*[^ -~]*' OR kind GLOB '*[^ -~]*'
      OR instr(name, '\') > 0 OR instr(path, '\') > 0 OR instr(kind, '\') > 0
    THEN 1 ELSE 0 END
  ), 0)
FROM decl_rows`
	var specialCount int64
	if err := tx.QueryRowContext(ctx, summarySQL, extInt, lineInt, extInt, lineInt).Scan(
		&totalRows, &logicalBytes, &maxRecordBytes, &specialCount,
	); err != nil {
		return 0, 0, 0, false, err
	}
	return totalRows, logicalBytes, maxRecordBytes, specialCount == 0, nil
}

func queryDeclPrefixTx(ctx context.Context, tx *sql.Tx, req DeclarationQuery) ([]DeclarationRow, int64, error) {
	var (
		query       string
		args        []any
		baseOrdinal int64
	)
	if !req.FoldCase {
		upper, hasUpper := prefixUpperBound(req.Prefix)
		if hasUpper {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name>=? AND name<? ORDER BY name, path, line, kind, ordinal"
			args = []any{req.Prefix, upper}
		} else {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name>=? ORDER BY name, path, line, kind, ordinal"
			args = []any{req.Prefix}
		}
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM decl_rows INDEXED BY decl_by_name WHERE name<?", req.Prefix).Scan(&baseOrdinal); err != nil {
			return nil, 0, err
		}
	} else {
		folded := strings.ToLower(req.Prefix)
		upper, hasUpper := prefixUpperBound(folded)
		if hasUpper {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key>=? AND fold_key<? ORDER BY name, path, line, kind, ordinal"
			args = []any{folded, upper}
		} else {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key>=? ORDER BY name, path, line, kind, ordinal"
			args = []any{folded}
		}
	}

	sqlRows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = sqlRows.Close() }()

	var out []DeclarationRow
	for sqlRows.Next() {
		var r DeclarationRow
		if err := sqlRows.Scan(&r.Name, &r.FoldKey, &r.Kind, &r.Path, &r.Line, &r.Ordinal, &r.RevisionKey); err != nil {
			return nil, 0, err
		}
		if req.RowBudget != nil {
			if err := req.RowBudget(int64(len(r.Name)+len(r.Path)+len(r.Kind)) + 64); err != nil {
				return nil, 0, err
			}
		}
		out = append(out, r)
	}
	if err := sqlRows.Err(); err != nil {
		return nil, 0, err
	}
	return out, baseOrdinal, nil
}
