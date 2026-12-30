package declindex

import (
	"context"
	"database/sql"
	"errors"
	"sync"
)

type declWarmSummaryKey struct {
	parserVersion  string
	revision       uint64
	proof          coverageProof
	verifiedSeq    uint64
	scopeMask      int
	admitsCacheKey string
}

type declWarmSummaryCache struct {
	key          declWarmSummaryKey
	admittedOK   bool
	asciiSafe    bool
	totalRows    int64
	bytesPlain   int64
	bytesExt     int64
	bytesExtLine int64
	maxPlain     int64
	maxExt       int64
	maxExtLine   int64
}

func (s *Store) lookupWarmSummary(key declWarmSummaryKey) (declWarmSummaryCache, bool) {
	s.summaryMu.Lock()
	defer s.summaryMu.Unlock()
	if s.cachedSummary == nil || s.cachedSummary.key != key {
		return declWarmSummaryCache{}, false
	}
	return *s.cachedSummary, true
}

func (s *Store) storeWarmSummary(entry declWarmSummaryCache) {
	s.summaryMu.Lock()
	cp := entry
	s.cachedSummary = &cp
	s.summaryMu.Unlock()
}

func (c declWarmSummaryCache) metricsFor(extFields, lineNumber bool) (logicalBytes, maxRecordBytes int64) {
	if !extFields {
		return c.bytesPlain, c.maxPlain
	}
	if lineNumber {
		return c.bytesExtLine, c.maxExtLine
	}
	return c.bytesExt, c.maxExt
}

// WarmDeclarationPrefixResult holds a single-snapshot warm declaration
// aggregate summary, the matching prefix rows from that same snapshot, and a
// pre-Accept revalidation function that detects any concurrent catalog,
// watcher, retirement, or revision change before the caller commits.
type WarmDeclarationPrefixResult struct {
	TotalRows      int64
	LogicalBytes   int64
	MaxRecordBytes int64
	Rows           []DeclarationRow
	Revalidate     func(context.Context) bool
	Close          func()
}

