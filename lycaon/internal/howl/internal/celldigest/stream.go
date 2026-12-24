// Package celldigest binds SQLite storage classes and exact values.
package celldigest

import (
	"encoding/binary"
	"errors"
	"hash"
	"math"
)

// Scan hashes the actual SQLite storage class before database/sql can
// convert it. Keep only a length-delimited digest, never user cell values.
type Stream struct{ hash.Hash }

func (d Stream) Word(v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	_, _ = d.Write(b[:])
}
func (d Stream) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		_, _ = d.Write([]byte{'n'})
	case int64:
		_, _ = d.Write([]byte{'i'})
		return binary.Write(d, binary.LittleEndian, v)
	case float64:
		_, _ = d.Write([]byte{'f'})
		d.Word(math.Float64bits(v))
	case string:
		_, _ = d.Write([]byte{'s'})
		d.Word(uint64(len(v)))
		for len(v) > 0 {
			n := min(32768, len(v))
			_, _ = d.Write([]byte(v[:n]))
			v = v[n:]
		}
	case []byte:
		_, _ = d.Write([]byte{'b'})
		d.Word(uint64(len(v)))
		_, _ = d.Write(v)
	default:
		return errors.New("unexpected SQL type")
	}
	return nil
}
