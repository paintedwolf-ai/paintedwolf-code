package admit

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// scope finds the schema that holds a name a statement leaves unqualified, in
// SQLite's order: TEMP, main, then each attached database as it was attached.
type scope struct {
	policy Policy
	order  []string
	saved  map[Object]bool // the user's tables and views; true for a view
}

func (a Policy) scope(ctx context.Context, c *sql.Conn) (scope, error) {
	s := scope{policy: a, order: []string{"temp"}, saved: map[Object]bool{}}
	attached, err := attachedSchemas(ctx, c)
	if err != nil {
		return s, err
	}
	for _, alias := range attached {
		if alias != "temp" && alias != schema.CatalogSchema && a.Schemas[alias] {
			s.order = append(s.order, alias)
		}
	}
	for _, alias := range s.order {
		if err := s.load(ctx, c, alias); err != nil {
			return s, err
		}
	}
	return s, nil
}

func attachedSchemas(ctx context.Context, c *sql.Conn) (aliases []string, err error) {
	rows, err := c.QueryContext(ctx, "SELECT name FROM pragma_database_list ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var alias string
		if err := rows.Scan(&alias); err != nil {
			return nil, err
		}
		aliases = append(aliases, Fold(alias))
	}
	return aliases, rows.Err()
}

func (s scope) load(ctx context.Context, c *sql.Conn, alias string) (err error) {
	// #nosec G202 -- the alias is one of the connection's own schemas, quoted.
	rows, err := c.QueryContext(ctx, `SELECT name, type FROM "`+strings.ReplaceAll(alias, `"`, `""`)+`".sqlite_schema`)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		switch kind {
		case "table":
			s.saved[Object{alias, Fold(name)}] = false
		case "view":
			s.saved[Object{alias, Fold(name)}] = true
		}
	}
	return rows.Err()
}

func (s scope) holds(alias, name string) bool {
	if _, ok := s.saved[Object{alias, name}]; ok {
		return true
	}
	declared := s.policy.Object(alias, name)
	return alias != "temp" && declared.Kind != 0 && declared.Records == s.policy.Sourceless[alias]
}

// find returns the schema that SQLite takes name from, or "" when none holds it.
func (s scope) find(name string) string {
	for _, alias := range s.order {
		if s.holds(alias, name) {
			return alias
		}
	}
	return ""
}

// Holder returns the schema that an unqualified name means, or "".
func (a Policy) Holder(ctx context.Context, c *sql.Conn, name string) (string, error) {
	s, err := a.scope(ctx, c)
	if err != nil {
		return "", err
	}
	return s.find(Fold(name)), nil
}

// readUnqualified admits the reads that SQLite reported without a schema, such
// as those of count(*) and of a PRAGMA, under the schema that each name means. A saved view
// means its own schema. A common table expression inside a view hides which view
// it is in, so the name then also counts for the schema of every view read.
func (a Policy) readUnqualified(ctx context.Context, c *sql.Conn, p *Plan, reads []Action) error {
	if len(reads) == 0 {
		return nil
	}
	s, err := a.scope(ctx, c)
	if err != nil {
		return err
	}
	var inViews []string
	for action := range p.actions {
		inViews = append(inViews, s.savedViewSchemas(Fold(action.Origin))...)
	}
	for _, read := range reads {
		name, origin := Fold(read.X), Fold(read.Origin)
		if read.Code == sqlite.AuthPragma {
			name = Fold(read.Y)
		}
		aliases := s.savedViewSchemas(origin)
		if s.saved[Object{"temp", origin}] || len(aliases) == 0 {
			if origin != "" && len(aliases) == 0 {
				aliases = slices.Clone(inViews)
			}
			aliases = append(aliases, s.find(name))
		}
		aliases = slices.DeleteFunc(aliases, func(alias string) bool { return alias == "" || !s.holds(alias, name) })
		if len(aliases) == 0 {
			aliases = []string{""}
		}
		slices.Sort(aliases)
		for _, alias := range slices.Compact(aliases) {
			read.Database = alias
			if denied := a.reachRefusal(read); denied != nil {
				return &Refusal{Code: read.Code, NotAvailable: denied}
			}
			if !a.record(p, read) {
				return &Refusal{Code: read.Code}
			}
		}
	}
	return nil
}

// savedViewSchemas returns the schemas other than TEMP that hold a view of name.
func (s scope) savedViewSchemas(name string) (aliases []string) {
	for _, alias := range s.order {
		if alias != "temp" && s.saved[Object{alias, name}] {
			aliases = append(aliases, alias)
		}
	}
	return aliases
}
