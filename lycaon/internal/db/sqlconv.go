package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
)

func ParseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

func NullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func StringFromNull(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

func MarshalJSON(v any) (sql.NullString, error) {
	if v == nil {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return sql.NullString{}, err
	}
	if string(b) == "null" {
		return sql.NullString{}, nil
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func UnmarshalJSON(ns sql.NullString, dest any) error {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	return json.Unmarshal([]byte(ns.String), dest)
}

func TimePtrFromNull(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := ParseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func NullTimePtr(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: timelayout.Format(*t), Valid: true}
}

// INPlaceholders returns n comma-separated ? markers for parameterized IN clauses.
func INPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, 2*n-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b[2*i-1] = ','
		}
		b[2*i] = '?'
	}
	return string(b)
}

// ErrDamaged marks a stored value that was read and that no reader can use.
var ErrDamaged = errors.New("damaged stored value")

// IsDamaged reports whether a read failed on what is stored rather than on the
// store: reading it again gives the same answer until the value is repaired.
func IsDamaged(err error) bool {
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	var at *time.ParseError
	return errors.Is(err, ErrDamaged) || isCorrupt(err) || errors.As(err, &syntax) || errors.As(err, &kind) || errors.As(err, &at)
}

// DamagedRows are the stored rows that readers leave out until they are repaired, each with its last cause.
type DamagedRows struct{ named sync.Map }

// LeaveOut logs that the row with this key is left out, once for each cause until it is read again.
func (d *DamagedRows) LeaveOut(ctx context.Context, key any, cause error, message string, args ...any) {
	if last, named := d.named.Swap(key, cause.Error()); !named || last != cause.Error() {
		slog.ErrorContext(ctx, message, append(args, "error", cause)...)
	}
}

// Read records that the row with this key could be read.
func (d *DamagedRows) Read(key any) { d.named.Delete(key) }
