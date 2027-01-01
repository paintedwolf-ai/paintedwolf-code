package shell

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// query runs an admitted statement and returns its rows. SQLite computes the
// RETURNING list of a virtual table from the values the statement gave, which
// lack the columns the host fills in. So that list is read from the new rows.
func (s *workspaceStore) query(ctx context.Context, p *admit.Plan, records *recordsql.Module, arguments []any) (*sql.Rows, error) {
	returning, ok := admit.SplitReturning(p.Tokens)
	if !p.HasRequestWrites() || !ok {
		return s.c.QueryContext(ctx, p.SQL, arguments...)
	}
	inserted, listed := returning.Arguments(arguments)
	if _, err := s.c.ExecContext(ctx, returning.Insert, inserted...); err != nil {
		return nil, err
	}
	// What was allowed for the insert does not cover the lookups of Compile.
	if err := sqlconn.Authorize(s.c, nil); err != nil {
		return nil, err
	}
	text := returning.Read(records.StatementInserts())
	tokens, _, err := sqlconn.Lex(s.c, text)
	if err != nil {
		return nil, err
	}
	read, err := s.policy.Compile(ctx, s.c, text, tokens)
	if err != nil {
		return nil, err
	}
	if err := sqlconn.Authorize(s.c, read.Check); err != nil {
		return nil, err
	}
	return s.c.QueryContext(ctx, text, listed...)
}
