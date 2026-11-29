package store

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
)

type journalRow struct {
	id, project, session, input string
}

// MigratePromptRecovery seals pre-envelope rows before recovery and API traffic.
func MigratePromptRecovery(ctx context.Context, database *db.Store, dir string) error {
	err := db.MigrateRecoveryStorage(ctx, database, "prompt-inputs-v2", func(ctx context.Context, tx *sql.Tx) (bool, error) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO messages_fts(messages_fts,rank) VALUES('secure-delete',1)"); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO evidence_fts(evidence_fts,rank) VALUES('secure-delete',1)"); err != nil {
			return false, err
		}
		var aead cipher.AEAD
		for _, table := range []string{"prompt_submissions", "turns"} {
			cursor := ""
			for {
				rows, err := tx.QueryContext(ctx, "SELECT id,project_id,session_id,input_json FROM "+table+" WHERE id>? ORDER BY id LIMIT 64", cursor)
				if err != nil {
					return false, err
				}
				page, err := readJournalPage(rows)
				if err != nil {
					return false, err
				}
				for _, row := range page {
					cursor = row.id
					if row.input == "" || strings.HasPrefix(row.input, `"`+journalPrefix) {
						continue
					}
					if aead == nil {
						aead, err = credentialstore.RecoveryCipher(dir, credentialstore.NamespacePromptRecovery)
						if err != nil {
							return false, err
						}
					}
					kind := "submission"
					if table == "turns" {
						kind = "turn"
					}
					sealed, err := sealJournal(aead, kind, row.id, row.project, row.session, row.input)
					if err != nil {
						return false, err
					}
					if _, err = tx.ExecContext(ctx, "UPDATE "+table+" SET input_json=? WHERE id=?", sealed, row.id); err != nil {
						return false, fmt.Errorf("migrate %s recovery input: %w", kind, err)
					}
				}
				if len(page) < 64 {
					break
				}
			}
		}
		// Even an empty live table can have previously deleted recovery pages.
		return true, nil
	})
	if err == nil {
		// Resume cleanup after an interrupted transcript rewrite.
		database.RequestWALTruncation()
	}
	return err
}

func readJournalPage(rows *sql.Rows) ([]journalRow, error) {
	defer rows.Close()
	var page []journalRow
	for rows.Next() {
		var row journalRow
		if err := rows.Scan(&row.id, &row.project, &row.session, &row.input); err != nil {
			return nil, err
		}
		page = append(page, row)
	}
	return page, rows.Err()
}
