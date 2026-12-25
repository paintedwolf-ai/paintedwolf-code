package watch

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
)

// unreadableRegistrationError reports a stored watch that does not decode.
type unreadableRegistrationError struct {
	watchID   string
	sessionID string
	cause     error
}

func (e *unreadableRegistrationError) Error() string {
	return "read watch " + e.watchID + ": " + e.cause.Error()
}

func (e *unreadableRegistrationError) Unwrap() error { return e.cause }

// queryRegistrations reads the watches something is told to. One that does not
// decode keeps nothing from the others: it is left out and logged once.
func queryRegistrations(ctx context.Context, s *Store, q db.DBTX, query string, args ...any) ([]Registration, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var regs []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		var unreadable *unreadableRegistrationError
		if errors.As(err, &unreadable) {
			if _, said := s.unreadable.LoadOrStore(unreadable.watchID, true); !said {
				slog.ErrorContext(ctx, "a watch cannot be read and is left out until it is repaired",
					"watch_id", unreadable.watchID, "session_id", unreadable.sessionID, "error", unreadable.cause)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		regs = append(regs, reg)
	}
	return regs, rows.Err()
}
