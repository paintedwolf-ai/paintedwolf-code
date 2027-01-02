package shell

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Place is a line and a column of the submitted SQL, both counted from 1.
type Place struct{ Line, Column int }

// SQLFaultKind says what is wrong at the place of a SQLFaultError.
type SQLFaultKind int

const (
	// SQLEnded is a statement that ends before it is complete.
	SQLEnded SQLFaultKind = iota + 1
	// SQLQuoteOpen is quoted text that never closes.
	SQLQuoteOpen
	// SQLUnexpected is a word or sign that cannot stand there.
	SQLUnexpected
	// SQLNameUnresolved is a name that no table there has, or more than one has.
	SQLNameUnresolved
	// SQLFunctionRefused is a function that SQLite does not have, or not so.
	SQLFunctionRefused
	// SQLPartRefused is another part of a statement that SQLite refuses.
	SQLPartRefused
	// SQLTableMissing is a table that the view does not have. It has no place.
	SQLTableMissing
	// SQLColumnMissing is a column that Table does not have. It has no place.
	SQLColumnMissing
)

// maxFaultText bounds each quote of the submitted SQL in a fault.
const maxFaultText = 40

// SQLFaultError is where and why SQLite does not compile a statement. Its texts
// are the author's own SQL, as it may be shown.
type SQLFaultError struct {
	Kind SQLFaultKind
	At   Place
	// Text stands at the place and Before in front of it.
	Text, Before string
	// Bracket is the last one that the statement leaves open.
	Bracket       *Place
	Table, Column string
	// Columns are those of the declared relations that the statement names, as
	// relation.column, when a column is what does not resolve. ColumnsMore counts
	// the ones left out.
	Columns     []string
	ColumnsMore int
	// HeldBy is the kind of database that holds the missing Table, when one does.
	HeldBy recordrelations.Database
}

func (*SQLFaultError) Error() string { return "statement does not compile" }

// SQLFault returns the place of an error in submitted SQL.
func SQLFault(err error) (*SQLFaultError, bool) { return errors.AsType[*SQLFaultError](err) }

// ParameterError reports values that do not fit the parameters of a statement.
type ParameterError struct {
	// Parameters and Values are how many the statement has and was given.
	Parameters, Values int
	// Missing is a parameter without a value. OtherForm means that the values
	// were given by position for a name, or by name for a position.
	Missing   string
	OtherForm bool
	// Unsupported means that Missing is no way to write a parameter.
	Unsupported bool
}

func (*ParameterError) Error() string { return "parameters do not match their values" }

// StatementParameters returns the mismatch of a statement's parameters.
func StatementParameters(err error) (*ParameterError, bool) {
	return errors.AsType[*ParameterError](err)
}

// compileError adds to a classified failure to compile text what is wrong and where.
// A name that exists and is withheld was refused before, under its own kind.
func (s *session) compileError(ctx context.Context, text string, tokens []string, classified error) error {
	if form, ok := errors.AsType[*admit.ParameterFormError](classified); ok {
		return classify(Syntax, &ParameterError{Missing: form.Parameter, Unsupported: true})
	}
	if kind := Kind(classified); kind != Syntax && kind != UnknownObject && kind != ValueCount {
		return classified
	}
	// A place next to a secret would tell about its text or length.
	secret := s.secrets().holds(text)
	found, findErr := sqlconn.FindFault(s.store.c, text)
	if findErr != nil {
		return classified
	}
	fault := &SQLFaultError{}
	switch found.Kind {
	case sqlconn.FaultEnd:
		fault.Kind = SQLEnded
	case sqlconn.FaultQuote:
		fault.Kind = SQLQuoteOpen
	case sqlconn.FaultToken:
		fault.Kind = SQLUnexpected
	case sqlconn.FaultUse, sqlconn.FaultNone:
		if Kind(classified) == ValueCount {
			return classified
		}
		if found.Kind == sqlconn.FaultNone {
			if !secret {
				fault = s.missingName(ctx, tokens)
			}
			if secret || fault == nil {
				return classify(UnknownObject, classified)
			}
			return classify(UnknownObject, errors.Join(fault, classified))
		}
		fault.Kind = usedAs(text[found.Offset+len(found.Token):], found.Token)
	}
	if !secret {
		fault.At = s.place(text, found.Offset)
		fault.Text = clip(found.Token, false)
		if fault.Kind == SQLNameUnresolved {
			fault.Text = clip(qualifiedName(tokens, text[found.Offset:], found.Token), false)
			_, tables := namedTables(tokens)
			s.stateColumns(fault, tables)
		}
		fault.Before = clip(strings.Join(strings.Fields(text[:found.Offset]), " "), true)
		if found.Open >= 0 {
			at := s.place(text, found.Open)
			fault.Bracket = &at
		}
	}
	kind := UnknownObject
	if found.Kind != sqlconn.FaultUse {
		kind = Syntax
	}
	return classify(kind, errors.Join(fault, classified))
}

