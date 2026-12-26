package shell

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/internal/celldigest"
)

// The copy's row id is the original one when that was addressable, and the
// copying order otherwise. The caller lifted the column limit for it.
func (s *workspaceStore) preimageDigest(ctx context.Context, name, descriptor string, columns int, expected int64) (string, error) {
	// #nosec G202 -- backupName uses a fixed prefix and a hex digest.
	rows, err := s.c.QueryContext(ctx, "SELECT rowid,* FROM main."+backupName(name)+" ORDER BY rowid")
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	if len(cols) != columns+1 {
		return "", fail(Recovery, "checkpoint width mismatch")
	}
	d := celldigest.Stream{Hash: sha256.New()}
	_, _ = d.Write([]byte("howl preimage v1\x00"))
	d.Word(uint64(len(cols)))
	if err := d.Scan(descriptor); err != nil {
		return "", err
	}
	args := make([]any, len(cols))
	for i := range args {
		args[i] = d
	}
	count := int64(0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := rows.Scan(args...); err != nil {
			return "", err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count != expected {
		return "", fail(Recovery, "checkpoint count mismatch")
	}
	return fmt.Sprintf("%x", d.Sum(nil)), nil
}
