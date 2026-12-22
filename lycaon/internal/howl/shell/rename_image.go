package shell

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// Ask SQLite to rewrite a schema-only copy, including quoted self-references,
// generated columns and partial indexes. Stream the real values just once.
func (s *workspaceStore) renamedLayout(ctx context.Context, old, target, stamp string) ([]declaration, error) {
	release, err := s.in.Budget.Reserve(ctx, s.leases["main"].RootID, 2*ImageBytes)
	if err != nil {
		return nil, err
	}
	defer release()
	ddl, err := independentLayout(ctx, s.c, old)
	if err != nil {
		return nil, err
	}
	err = s.withImage(ctx, nil, func(ctx context.Context, c *sql.Conn) error {
		// This copy is a private in-memory schema, never the source database.
		policy := s.policy
		policy.ReadOnly = false
		if _, err := createTable(ctx, c, old, policy, ddl); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "ALTER TABLE main."+quote(old)+" RENAME TO "+quote(target)); err != nil {
			return err
		}
		var err error
		ddl, err = declarations(ctx, c, target)
		return err
	})
	if err != nil {
		return nil, err
	}
	for i, d := range ddl {
		if d.Kind != "index" {
			continue
		}
		t, _, err := sqlconn.Lex(s.c, d.SQL)
		if err != nil {
			return nil, err
		}
		k := 2
		if len(t) > 1 && schema.Fold(t[1]) == "unique" {
			k++
		}
		if len(t) <= k+2 || schema.Fold(t[k-1]) != "index" || schema.Fold(t[k+1]) != "on" || admit.Identifier(t[k+2]) != schema.Fold(target) {
			return nil, errors.New("invalid transferred index")
		}
		t[k] = quote(fmt.Sprintf("adopted_%s_%d", stamp[:16], i))
		ddl[i].SQL = strings.Join(t, " ")
	}
	return ddl, nil
}
