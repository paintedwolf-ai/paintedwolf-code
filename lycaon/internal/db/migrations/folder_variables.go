package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

//go:embed folder_variables.go
var folderVariablesImplementation []byte

var (
	folderVarRepeatUnder = regexp.MustCompile(`_+`)
	folderVarReserved    = map[string]struct{}{
		"scratch":     {},
		"output":      {},
		"http_proxy":  {},
		"https_proxy": {},
		"ftp_proxy":   {},
		"all_proxy":   {},
		"no_proxy":    {},
	}
)

func folderVariablesPart() Part {
	return Part{
		Source:   folderVariablesImplementation,
		Apply:    migrateFolderVariables,
		Validate: validateFolderVariables,
		Writes:   func(context.Context, DBTX, uint64) (uint64, error) { return recoveryStorageWriteBytes, nil },
	}
}

func migrateFolderVariables(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `ALTER TABLE project_roots ADD COLUMN variable TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add project_roots.variable column: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, project_id, label FROM project_roots WHERE kind != 'outside' ORDER BY project_id, added_at, id`)
	if err != nil {
		return fmt.Errorf("query project_roots for variable backfill: %w", err)
	}
	type rootRow struct {
		id        string
		projectID string
		label     string
	}
	var list []rootRow
	for rows.Next() {
		var r rootRow
		if err := rows.Scan(&r.id, &r.projectID, &r.label); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan project_roots row: %w", err)
		}
		list = append(list, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	occupiedByProject := map[string]map[string]struct{}{}
	for _, r := range list {
		occupied := occupiedByProject[r.projectID]
		if occupied == nil {
			occupied = map[string]struct{}{}
			occupiedByProject[r.projectID] = occupied
		}
		name := allocateMigratedRootVariable(r.label, occupied)
		occupied[name] = struct{}{}
		if _, err := tx.ExecContext(ctx, `UPDATE project_roots SET variable = ? WHERE id = ?`, name, r.id); err != nil {
			return fmt.Errorf("backfill project_roots.variable for %s: %w", r.id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_project_roots_variable ON project_roots(project_id, variable) WHERE kind != 'outside' AND variable != ''`); err != nil {
		return fmt.Errorf("create idx_project_roots_variable: %w", err)
	}
	return nil
}

func validateFolderVariables(ctx context.Context, tx *sql.Tx) error {
	var missing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_roots WHERE kind != 'outside' AND variable = ''`).Scan(&missing); err != nil {
		return err
	}
	if missing != 0 {
		return fmt.Errorf("%d attached/draft project roots lack a variable name", missing)
	}
	var outsideWithVar int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_roots WHERE kind = 'outside' AND variable != ''`).Scan(&outsideWithVar); err != nil {
		return err
	}
	if outsideWithVar != 0 {
		return fmt.Errorf("%d outside namespaces carry a variable name", outsideWithVar)
	}
	return nil
}

func isReservedMigratedRootVariable(name string) bool {
	if _, ok := folderVarReserved[name]; ok {
		return true
	}
	// Freeze the launcher's reserved names at this migration revision so
	// later launcher changes cannot alter the names assigned on upgrade.
	switch name {
	case "bash_env", "env", "node_options", "perl5opt", "rubyopt", "sslkeylogfile",
		"path", "home", "user", "logname", "tmpdir", "tmp", "temp",
		"xdg_cache_home", "xdg_config_home", "xdg_data_home", "xdg_state_home",
		"lang", "language", "no_color", "term", "pager", "scratch_dir":
		return true
	}
	for _, prefix := range []string{"ld_", "dyld_", "git_", "lycaon_", "lc_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func deriveMigratedRootVariable(label string) string {
	s := strings.ToLower(strings.TrimSpace(label))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := strings.Trim(folderVarRepeatUnder.ReplaceAllString(b.String(), "_"), "_")
	if name == "" {
		name = "folder"
	} else if name[0] >= '0' && name[0] <= '9' {
		name = "_" + name
	}
	if isReservedMigratedRootVariable(name) {
		name = "folder_" + name
	}
	return name
}

func allocateMigratedRootVariable(label string, occupied map[string]struct{}) string {
	base := deriveMigratedRootVariable(label)
	free := func(candidate string) bool {
		if isReservedMigratedRootVariable(candidate) {
			return false
		}
		_, taken := occupied[candidate]
		return !taken
	}
	if free(base) {
		return base
	}
	for i := 2; ; i++ {
		candidate := base + "_" + strconv.Itoa(i)
		if free(candidate) {
			return candidate
		}
	}
}
