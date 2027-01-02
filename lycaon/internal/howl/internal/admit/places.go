package admit

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// Unqualified returns the database in which SQLite finds a relation's name where
// the statement names none.
func (p *Plan) Unqualified(name string) string { return p.places[name] }

// schemaOf returns db, or for an unqualified name of a relation the schema in
// which SQLite finds it. SQLite omits the schema for count(*) or EXISTS.
func (a Policy) schemaOf(db, name string) string {
	if db == "" {
		return a.places[name]
	}
	return db
}

// findPlaces returns, for each name of a relation, the first database that holds a
// table or view of that name, in the order SQLite looks: the relation itself, or an
// object a program saved under its name. A table or view is the row that names
// itself; an index or trigger names its table.
func (a Policy) findPlaces(ctx context.Context, c *sql.Conn) (found map[string]string, err error) {
	databases, err := searchOrder(ctx, c)
	if err != nil {
		return nil, err
	}
	parts, places := make([]string, len(databases)), make([]any, len(databases))
	for i, db := range databases {
		parts[i] = `SELECT ?,name FROM "` + strings.ReplaceAll(db, `"`, `""`) + `".sqlite_schema WHERE name=tbl_name`
		places[i] = i
	}
	rows, err := c.QueryContext(ctx, strings.Join(parts, " UNION ALL ")+" ORDER BY 1", places...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	found = map[string]string{}
	for rows.Next() {
		var at int
		var name string
		if err := rows.Scan(&at, &name); err != nil {
			return nil, err
		}
		name = Fold(name)
		if a.relation(name) && found[name] == "" {
			found[name] = databases[at]
		}
	}
	return found, rows.Err()
}

// relation reports whether a folder's or the records database declares name.
func (a Policy) relation(name string) bool {
	root := a.Objects[name].Kind
	return root == schema.Graph || root == schema.Record || a.Objects[schema.RecordsSchema+"."+name].Kind == schema.Record
}

// namesRelation reports whether the statement text names any declared relation.
func (a Policy) namesRelation(named statementNames) bool {
	for name := range named.after {
		if a.relation(name) {
			return true
		}
	}
	return false
}

// searchOrder lists the databases in the order SQLite looks an unqualified name
// up: TEMP, main, then the attached ones in the order of their attachment.
func searchOrder(ctx context.Context, c *sql.Conn) (out []string, err error) {
	rows, err := c.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	out = []string{"temp"}
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return nil, err
		}
		if name = Fold(name); name != "temp" {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

// judgeUnplaced judges the reads for which SQLite named no database, because no
// column is read. It does not say which object it found, so every object that
// the name can mean must be allowed.
func (a Policy) judgeUnplaced(ctx context.Context, c *sql.Conn, p *Plan, own statementNames, reads []Action) error {
	texts, err := temporaryBodies(ctx, c)
	if err != nil {
		return err
	}
	texts = append(texts, own)
	for _, read := range reads {
		for _, db := range a.meanings(Fold(read.X), texts) {
			read.Database = db
			if refusal := a.judge(p, read); refusal != nil {
				return refusal
			}
		}
	}
	return nil
}

// temporaryBodies returns the names in each TEMP view and trigger. A statement
// can read through them, and they do not see its WITH tables. SQLite always
// names the database for what a saved view or trigger reads.
func temporaryBodies(ctx context.Context, c *sql.Conn) ([]statementNames, error) {
	bodies, err := temporarySQL(ctx, c)
	if err != nil {
		return nil, err
	}
	out := make([]statementNames, 0, len(bodies)+1)
	for _, body := range bodies {
		tokens, _, err := sqlconn.Lex(c, body)
		if err != nil {
			return nil, err
		}
		out = append(out, namesIn(tokens))
	}
	return out, nil
}

func temporarySQL(ctx context.Context, c *sql.Conn) (out []string, err error) {
	// Only a table or an index has a root page.
	rows, err := c.QueryContext(ctx, "SELECT sql FROM temp.sqlite_schema WHERE ifnull(rootpage, 0) = 0")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, rows.Err()
}

// meanings returns the databases in which the texts can mean name, "" where
// it is not known. A WITH table is in none.
func (a Policy) meanings(name string, texts []statementNames) []string {
	found, used := map[string]bool{}, false
	for _, text := range texts {
		for before := range text.after[name] {
			switch {
			case before == "":
				used = true
				if !text.with[name] {
					found[a.places[name]] = true
				}
			case a.Schemas[before]:
				used = true
				found[before] = true
			}
		}
	}
	if !used {
		return []string{a.places[name]}
	}
	return slices.Sorted(maps.Keys(found))
}

// statementNames is what the text of a statement, view or trigger says about the
// names in it.
type statementNames struct {
	// with holds the tables of a WITH clause that covers the whole text. There a
	// bare name of one always means it: SQLite refuses one that reads itself.
	with map[string]bool
	// after holds what stands before the dot of a name, "" for a bare name.
	after map[string]map[string]bool
}

func namesIn(tokens []string) statementNames {
	n := statementNames{with: withTables(tokens), after: map[string]map[string]bool{}}
	for i, token := range tokens {
		if i+1 < len(tokens) && tokens[i+1] == "." {
			continue
		}
		name, before := Identifier(token), ""
		if i > 1 && tokens[i-1] == "." {
			before = Identifier(tokens[i-2])
		}
		if n.after[name] == nil {
			n.after[name] = map[string]bool{}
		}
		n.after[name][before] = true
	}
	return n
}

// withTables returns the tables of a WITH clause that starts the statement, or
// the query of EXPLAIN or CREATE ... AS.
func withTables(tokens []string) map[string]bool {
	at := func(i int) string {
		if i < 0 || i >= len(tokens) {
			return ""
		}
		return Fold(tokens[i])
	}
	i := 0
	switch at(0) {
	case "explain":
		if i = 1; at(1) == "query" {
			i = 3
		}
	case "create":
		for i < len(tokens) && !(at(i) == "as" && at(i+1) == "with") {
			i++
		}
		i++
	}
	if at(i) != "with" {
		return nil
	}
	if i++; at(i) == "recursive" {
		i++
	}
	out := map[string]bool{}
	for {
		name := i
		if i++; at(i) == "(" {
			i = pastParens(tokens, i)
		}
		if at(i) != "as" {
			return out
		}
		for i++; at(i) == "not" || at(i) == "materialized"; {
			i++
		}
		if at(i) != "(" {
			return out
		}
		out[Identifier(tokens[name])] = true
		if i = pastParens(tokens, i); at(i) != "," {
			return out
		}
		i++
	}
}

// pastParens returns the index after the parenthesis that closes the one at i.
func pastParens(tokens []string, i int) int {
	for depth := 0; i < len(tokens); i++ {
		switch tokens[i] {
		case "(":
			depth++
		case ")":
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return i
}
