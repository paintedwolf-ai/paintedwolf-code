package graphsql

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/celldigest"
)

// EvidenceDigest binds the exact typed values SQLite may consume, including
// generation-local IDs only when read. Inventory and coverage bind negative
// results even for empty tables. Cache a single projection per prepared scan.
func (m *Module) EvidenceDigest(alias, name string, cols map[string]bool) (string, error) {
	scan := m.scans[tableKey{alias, name}]
	if scan == nil || m.statement == nil {
		return "", errors.New("unprepared graph evidence")
	}
	projection := strings.Join(slices.Sorted(maps.Keys(cols)), "/")
	if scan.digest != "" && scan.projection == projection {
		return scan.digest, nil
	}
	snapshot := m.aliases[alias].cache.snapshot
	d := celldigest.Stream{Hash: sha256.New()}
	for _, v := range []string{"workspace-evidence/v1", snapshot.ContentDigest, name, projection} {
		if err := d.Scan(v); err != nil {
			return "", err
		}
	}
	if scan.streaming {
		if err := d.Scan(m.aliases[alias].id); err != nil {
			return "", err
		}
		for _, p := range slices.Sorted(maps.Keys(scan.namedPaths)) {
			if err := d.Scan(p); err != nil {
				return "", err
			}
		}
		scan.digest = hex.EncodeToString(d.Sum(nil))
		scan.projection = projection
		return scan.digest, nil
	}
	indexes := []int{}
	for i, column := range m.objects[name].Columns {
		if cols[column.Name] || name == "snapshot" {
			indexes = append(indexes, i)
		}
	}
	d.Word(uint64(len(scan.rows)))
	for _, row := range scan.rows {
		if err := m.statement.Err(); err != nil {
			return "", err
		}
		for _, i := range indexes {
			if err := d.Scan(row[i]); err != nil {
				return "", err
			}
		}
	}
	relation := m.objects["coverage"].Position("relation")
	for _, row := range snapshot.Tables["coverage"] {
		if err := m.statement.Err(); err != nil {
			return "", err
		}
		if row[relation] != name {
			continue
		}
		for _, v := range row {
			if err := d.Scan(v); err != nil {
				return "", err
			}
		}
	}
	scan.digest = hex.EncodeToString(d.Sum(nil))
	scan.projection = projection
	return scan.digest, nil
}
