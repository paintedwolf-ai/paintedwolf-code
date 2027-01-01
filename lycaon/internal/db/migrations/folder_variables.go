package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

//go:embed folder_variables.go
var folderVariablesImplementation []byte

//go:embed folder_variables.sql
var folderVariablesSQL string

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

// FolderVariables adds a stored shell variable name to each project root.
func FolderVariables() Part {
	return Part{
		Source:   append(append([]byte{}, folderVariablesImplementation...), folderVariablesSQL...),
		Apply:    migrateFolderVariables,
		Validate: validateFolderVariables,
		Writes:   func(context.Context, DBTX, uint64) (uint64, error) { return recoveryStorageWriteBytes, nil },
	}
}

func migrateFolderVariables(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, folderVariablesSQL); err != nil {
		return fmt.Errorf("prepare project root variables: %w", err)
	}
	list, err := variableBackfillRows(ctx, tx)
	if err != nil {
		return err
	}
	if err := releaseHostLabels(ctx, tx, list); err != nil {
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
	return nil
}

// hostFolderLabels are the labels that name a chat's own folders at this
// revision. Released versions let a project folder carry "output".
var hostFolderLabels = []string{"scratch", "output"}

// releaseHostLabels renames the folders that carry a host label, to the name
// that attaching them now would give.
func releaseHostLabels(ctx context.Context, tx *sql.Tx, list []variableBackfillRow) error {
	taken := func(projectID, label string) bool {
		return slices.ContainsFunc(list, func(r variableBackfillRow) bool {
			return r.projectID == projectID && strings.EqualFold(r.label, label)
		})
	}
	for i, r := range list {
		if !slices.ContainsFunc(hostFolderLabels, func(host string) bool { return strings.EqualFold(r.label, host) }) {
			continue
		}
		next := 2
		for taken(r.projectID, r.label+"-"+strconv.Itoa(next)) {
			next++
		}
		list[i].label = r.label + "-" + strconv.Itoa(next)
		if _, err := tx.ExecContext(ctx, `UPDATE project_roots SET label = ? WHERE id = ?`, list[i].label, r.id); err != nil {
			return fmt.Errorf("rename project_roots.label of %s: %w", r.id, err)
		}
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
	if isReservedMigratedRootVariable(base + "_2") {
		base = "folder_" + base
		if free(base) {
			return base
		}
	}
	for i := 2; ; i++ {
		candidate := base + "_" + strconv.Itoa(i)
		if free(candidate) {
			return candidate
		}
	}
}

type variableBackfillRow struct {
	id        string
	projectID string
	label     string
}

func variableBackfillRows(ctx context.Context, tx *sql.Tx) (list []variableBackfillRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, project_id, label FROM project_roots WHERE kind != 'outside' ORDER BY project_id, added_at, id`)
	if err != nil {
		return nil, fmt.Errorf("query project_roots for variable backfill: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r variableBackfillRow
		if err := rows.Scan(&r.id, &r.projectID, &r.label); err != nil {
			return nil, fmt.Errorf("scan project_roots row: %w", err)
		}
		list = append(list, r)
	}
	return list, rows.Err()
}