func usedAs(rest, token string) SQLFaultKind {
	switch {
	case !isName(token):
		return SQLPartRefused
	case strings.HasPrefix(strings.TrimLeft(rest, " \t\n\f\r"), "("):
		return SQLFunctionRefused
	}
	return SQLNameUnresolved
}

// qualifiedName adds the parts that follow a name after a dot.
func qualifiedName(tokens []string, rest, name string) string {
	for at := range tokens {
		if tokens[at] != name {
			continue
		}
		whole := name
		for next := at + 1; next+1 < len(tokens) && tokens[next] == "."; next += 2 {
			whole += "." + tokens[next+1]
		}
		if strings.HasPrefix(rest, whole) {
			return whole
		}
	}
	return name
}

func isName(token string) bool {
	first, _ := utf8.DecodeRuneInString(token)
	return first == '_' || first == '"' || first == '`' || first == '[' || first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first >= utf8.RuneSelf
}

// place converts a byte of the statement to its line and column in the input.
func (s *session) place(text string, at int) Place {
	before := text[:at]
	origin := s.origin
	if origin.Line == 0 {
		origin = Place{Line: 1, Column: 1}
	}
	if lines := strings.Count(before, "\n"); lines > 0 {
		return Place{Line: origin.Line + lines, Column: utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:]) + 1}
	}
	return Place{Line: origin.Line, Column: origin.Column + utf8.RuneCountInString(before)}
}

// clip keeps the start or the end of a text.
func clip(text string, end bool) string {
	runes := []rune(text)
	switch {
	case len(runes) <= maxFaultText:
		return text
	case end:
		return "…" + string(runes[len(runes)-maxFaultText:])
	}
	return string(runes[:maxFaultText]) + "…"
}

// maxNameChecks bounds the lookups for one refused statement.
const maxNameChecks = 100

// missingName finds the table, or the column that a write names, which this view
// does not have. SQLite gives those errors no place. It names nothing in a
// statement with a table that access refuses, so that it tells nothing about one.
func (s *session) missingName(ctx context.Context, tokens []string) *SQLFaultError {
	target, tables := namedTables(tokens)
	checks := 0
	may := func() bool {
		checks++
		return checks <= maxNameChecks && ctx.Err() == nil
	}
	for _, table := range tables {
		if !may() {
			return nil
		}
		if s.refuses(ctx, table) {
			return nil
		}
		if lacks, err := sqlconn.LacksTable(s.store.c, table); err == nil && lacks {
			return &SQLFaultError{Kind: SQLTableMissing, Table: clip(table, false), HeldBy: s.heldBy(table)}
		}
	}
	if target == "" {
		return nil
	}
	for _, column := range writtenColumns(tokens) {
		if !may() {
			return nil
		}
		if lacks, err := sqlconn.LacksColumn(s.store.c, target, column); err == nil && lacks {
			fault := &SQLFaultError{Kind: SQLColumnMissing, Table: clip(target, false), Column: clip(column, false)}
			s.stateColumns(fault, []string{target})
			return fault
		}
	}
	return nil
}

// maxFaultColumns bounds the columns that a fault lists.
const maxFaultColumns = 80

// stateColumns lists the columns of the declared relations among tables. A table
// that someone saved is not one, also under the name of a relation: its names are
// not the host's to repeat.
func (s *session) stateColumns(fault *SQLFaultError, tables []string) {
	listed := map[string]bool{}
	for _, table := range tables {
		db, name := splitTable(table)
		obj := s.store.policy.Object(db, name)
		if readable, _ := s.store.policy.MayRead(db, name); !readable || listed[obj.Qualified()] {
			continue
		}
		var names, quoted []string
		for _, column := range obj.Columns {
			if !column.Hidden {
				names, quoted = append(names, obj.Name+"."+column.Name), append(quoted, quote(column.Name))
			}
		}
		if lacks, err := sqlconn.LacksColumn(s.store.c, table, quoted...); err != nil || lacks {
			continue
		}
		listed[obj.Qualified()] = true
		shown := min(len(names), maxFaultColumns-len(fault.Columns))
		fault.Columns = append(fault.Columns, names[:shown]...)
		fault.ColumnsMore += len(names) - shown
	}
}

