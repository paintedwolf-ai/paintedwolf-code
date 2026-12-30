package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
)

//go:embed scan_pass_required_roots.sql
var scanPassRequiredRootsSQL []byte

//go:embed scan_pass_required_roots.go
var scanPassRequiredRootsImplementation []byte

// ScanPassRequiredRoots freezes required roots and incarnations on scan passes
// at creation and stores per-root proof completion records.
func ScanPassRequiredRoots() Part {
	return Part{Source: append(append([]byte(nil), scanPassRequiredRootsSQL...), scanPassRequiredRootsImplementation...), Apply: migrateScanPassRequiredRoots, Writes: scanPassRequiredRootsWrites}
}

// passRoot is the frozen root of a pass in this revision's encoding.
type passRoot struct {
	RootID        string          `json:"root_id"`
	Incarnation   string          `json:"incarnation"`
	ProjectID     string          `json:"project_id"`
	CanonicalPath string          `json:"canonical_path"`
	Scanners      json.RawMessage `json:"scanners"`
}

// migrateScanPassRequiredRoots gives a recorded pass the one project folder at
// its path, when that folder was attached before the pass was requested. Any
// other pass stays without a root, because none can be named for certain.
func migrateScanPassRequiredRoots(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(scanPassRequiredRootsSQL)); err != nil {
		return err
	}
	passes, err := passesOfOneRoot(ctx, tx)
	if err != nil {
		return err
	}
	for id, root := range passes {
		raw, err := json.Marshal([]passRoot{root})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE security_full_passes SET required_roots_json = ? WHERE id = ?`, string(raw), id); err != nil {
			return err
		}
	}
	return nil
}

func passesOfOneRoot(ctx context.Context, tx *sql.Tx) (map[string]passRoot, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id, p.scanners_json, r.id, r.project_id, r.path
		FROM security_full_passes p
		JOIN project_roots r ON r.path = p.canonical_path AND r.kind != 'outside'
		WHERE julianday(r.added_at) <= julianday(p.requested_at)
		  AND NOT EXISTS (
		      SELECT 1 FROM project_roots other
		      WHERE other.path = r.path AND other.kind != 'outside' AND other.id != r.id
		  )`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]passRoot{}
	for rows.Next() {
		var id, scannersJSON string
		var root passRoot
		if err := rows.Scan(&id, &scannersJSON, &root.RootID, &root.ProjectID, &root.CanonicalPath); err != nil {
			return nil, err
		}
		if json.Valid([]byte(scannersJSON)) {
			root.Scanners = json.RawMessage(scannersJSON)
		} else {
			root.Scanners = json.RawMessage("[]")
		}
		life := sha256.Sum256([]byte(root.RootID + "\x00" + root.CanonicalPath))
		root.Incarnation = hex.EncodeToString(life[:8])
		out[id] = root
	}
	return out, rows.Err()
}

func scanPassRequiredRootsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages, added uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(pgsize), 0) FROM dbstat WHERE name = 'security_full_passes'`).Scan(&pages); err != nil {
		return 0, err
	}
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(CAST(canonical_path AS BLOB)) + 512), 0) FROM security_full_passes`).Scan(&added); err != nil {
		return 0, err
	}
	return storageSum(pages, pages, added, added, recoveryStorageWriteBytes)
}