// QueryWarmWithSummary executes metadata/coverage verification, caller-admission
// verification, full-stream byte/record aggregation, and indexed prefix row lookup
// inside one read-only SQLite snapshot transaction.
func (m *Manager) QueryWarmWithSummary(
	ctx context.Context,
	key string,
	req Query,
	extFields, lineNumber bool,
) (WarmDeclarationPrefixResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	if m == nil {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	if len(req.Drafts) > 0 || normalizeDir(req.SubtreePrefix) != "." || req.Prefix == "" {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	extractor := req.Extractor
	if extractor == nil {
		extractor = m.DefaultExtractor()
	}
	if extractor == nil {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	parserVersion := extractor.ParserVersion()
	store, err := m.StoreFor(ctx, key, req.ProjectID, req.RootID, req.RootPath)
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	if store.IsRetired() || store.isWarming() || m.isRootFenced(req.ProjectID, store.rootPath) {
		return WarmDeclarationPrefixResult{}, false, nil
	}

	db, _, releaseDB, err := store.acquireDB(ctx, parserVersion)
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	keepDB := false
	defer func() {
		if !keepDB {
			releaseDB()
		}
	}()

	var cleanIdx CleanIndex
	if req.OpenCleanIndex != nil {
		if idx, ok := req.OpenCleanIndex(ctx); ok && idx != nil {
			cleanIdx = idx
		}
	}
	keepReader := false
	defer func() {
		if !keepReader && cleanIdx != nil {
			_ = cleanIdx.Close()
		}
	}()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	meta, err := readMeta(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && meta.parserVersion != parserVersion) {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	proof := currentProof(ctx, req, cleanIdx)
	snapVerifiedSeq, _, owed, matched := store.matchesCoverage(proof, meta, req)
	if !matched || len(owed) > 0 {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	cacheKey := declWarmSummaryKey{
		parserVersion:  parserVersion,
		revision:       meta.revision,
		proof:          proof,
		verifiedSeq:    snapVerifiedSeq,
		scopeMask:      req.Scope.Mask(),
		admitsCacheKey: req.AdmitsCacheKey,
	}
	summary, err := loadOrComputeWarmSummaryTx(ctx, tx, store, cacheKey, req, m.pathAllowed)
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}
	if !summary.admittedOK || !summary.asciiSafe {
		return WarmDeclarationPrefixResult{}, false, nil
	}
	logicalBytes, maxRecordBytes := summary.metricsFor(extFields, lineNumber)

	// The summary has already verified every file in decl_files is admitted.
	allAdmitReq := req
	allAdmitReq.Admits = nil
	allAdmitReq.AdmitsDir = nil
	allAdmitReq.Boundary = Boundary{}
	rows, _, _, err := queryPersisted(ctx, tx, allAdmitReq, nil, ".", func(string, Scope) bool { return true })
	if err != nil {
		return WarmDeclarationPrefixResult{}, false, err
	}

	keepDB = true
	keepReader = true
	revalidate := func(rctx context.Context) bool {
		return m.revalidateCoverage(rctx, db, store, req, cleanIdx, proof, meta, snapVerifiedSeq)
	}
	closeFn := sync.OnceFunc(func() {
		if cleanIdx != nil {
			_ = cleanIdx.Close()
		}
		releaseDB()
	})
	return WarmDeclarationPrefixResult{
		TotalRows:      summary.totalRows,
		LogicalBytes:   logicalBytes,
		MaxRecordBytes: maxRecordBytes,
		Rows:           rows,
		Revalidate:     revalidate,
		Close:          closeFn,
	}, true, nil
}

func loadOrComputeWarmSummaryTx(
	ctx context.Context,
	tx *sql.Tx,
	store *Store,
	cacheKey declWarmSummaryKey,
	req Query,
	pathAllowed func(string, Scope) bool,
) (declWarmSummaryCache, error) {
	if cacheKey.admitsCacheKey != "" {
		if cached, hit := store.lookupWarmSummary(cacheKey); hit {
			return cached, nil
		}
	}
	admittedOK, err := verifyDeclFilesAdmittedTx(ctx, tx, req, pathAllowed)
	if err != nil {
		return declWarmSummaryCache{}, err
	}
	summary := declWarmSummaryCache{
		key:        cacheKey,
		admittedOK: admittedOK,
	}
	if admittedOK {
		agg, err := aggregateDeclRowsAllTx(ctx, tx)
		if err != nil {
			return declWarmSummaryCache{}, err
		}
		summary.asciiSafe = agg.asciiSafe
		summary.totalRows = agg.totalRows
		summary.bytesPlain = agg.bytesPlain
		summary.bytesExt = agg.bytesExt
		summary.bytesExtLine = agg.bytesExtLine
		summary.maxPlain = agg.maxPlain
		summary.maxExt = agg.maxExt
		summary.maxExtLine = agg.maxExtLine
	}
	if cacheKey.admitsCacheKey != "" {
		store.storeWarmSummary(summary)
	}
	return summary, nil
}

func verifyDeclFilesAdmittedTx(ctx context.Context, tx *sql.Tx, req Query, pathAllowed func(string, Scope) bool) (bool, error) {
	var issueCount int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM decl_files WHERE state IN ('error', 'oversized')").Scan(&issueCount); err != nil {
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
		if !callerAdmitsFile(p, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, pathAllowed) {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return true, nil
}

type declRowAggregate struct {
	totalRows    int64
	bytesPlain   int64
	bytesExt     int64
	bytesExtLine int64
	maxPlain     int64
	maxExt       int64
	maxExtLine   int64
	asciiSafe    bool
}

func aggregateDeclRowsAllTx(ctx context.Context, tx *sql.Tx) (declRowAggregate, error) {
	const summarySQL = `
SELECT
  COUNT(*),
  COALESCE(SUM(base_len + 1), 0),
  COALESCE(SUM(base_len + 1 + ext_len), 0),
  COALESCE(SUM(base_len + 1 + ext_len + line_len), 0),
  COALESCE(MAX(base_len), 0),
  COALESCE(MAX(base_len + ext_len), 0),
  COALESCE(MAX(base_len + ext_len + line_len), 0),
  COALESCE(SUM(special), 0)
FROM (
  SELECT
    length(CAST(name AS BLOB)) + length(CAST(path AS BLOB)) + length(CAST(line AS TEXT)) + 2 AS base_len,
    2 + CASE WHEN kind != '' THEN 6 + length(CAST(kind AS BLOB)) ELSE 0 END AS ext_len,
    CASE WHEN line > 0 THEN 6 + length(CAST(line AS TEXT)) ELSE 0 END AS line_len,
    CASE WHEN name GLOB '*[^ -~]*' OR path GLOB '*[^ -~]*' OR kind GLOB '*[^ -~]*'
      OR instr(name, '\') > 0 OR instr(path, '\') > 0 OR instr(kind, '\') > 0
    THEN 1 ELSE 0 END AS special
  FROM decl_rows
)`
	var agg declRowAggregate
	var specialCount int64
	if err := tx.QueryRowContext(ctx, summarySQL).Scan(
		&agg.totalRows,
		&agg.bytesPlain, &agg.bytesExt, &agg.bytesExtLine,
		&agg.maxPlain, &agg.maxExt, &agg.maxExtLine,
		&specialCount,
	); err != nil {
		return declRowAggregate{}, err
	}
	agg.asciiSafe = specialCount == 0
	return agg, nil
}
