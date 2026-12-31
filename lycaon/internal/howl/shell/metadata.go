package shell

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/pkg/api"
)

// metadataQuery accepts a single standalone metadata source. Keep SQLite in
// charge of expressions, filtering, grouping, ordering, limits and binding.
func metadataQuery(tokens []string) (string, string, error) {
	if schema.Fold(tokens[0]) != "select" {
		return "", "", nil
	}
	from := -1
	single := true
	depth := 0
	sources := false
	for i, t := range tokens {
		if admit.Identifier(t) == "howl_metadata" {
			single = false
		}
		switch schema.Fold(t) {
		case "(":
			depth++
		case ")":
			depth--
		case ",":
			if sources && depth == 0 {
				single = false
			}
		case "where", "order", "limit", "group", "having", "window":
			sources = false
		case "from":
			sources = true
			if from < 0 {
				from = i
			} else {
				single = false
			}
		case "select":
			if i != 0 {
				single = false
			}
		case "join", "union", "except", "intersect":
			single = false
		}
	}
	if from < 0 || from+1 >= len(tokens) {
		return "", "", nil
	}
	db := "main"
	target := from + 1
	if target+2 < len(tokens) && tokens[target+1] == "." {
		db = admit.Identifier(tokens[target])
		target += 2
	}
	name := admit.Identifier(tokens[target])
	if name != "sqlite_schema" && name != "sqlite_master" {
		return "", "", nil
	}
	if !single {
		return "", "", errors.New("mixed schema query")
	}
	source := "temp.howl_metadata"
	suffix := tokens[target+1:]
	if len(suffix) == 0 {
		source += " AS " + quote(name)
	} else {
		switch schema.Fold(suffix[0]) {
		case "where", "order", "group", "limit", ";", "having", "window":
			source += " AS " + quote(name)
		}
	}
	return db, strings.Join(tokens[:from+1], " ") + " " + source + " " + strings.Join(suffix, " "), nil
}

func (s *session) metadata(ctx context.Context, db, text string) error {
	if !s.store.policy.Schemas[db] {
		return errors.New("unknown metadata scope")
	}
	tokens, _, err := sqlconn.Lex(s.store.c, text)
	if err != nil {
		return err
	}
	p, err := s.store.policy.CompileMetadata(ctx, s.store.c, text, tokens)
	if err != nil {
		return err
	}
	if err := s.bind(p); err != nil {
		return err
	}
	return s.transact(ctx, func(bool) error {
		deps, err := s.listObjects(ctx, db)
		if err != nil {
			return err
		}
		return s.execute(ctx, p, deps, &api.CommandDatabaseStatement{})
	})
}

// listObjects fills temp.howl_metadata with the objects of db that the caller
// may see, and returns what the list depends on.
func (s *session) listObjects(ctx context.Context, db string) (proof, error) {
	deps := proof{}
	if lease := s.store.leases[db]; lease != nil {
		deps.add(Source{Root: lease.RootID, Relation: "workspace"})
	}
	if _, err := s.store.c.ExecContext(ctx, "DELETE FROM temp.howl_metadata"); err != nil {
		return nil, err
	}
	// #nosec G202 -- Only the quoted schema alias varies.
	rows, err := s.store.c.QueryContext(ctx, "SELECT type,name,tbl_name,rootpage,sql FROM "+quote(db)+".sqlite_schema ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, name, table string
		var rootpage int64
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &table, &rootpage, &ddl); err != nil {
			return nil, err
		}
		if strings.HasPrefix(schema.Fold(table), "howl_") || strings.HasPrefix(schema.Fold(table), "sqlite_") {
			continue
		}
		if allowed, _ := s.store.policy.MayRead(db, table); !allowed {
			continue
		}
		visible, shown, err := s.store.listed(ctx, db, kind, table, nil)
		if err != nil {
			return nil, err
		}
		if !shown {
			continue
		}
		for _, src := range visible {
			deps.add(Source{Root: src.Root, Relation: "workspace"})
		}
		if _, err = s.store.c.ExecContext(ctx, "INSERT INTO temp.howl_metadata VALUES(?,?,?,?,?)", kind, name, table, rootpage, ddl); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return deps, nil
}
