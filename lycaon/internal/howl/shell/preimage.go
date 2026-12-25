package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

type preimage struct {
	Root, Table      string
	DDL              []declaration
	Sources          []Source
	Sequence         sql.NullInt64
	Rows, Generation int64
	// RowID says that the copy's own row ids are the table's.
	RowID bool
}

func backupName(name string) string {
	return fmt.Sprintf("howl_before_%x", sha256.Sum256([]byte(schema.Fold(name))))
}
func backupColumn(i int) string { return "c" + strconv.Itoa(i) }
func backupDDL(name string, n int) string {
	cols := make([]string, n)
	for i := range cols {
		cols[i] = backupColumn(i)
	}
	return "CREATE TABLE " + backupName(name) + "(" + strings.Join(cols, ",") + ")"
}

func (s *workspaceStore) checkpointLayout(ctx context.Context, db string, required map[string]string) error {
	// #nosec G202 -- quote escapes schema and stored names. Backup names are hex and rowid aliases are fixed.
	rows, err := s.c.QueryContext(ctx, "SELECT name,columns FROM "+quote(db)+".howl_checkpoint")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return err
		}
		count++
		if n < 1 || n > hardening.MaxColumns || count > 256 || s.policy.Reserved(name) {
			return fail(Recovery, "invalid recovery layout")
		}
		required[backupName(name)] = backupDDL(name, n)
	}
	return rows.Err()
}

func (s *workspaceStore) clearCheckpoints(ctx context.Context, except int64) error {
	rows, err := s.c.QueryContext(ctx, "SELECT name FROM main.howl_checkpoint WHERE generation<>?", except)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		names = append(names, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := s.c.ExecContext(ctx, "DROP TABLE main."+backupName(name)); err != nil {
			return err
		}
	}
	_, err = s.c.ExecContext(ctx, "DELETE FROM main.howl_checkpoint WHERE generation<>?", except)
	return err
}
