package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"slices"
	"strings"
)

//go:embed reservation_roots.sql
var reservationRootsSQL []byte

//go:embed reservation_roots.go
var reservationRootsSource []byte

func ReservationRoots() Part {
	return Part{Source: slices.Concat(reservationRootsSQL, reservationRootsSource), Apply: migrateReservationRoots, Writes: reservationRootWrites}
}

// A hold without a session and its attached folder belongs to nobody, and one
// of an ended job whose changes cannot land holds nothing. Preserve each
// remaining hold in its session's spelling, including spaces in file names.
func migrateReservationRoots(ctx context.Context, tx *sql.Tx) (err error) {
	projects, err := loadEvidenceProjectRoots(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, string(reservationRootsSQL)); err != nil {
		return err
	}
	if err := copyReservationRoots(ctx, tx, projects); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DROP TABLE unqualified_reservations")
	return err
}

func copyReservationRoots(ctx context.Context, tx *sql.Tx, projects map[string]evidenceProjectRoots) (err error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.path,r.agent,s.id,r.created_at,s.project_id,coalesce(w.workspace_root_id,s.workspace_root_id,'')
 FROM unqualified_reservations r JOIN sessions s ON r.session_id=s.id LEFT JOIN worker_jobs w ON w.id=r.agent
 WHERE w.id IS NULL OR w.status NOT IN ('complete','failed','canceled') OR w.merge_status IN ('pending','applying','rebasing')
 ORDER BY r.created_at, r.path,r.agent`)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var path, agent, session, created, project, active string
		if err := rows.Scan(&path, &agent, &session, &created, &project, &active); err != nil {
			return err
		}
		roots := projects[project]
		root, ok := roots.activeRoot(active)
		if label, rel, qualified := strings.Cut(path, "/"); qualified && strings.HasPrefix(label, "@") {
			if named, found := roots.rootByLabel(label[1:]); found {
				root, ok, path = named, true, rel
			}
		}
		if !ok {
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO call_reservations(root_id,path,agent,session_id,created_at)
   VALUES(?,?,?,?,?) ON CONFLICT(root_id,path,agent) DO NOTHING`, root.id, path, agent, session, created); err != nil {
			return err
		}
	}
	return rows.Err()
}

func reservationRootWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var n uint64
	err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(512+length(CAST(path AS BLOB))+length(CAST(agent AS BLOB))+COALESCE(length(CAST(session_id AS BLOB)),0)),0) FROM call_reservations`).Scan(&n)
	if err != nil {
		return 0, err
	}
	return storageSum(n, n, n, n, recoveryStorageWriteBytes)
}
