package shell

import (
	"context"
	"crypto/sha256"

	"fmt"

	"github.com/lycaon/lycaon/internal/howl/internal/celldigest"
)

// The last stored column preserves the original rowid when it was
// addressable. ORDER BY uses the independent preimage insertion order.
func (s *session) preimageDigest(ctx context.Context, name, descriptor string, columns int, expected int64) (string, error) {
	rows, err := s.c.QueryContext(ctx, "SELECT * FROM main."+backupName(name)+" ORDER BY rowid")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil || len(cols) != columns {
		return "", fail(Recovery, "checkpoint width mismatch")
	}
	d := celldigest.Stream{Hash: sha256.New()}
	d.Write([]byte("howl preimage v1\x00"))
	d.Word(uint64(columns))
	if err = d.Scan(descriptor); err != nil {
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
