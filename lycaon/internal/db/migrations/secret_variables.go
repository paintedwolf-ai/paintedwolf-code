package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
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

const secretVariablesShape = "44499f5760a2548dfa57b5c1c50735ecc55d764a11f2d22cd59021f9741e3f98"

var secretVariablesStep = Step{
	ID:       "secret-variables",
	From:     Baseline{Revision: 5, Shape: progressVerificationShape},
	To:       Baseline{Revision: 5, Shape: secretVariablesShape},
	Checksum: "443f419ab37484c319604e3464a443ec441b296eb2ea95dfd948e6036fadcf7d",
}

func secretVariablesSource() []byte {
	out := make([]byte, 0, len(secretVariablesSQL)+len(secretVariablesIndexesSQL))
	out = append(out, secretVariablesSQL...)
	out = append(out, []byte(secretVariablesIndexesSQL)...)
	return out
}

// WithSecretVariables extends every registered format from the sealed
// progress-verification main shape to the secret-variables shape without
// altering historical Revision5 checksums or routes.
func (r *Registry) WithSecretVariables(target Baseline) (*Registry, error) {
	previous := secretVariablesStep.From
	sealed, err := r.WithProgressVerification(previous)
	if err != nil {
		return nil, err
	}
	part := SecretVariables()
	if target != secretVariablesStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != secretVariablesStep.Checksum {
		return nil, fmt.Errorf("unrecognized secret variables storage format")
	}
	sealed.formatSteps[previous] = composeStep(secretVariablesStep, part)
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
	defer func() { _ = rows.Close() }()
	var records []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.projectID, &r.scope, &r.chatSessionID, &r.name); err != nil {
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
		variable := deriveMigrationSecretVariable(r.name, seen)
		seen[variable] = true
		if _, err := tx.ExecContext(ctx, `UPDATE managed_secrets SET variable = ? WHERE id = ?`, variable, r.id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, secretVariablesIndexesSQL)
	return err
}

const maxMigrationSecretVariableLength = 64

var migrationReservedSecretVariables = map[string]bool{
	"IFS": true, "OPTIND": true, "OPTARG": true, "OPTERR": true,
	"PIPESTATUS": true, "RANDOM": true, "LINENO": true, "SECONDS": true,
	"BASH": true, "BASH_VERSION": true, "SHLVL": true, "PPID": true,
	"UID": true, "EUID": true, "GROUPS": true, "HOSTNAME": true,
	"HOSTTYPE": true, "OSTYPE": true, "MACHTYPE": true, "REPLY": true,
	"PWD": true, "OLDPWD": true, "_": true,
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true,
	"SHELL": true, "TERM": true, "LANG": true, "LANGUAGE": true,
	"LC_ALL": true, "LC_CTYPE": true, "LC_COLLATE": true, "LC_MESSAGES": true,
	"LC_MONETARY": true, "LC_NUMERIC": true, "LC_TIME": true, "NO_COLOR": true,
	"TMPDIR": true, "TMP": true, "TEMP": true, "TZ": true,
	"EDITOR": true, "VISUAL": true, "PAGER": true,
	"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true,
	"XDG_STATE_HOME": true, "XDG_RUNTIME_DIR": true,
	"BASH_ENV": true, "ENV": true, "NODE_OPTIONS": true,
	"PERL5OPT": true, "RUBYOPT": true, "SSLKEYLOGFILE": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
	"GIT_SSH_COMMAND": true, "GIT_TERMINAL_PROMPT": true, "GIT_ASKPASS": true,
	"xcrun_db": true,
}

func deriveMigrationSecretVariable(label string, occupied map[string]bool) string {
	var b strings.Builder
	b.Grow(len(label))
	lastUnderscore := false
	for _, r := range label {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
			lastUnderscore = false
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - ('a' - 'A'))
			lastUnderscore = false
		case r >= '0' && r <= '9':
			b.WriteRune(r)
			lastUnderscore = false
		default:
			if !lastUnderscore && b.Len() > 0 {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	stem := strings.Trim(b.String(), "_")
	if stem == "" {
		stem = "SECRET"
	}
	if stem[0] >= '0' && stem[0] <= '9' {
		stem = "_" + stem
	}
	if len(stem) > maxMigrationSecretVariableLength {
		stem = stem[:maxMigrationSecretVariableLength]
	}
	taken := func(name string) bool {
		return migrationReservedSecretVariables[name] || occupied[name]
	}
	if !taken(stem) {
		return stem
	}
	tryStem := func(base string, maxN int) (string, bool) {
		for n := 2; n <= maxN; n++ {
			suffix := fmt.Sprintf("_%d", n)
			stemLen := min(len(base), maxMigrationSecretVariableLength-len(suffix))
			cand := base[:stemLen] + suffix
			if !taken(cand) {
				return cand, true
			}
		}
		return "", false
	}
	if cand, ok := tryStem(stem, 1024); ok {
		return cand
	}
	prefixed := "SECRET_" + stem
	if len(prefixed) > maxMigrationSecretVariableLength {
		prefixed = strings.TrimRight(prefixed[:maxMigrationSecretVariableLength], "_")
	}
	if !taken(prefixed) {
		return prefixed
	}
	if cand, ok := tryStem(prefixed, 1024); ok {
		return cand
	}
	if cand, ok := tryStem("SECRET", 100000); ok {
		return cand
	}
	return "SECRET"
}
