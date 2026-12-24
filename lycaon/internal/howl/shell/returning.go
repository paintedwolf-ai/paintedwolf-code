package shell

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// query runs an admitted statement and returns its rows. SQLite computes the
// RETURNING list of a virtual table from the values the statement gave, which
// lack the columns the host fills in. So that list is read from the new rows.
func (s *session) query(ctx context.Context, p *admit.Plan) (*sql.Rows, error) {
	returning, ok := admit.SplitReturning(p.Tokens)
	if !p.HasRequestWrites() || !ok {
		return s.store.c.QueryContext(ctx, p.SQL, s.arguments...)
	}
	if _, err := s.store.c.ExecContext(ctx, returning.Insert, s.arguments...); err != nil {
		return nil, err
	}
	text := returning.Read(s.records.StatementInserts())
	tokens, _, err := sqlconn.Lex(s.store.c, text)
	if err != nil {
		return nil, err
	}
	read, err := s.store.policy.Compile(ctx, s.store.c, text, tokens)
	if err != nil {
		return nil, err
	}
	if err := sqlconn.Authorize(s.store.c, read.Check); err != nil {
		return nil, err
	}
	return s.store.c.QueryContext(ctx, text, s.arguments[returning.Anonymous:]...)
}
