package sourcecatalog

import (
	"context"
	"strings"
)

// WarmDeclarationSummary holds exact aggregate byte/record totals for a clean,
// warm, complete declaration snapshot without materializing all rows in Go.
type WarmDeclarationSummary struct {
	TotalRows      int64
	LogicalBytes   int64
	MaxRecordBytes int64
}

// SummarizeWarmDeclarations computes exact tag-stream byte and record totals
// directly in SQLite when the pinned catalog and declaration store are warm,
// complete, clean (no dirty invalidations, no error/oversized files, no drafts),
// and contain only printable non-backslash ASCII strings (so escaping and
// Unicode normalization cannot affect byte lengths or pushdown soundness).
// Returns (zero, false, nil) whenever any precondition is unmet so callers
// fall back cleanly to full EnumerateDeclarations.
func (c *TreeStores) SummarizeWarmDeclarations(
	ctx context.Context,
	req DeclarationQuery,
	extFields, lineNumber bool,
) (WarmDeclarationSummary, bool, error) {
	if err := ctx.Err(); err != nil {
		return WarmDeclarationSummary{}, false, err
	}
	if req.Admits != nil || req.AdmitsDir != nil || len(req.Drafts) > 0 {
		return WarmDeclarationSummary{}, false, nil
	}
	if normalizeDir(req.SubtreePrefix) != "." {
		return WarmDeclarationSummary{}, false, nil
	}
	extractor := req.Extractor
	if extractor == nil {
		return WarmDeclarationSummary{}, false, nil
	}
	parserVersion := strings.TrimSpace(extractor.ParserVersion())
	if parserVersion == "" {
		parserVersion = "v1"
	}
	store, err := c.declarationStoreFor(req.ProjectID, req.Root)
	if err != nil {
		return WarmDeclarationSummary{}, false, err
	}
	if store.isRetired() || c.isRootFenced(req.ProjectID, store.root.Path) {
		return WarmDeclarationSummary{}, false, nil
	}

	store.writeMu.Lock()
	db, err := openDeclarationDB(ctx, store.file)
	if err != nil {
		store.writeMu.Unlock()
		return WarmDeclarationSummary{}, false, err
	}
	meta, _, err := ensureDeclarationParserVersion(ctx, db, parserVersion)
	store.writeMu.Unlock()
	defer func() { _ = db.Close() }()
	if err != nil {
		return WarmDeclarationSummary{}, false, err
	}

	dirty := store.snapshotDirty()
	reader, _, rErr := c.OpenIndex(ctx, req.ProjectID, store.root, 0)
	if rErr != nil || reader == nil {
		return WarmDeclarationSummary{}, false, nil
	}
	defer func() { _ = reader.Close() }()
	proof, frontier, pErr := reader.ValidateScopeCoverage(ctx, ".")
	if pErr != nil || !proof.Clean() || len(frontier) > 0 {
		return WarmDeclarationSummary{}, false, nil
	}
	reqScopeMask := declScopeMask(req.Scope)
	if !meta.completeSnapshot ||
		meta.catalogInstance != proof.Instance ||
		meta.catalogRevision != proof.Revision ||
		(reqScopeMask&^meta.verifiedScope) != 0 ||
		dirty.hasAnyAfter(meta.verifiedSeq) {
		return WarmDeclarationSummary{}, false, nil
	}

	// Decline if any file had a parse error or exceeded the size ceiling.
	var issueCount int64
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM decl_files INDEXED BY decl_files_issues WHERE state IN ('error','oversized')",
	).Scan(&issueCount); err != nil {
		return WarmDeclarationSummary{}, false, err
	}
	if issueCount > 0 {
		return WarmDeclarationSummary{}, false, nil
	}

	extInt := 0
	if extFields {
		extInt = 1
	}
	lineInt := 0
	if lineNumber {
		lineInt = 1
	}

	var (
		totalRows      int64
		logicalBytes   int64
		maxRecordBytes int64
		specialCount   int64
	)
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
	if err := db.QueryRowContext(ctx, summarySQL, extInt, lineInt, extInt, lineInt).Scan(
		&totalRows, &logicalBytes, &maxRecordBytes, &specialCount,
	); err != nil {
		return WarmDeclarationSummary{}, false, err
	}
	if specialCount > 0 {
		return WarmDeclarationSummary{}, false, nil
	}
	return WarmDeclarationSummary{
		TotalRows:      totalRows,
		LogicalBytes:   logicalBytes,
		MaxRecordBytes: maxRecordBytes,
	}, true, nil
}
