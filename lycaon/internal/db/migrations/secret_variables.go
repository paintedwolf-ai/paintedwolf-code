package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

//go:embed secret_variables.sql
var secretVariablesSQL []byte

const secretVariablesIndexesSQL = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_secrets_variable_project
    ON managed_secrets(project_id, variable)
    WHERE scope = 'project' AND variable <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_secrets_variable_chat
    ON managed_secrets(project_id, chat_session_id, variable)
    WHERE scope = 'chat' AND variable <> '';
`

func secretVariablesSource() []byte {
	out := make([]byte, 0, len(secretVariablesSQL)+len(secretVariablesIndexesSQL))
	out = append(out, secretVariablesSQL...)
	out = append(out, []byte(secretVariablesIndexesSQL)...)
	return out
}

// ProgressVerificationBaseline returns the sealed pre-feature main baseline
// immediately preceding secret-variables.
func ProgressVerificationBaseline() Baseline {
	return Baseline{Revision: 5, Shape: progressVerificationShape}
}

// WithSecretVariables extends every registered format from the sealed
// progress-verification main shape to the secret-variables shape without
// altering historical Revision5 checksums or routes.
func (r *Registry) WithSecretVariables(target Baseline) (*Registry, error) {
	previous := Baseline{Revision: 5, Shape: progressVerificationShape}
	sealed, err := r.WithProgressVerification(previous)
	if err != nil {
		return nil, err
	}
	part := SecretVariables()
	step := Step{
		ID:       "secret-variables",
		From:     previous,
		To:       target,
		Checksum: fmt.Sprintf("%x", sha256.Sum256(part.Source)),
	}
	sealed.formatSteps[previous] = composeStep(step, part)
	sealed.current = target
	return sealed, nil
}

// SecretVariables adds durable shell variable names to managed secrets,
// backfilling existing non-jar records deterministically in creation order.
func SecretVariables() Part {
	return Part{
		Source: secretVariablesSource(),
		Apply:  applySecretVariables,
		Writes: secretVariablesWriteBytes,
	}
}

// secretVariablesWriteBytes estimates writes across managed_secrets rows and
// both partial unique indexes (project and chat scope).
func secretVariablesWriteBytes(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var count int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_secrets`).Scan(&count); err != nil {
		return 0, err
	}
	if count < 0 {
		count = 0
	}
	// Reserve 1 KiB per secret row (table rewrite + two index entries) plus 64 KiB fixed index overhead.
	return uint64(count)*1024 + (64 << 10), nil
}

func applySecretVariables(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(secretVariablesSQL)); err != nil {
		return err
	}
	type row struct {
		id            string
		projectID     string
		scope         string
		chatSessionID sql.NullString
		name          string
	}
	rows, err := tx.QueryContext(ctx, `
SELECT id, project_id, scope, chat_session_id, name
FROM managed_secrets
WHERE origin NOT IN ('cookie_jar', 'token_jar')
ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return err
	}
	var records []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.projectID, &r.scope, &r.chatSessionID, &r.name); err != nil {
			_ = rows.Close()
			return err
		}
		records = append(records, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	type scopeKey struct {
		projectID     string
		scope         string
		chatSessionID string
	}
	occupied := map[scopeKey]map[string]bool{}
	for _, r := range records {
		key := scopeKey{projectID: r.projectID, scope: r.scope, chatSessionID: r.chatSessionID.String}
		seen := occupied[key]
		if seen == nil {
			seen = map[string]bool{}
			occupied[key] = seen
		}
		variable, _ := secretmatch.DeriveUniqueSecretVariableName(r.name, func(cand string) bool {
			return seen[cand]
		})
		seen[variable] = true
		if _, err := tx.ExecContext(ctx, `UPDATE managed_secrets SET variable = ? WHERE id = ?`, variable, r.id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, secretVariablesIndexesSQL)
	return err
}