// heldBy names the kind of database that declares a table and lets this reader
// read it.
func (s *session) heldBy(table string) recordrelations.Database {
	_, name := splitTable(table)
	held, ok := recordrelations.QueryTableDatabase(name)
	if !ok {
		return ""
	}
	if reach := s.store.policy.Reach; reach != nil {
		if readable, _ := reach.CanReadObject(name, held == recordrelations.RootDatabase); !readable {
			return ""
		}
	}
	return held
}

// splitTable divides a table of namedTables into its schema, if it has one, and
// its name.
func splitTable(table string) (db, name string) {
	table = schema.Fold(table)
	if db, name, ok := strings.Cut(table, "."); ok {
		return db, name
	}
	return "", table
}

// refuses reports that access to a table is refused.
func (s *session) refuses(ctx context.Context, table string) bool {
	_, err := s.store.policy.Compile(ctx, s.store.c, "SELECT 1 FROM "+table, []string{"SELECT"})
	_, refused := errors.AsType[*admit.Refusal](err)
	return refused
}

// namedTables lists the tables that a statement names after the word that
// introduces one, without the names that its WITH clause defines. Target is the
// one that an INSERT or UPDATE writes.
func namedTables(tokens []string) (target string, tables []string) {
	word := func(i int) string {
		if i >= 0 && i < len(tokens) {
			return schema.Fold(tokens[i])
		}
		return ""
	}
	var defined []string
	if slices.ContainsFunc(tokens, func(token string) bool { return schema.Fold(token) == "with" }) {
		for i := range tokens {
			if before := word(i - 1); (before == "with" || before == "recursive" || before == ",") && (word(i+1) == "as" || word(i+1) == "(") {
				defined = append(defined, word(i))
			}
		}
	}
	for i := range tokens {
		writes := false
		switch word(i - 1) {
		case "from":
			if word(i-2) == "distinct" {
				continue
			}
		case "join":
		case "table":
			if before := word(i - 2); before != "drop" && before != "alter" {
				continue
			}
		case "into":
			writes = true
		case "update":
			// An upsert and a conflict clause put another word there.
			if word(i) == "set" || word(i) == "or" {
				continue
			}
			writes = true
		default:
			continue
		}
		if !isName(tokens[i]) || slices.Contains(defined, word(i)) {
			continue
		}
		name := tokens[i]
		if word(i+1) == "." && i+2 < len(tokens) {
			name += "." + tokens[i+2]
		}
		if writes && target == "" {
			target = name
		}
		tables = append(tables, name)
	}
	return target, tables
}

// writtenColumns lists the columns that an INSERT names or an UPDATE sets.
func writtenColumns(tokens []string) []string {
	var columns []string
	word := func(i int) string { return schema.Fold(tokens[i]) }
	into := slices.IndexFunc(tokens, func(token string) bool { return schema.Fold(token) == "into" })
	if into >= 0 {
		for i := into + 2; i < len(tokens); i++ {
			if tokens[i] == "(" {
				for i++; i < len(tokens) && tokens[i] != ")"; i++ {
					if isName(tokens[i]) {
						columns = append(columns, tokens[i])
					}
				}
				break
			}
			if tokens[i] != "." && tokens[i-1] != "." {
				break
			}
		}
	}
	set := slices.IndexFunc(tokens, func(token string) bool { return schema.Fold(token) == "set" })
	if set < 0 {
		return columns
	}
	depth := 0
	for i := set + 1; i < len(tokens); i++ {
		switch {
		case tokens[i] == "(":
			depth++
		case tokens[i] == ")":
			depth--
		case depth > 0:
		case word(i) == "where" || word(i) == "from" || word(i) == "returning":
			return columns
		case isName(tokens[i]) && i+1 < len(tokens) && tokens[i+1] == "=" && (i == set+1 || tokens[i-1] == ","):
			columns = append(columns, tokens[i])
		}
	}
	return columns
}
