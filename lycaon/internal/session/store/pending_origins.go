package store

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
)

// Read the journal, staged publications and committed rows at the same
// snapshot. Otherwise a transition between them can hide both records.
func (ev *sqlEvidence) readOrigins(ctx context.Context, sessionID, projectDir, excludeWrite string) (evidence.LedgerOrigins, error) {
	tx, err := ev.core.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return evidence.LedgerOrigins{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := ev.core.queries.WithTx(tx)
	roots, err := sessionCitationRoots(ctx, q, sessionID, projectDir)
	if err != nil {
		return evidence.LedgerOrigins{}, err
	}
	ledger, err := loadMetadataLedger(ctx, q, sessionID, roots, excludeWrite)
	return evidence.LedgerOrigins{SessionID: sessionID, Ledger: ledger, Roots: roots}, err
}

func addPendingOrigins(ctx context.Context, q *db.Queries, sessionID, excludeWrite string, roots evidence.CitationRoots, ledger *evidence.Ledger) error {
	writes, err := q.ListPendingFileWrites(ctx, db.ListPendingFileWritesParams{
		SessionID: sessionID, ExcludeWrite: excludeWrite,
	})
	if err != nil {
		return err
	}
	var journal journalReader
	for _, row := range writes {
		intent, err := journal.read(row.SessionID, row.WriteID, row.FallbackJson, row.FallbackDigest)
		if err != nil {
			return err
		}
		if intent == nil {
			continue
		}
		ledger.IncludePending(roots, intent.Provenance.Origins)
		for _, file := range intent.Provenance.AnnouncedFiles {
			ledger.IncludePending(roots, []evidence.FileOrigin{{
				Path: file.Path, External: true, URLs: intent.Provenance.ObservedURLs,
			}})
		}
	}
	if err := journal.finish(); err != nil {
		return err
	}
	staged, err := q.ListPendingCustodyPublications(ctx, db.ListPendingCustodyPublicationsParams{
		SessionID: sessionID, ExcludeWrite: excludeWrite,
	})
	if err != nil {
		return err
	}
	for _, row := range staged {
		pages, err := q.ListProgramPublicationPages(ctx, row.ProgramID)
		if err != nil {
			return err
		}
		intent, err := decodeProgramPublicationIntent(row.IntentJson, pages, row.IntentDigest)
		if err != nil {
			return err
		}
		ledger.IncludePending(roots, intent.Provenance.Origins)
	}
	return nil
}
