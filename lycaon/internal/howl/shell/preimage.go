package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
)

type preimage struct {
	Root, Table      string
	DDL              []declaration
	Sources          []Source
	Sequence         sql.NullInt64
	Rows, Generation int64
}

func backupName(name string) string {
	return fmt.Sprintf("howl_before_%x", sha256.Sum256([]byte(admit.Fold(name))))
}
func backupDDL(name string, n int) string {
	cols := make([]string, n)
	for i := range cols {
		cols[i] = "c" + strconv.Itoa(i)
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
		if n < 1 || n > 512 || count > 256 || s.policy.Reserved(name) {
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

func (s *workspaceStore) capture(ctx context.Context, name string, generation, rowCount int64) error {
	deps, err := s.objects(ctx, "main", name)
	if err != nil {
		return err
	}
	if err := s.authorize(ctx, deps); err != nil {
		return err
	}
	s.tx.mark(deps)
	m := preimage{Generation: generation, Root: s.leases["main"].RootID, Sources: deps.ordered(), Rows: rowCount}
	if err := s.c.QueryRowContext(ctx, "SELECT name FROM main.howl_objects WHERE name=? AND kind='table'", name).Scan(&m.Table); err != nil {
		return err
	}
	m.DDL, err = declarations(ctx, s.c, m.Table)
	if err != nil {
		return err
	}
	var seq bool
	if err := s.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')").Scan(&seq); err != nil {
		return err
	}
	if seq {
		err = s.c.QueryRowContext(ctx, "SELECT seq FROM main.sqlite_sequence WHERE name=?", m.Table).Scan(&m.Sequence)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	cols, err := storedColumns(ctx, s.c, m.Table)
	if err != nil {
		return err
	}
	if _, err = s.c.ExecContext(ctx, backupDDL(name, len(cols))); err != nil {
		return err
	}
	// #nosec G202 -- quote escapes schema and stored names. Backup names are hex and rowid aliases are fixed.
	if _, err = s.c.ExecContext(ctx, "INSERT INTO main."+backupName(name)+" SELECT "+strings.Join(cols, ",")+" FROM main."+quote(m.Table)); err != nil {
		return err
	}
	descriptor, err := json.Marshal(m)
	if err != nil {
		return err
	}
	digest, err := s.preimageDigest(ctx, name, string(descriptor), len(cols), rowCount)
	if err != nil {
		return err
	}
	_, err = s.c.ExecContext(ctx, "INSERT INTO main.howl_checkpoint VALUES(?,?,?,?,?)", name, generation, digest, len(cols), string(descriptor))
	return err
}
