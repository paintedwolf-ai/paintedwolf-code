package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
)

//go:embed declared_vocabulary_lists.go
var declaredVocabularyListsImplementation []byte

//go:embed declared_vocabulary_lists.sql
var declaredVocabularyListsSQL []byte

//go:embed declared_vocabulary_lists_rebuild.sql
var declaredVocabularyListsRebuildSQL []byte

// DeclaredVocabularyLists recreates views, indexes, and triggers with declared
// vocabulary lists and rebuilds checkpoints with carries_guidance.
func DeclaredVocabularyLists() Part {
	return Part{
		Source:        append(append(append(append([]byte{}, declaredVocabularyListsImplementation...), declaredVocabularyListsSQL...), declaredVocabularyListsRebuildSQL...), tableRebuildImplementation...),
		RebuildTables: true,
		Writes:        declaredVocabularyListsWrites,
		Apply:         applyDeclaredVocabularyLists,
	}
}

// The checkpoint statuses no published build wrote. A store holding one was
// not written by this product, so the step refuses it unchanged.
const (
	checkpointStatusReleased = "status IN ('pending', 'approved', 'rejected', 'edited', 'expired', 'challenged', 'canceled')"
	checkpointStatusDeclared = "status IN ('pending', 'approved', 'rejected', 'expired', 'canceled')"
	checkpointAuthorityBody  = "authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),"
	checkpointGuidance       = "carries_guidance INTEGER NOT NULL DEFAULT 0 CHECK (carries_guidance IN (0, 1)),"
	// A released resolution carried direction when its decision comments or
	// content-apply guidance were non-empty.
	checkpointGuidanceBackfill = `CASE WHEN result_json = '' THEN 0
		WHEN COALESCE(json_extract(result_json, '$.tool.Comments'), '') <> ''
		OR COALESCE(json_extract(result_json, '$.content_apply.guidance'), '') <> '' THEN 1 ELSE 0 END`
)

func applyDeclaredVocabularyLists(ctx context.Context, tx *sql.Tx) error {
	if err := rebuildCheckpointsWithGuidance(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, string(declaredVocabularyListsSQL))
	return err
}

func rebuildCheckpointsWithGuidance(ctx context.Context, tx *sql.Tx) error {
	var undeclared int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkpoints WHERE status IN ('edited', 'challenged')`).Scan(&undeclared); err != nil {
		return err
	}
	if undeclared != 0 {
		return fmt.Errorf("%w: %d checkpoints hold a status no published build wrote", ErrUnsupported, undeclared)
	}
	return rebuildTableWithBackfill(ctx, tx, "checkpoints", declaredVocabularyListsRebuildSQL, checkpointGuidanceBackfill, func(tail string) (string, error) {
		var err error
		if tail, err = replaceOnce(tail, checkpointStatusReleased, checkpointStatusDeclared); err != nil {
			return "", err
		}
		return replaceOnce(tail, checkpointAuthorityBody, checkpointAuthorityBody+"\n    "+checkpointGuidance)
	})
}

// Charge the rebuilt checkpoints table and its indexes, plus the recreated
// views, indexes and triggers.
func declaredVocabularyListsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name IN ('checkpoints', 'messages') AND s.type IN ('table', 'index')`).Scan(&pages); err != nil {
		return 0, err
	}
	if pages > (math.MaxUint64-(1<<20))/16 {
		return 0, fmt.Errorf("declared vocabulary lists write estimate overflows")
	}
	return 16*pages + (1 << 20), nil
}
