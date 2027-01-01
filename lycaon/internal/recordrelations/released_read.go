package recordrelations

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ReleasedRead says which rows a call of a released tool asked for. A tool whose
// calls differ in kind has one entry for each kind.
type ReleasedRead struct {
	// Only limits the entry to calls whose named arguments have one of the
	// values. An empty value is an absent argument.
	Only map[string][]string `yaml:"only,omitempty"`
	// Select are the columns that answer. Distinct gives each row once.
	Select   []string        `yaml:"select"`
	Distinct bool            `yaml:"distinct,omitempty"`
	Where    []ReadCondition `yaml:"where,omitempty"`
	// Newest orders by a column, highest first; Oldest, lowest first.
	Newest string `yaml:"newest,omitempty"`
	Oldest string `yaml:"oldest,omitempty"`
	// Limit names the argument that bounds the rows.
	Limit string `yaml:"limit,omitempty"`
	// Opens says that the selected column names a file that holds the answer.
	Opens bool `yaml:"opens,omitempty"`
}

// ReadCondition bounds a column by an argument of the call or by a fixed value.
// Several values of an argument each match. Without the argument a call is not
// one of this entry, unless the condition is optional or has a default.
type ReadCondition struct {
	Column   string `yaml:"column"`
	Argument string `yaml:"argument,omitempty"`
	Is       any    `yaml:"is,omitempty"`
	// Compare is = unless set.
	Compare string `yaml:"compare,omitempty"`
	// File marks a path argument: it chooses the database, and its column has the
	// path inside that folder.
	File     bool   `yaml:"file,omitempty"`
	Optional bool   `yaml:"optional,omitempty"`
	Default  string `yaml:"default,omitempty"`
	// From finds the value in the row that another argument names.
	From *ReadLookup `yaml:"from,omitempty"`
}

// ReadLookup is the Column of Relation in the row whose Key is the Argument.
type ReadLookup struct {
	Relation Name   `yaml:"relation"`
	Column   string `yaml:"column"`
	Key      string `yaml:"key"`
	Argument string `yaml:"argument"`
}

var readComparisons = []string{"", "=", "<", "<=", ">", ">="}

// ReadPlace finds the folder of a path argument: its database as a command word
// and the path inside it. An empty path is the folder the reader works in.
type ReadPlace func(path string) (database, rel string, ok bool)

// readForCall writes the query that answers a call of a released tool.
func readForCall(relations []Relation, tool string, args map[string]any, place ReadPlace) (CallStatement, bool) {
	for _, r := range relations {
		for _, read := range r.ReleasedReads[tool] {
			if out, ok := read.statement(r, args, place); ok {
				return out, true
			}
		}
	}
	return CallStatement{}, false
}

func (read ReleasedRead) statement(r Relation, args map[string]any, place ReadPlace) (CallStatement, bool) {
	placed := map[string]bool{}
	for argument, values := range read.Only {
		text := ""
		if args[argument] != nil {
			text = fmt.Sprint(args[argument])
		}
		if !slices.Contains(values, text) {
			return CallStatement{}, false
		}
		placed[argument] = true
	}
	path := ""
	var where []string
	for _, c := range read.Where {
		value := args[c.Argument]
		if c.Argument == "" {
			value = c.Is
		}
		if text, ok := value.(string); ok && text == "" {
			value = nil
		}
		if value != nil {
			placed[c.Argument] = true
		}
		switch {
		case value == nil && c.Default != "":
			value = c.Default
		case value == nil && c.From != nil:
			key := args[c.From.Argument]
			if key == nil {
				return CallStatement{}, false
			}
			placed[c.From.Argument] = true
			where = append(where, fmt.Sprintf("%s = (SELECT %s FROM %s WHERE %s = %s LIMIT 1)", c.Column, c.From.Column, c.From.Relation, c.From.Key, sqlScalar(key)))
			continue
		case value == nil && c.Optional:
			continue
		case value == nil:
			return CallStatement{}, false
		}
		if c.File {
			path, _ = value.(string)
			continue
		}
		where = append(where, c.sql(value))
	}
	out := CallStatement{Relation: r.Name, Reads: true, Opens: read.Opens}
	if r.Database == RootDatabase {
		if place == nil {
			return CallStatement{}, false
		}
		database, rel, ok := place(path)
		if !ok || database == "" {
			return CallStatement{}, false
		}
		out.Database = database
		if at := slices.IndexFunc(read.Where, func(c ReadCondition) bool { return c.File }); at >= 0 {
			where = slices.Insert(where, 0, read.Where[at].Column+" = "+SQLText(rel))
		}
	}
	sql := "SELECT "
	if read.Distinct {
		sql += "DISTINCT "
	}
	sql += strings.Join(read.Select, ", ") + " FROM " + string(r.Name)
	if len(where) > 0 {
		sql += "\nWHERE " + strings.Join(where, " AND ")
	}
	if read.Newest != "" {
		sql += "\nORDER BY " + read.Newest + " DESC"
	} else if read.Oldest != "" {
		sql += "\nORDER BY " + read.Oldest
	}
	if limit, ok := wholeNumber(args[read.Limit]); ok {
		placed[read.Limit] = true
		sql += "\nLIMIT " + limit
	}
	out.SQL = sql + ";"
	out.Unplaced = unplaced(args, placed)
	return out, true
}

func (c ReadCondition) sql(value any) string {
	if list, ok := value.([]any); ok {
		values := make([]string, len(list))
		for i, item := range list {
			values[i] = sqlScalar(item)
		}
		return c.Column + " IN (" + strings.Join(values, ", ") + ")"
	}
	compare := c.Compare
	if compare == "" {
		compare = "="
	}
	return c.Column + " " + compare + " " + sqlValue("", value)
}

func wholeNumber(value any) (string, bool) {
	if value == nil {
		return "", false
	}
	text := sqlScalar(value)
	return text, text != "" && strings.Trim(text, "0123456789") == ""
}

func unplaced(args map[string]any, placed map[string]bool) []string {
	var out []string
	for argument, value := range args {
		if value != nil && !placed[argument] {
			out = append(out, argument)
		}
	}
	slices.Sort(out)
	return out
}

// validateReleasedReads checks what the authored entry alone decides. Columns
// are checked once the DDL has given them.
func (e Entry) validateReleasedReads() error {
	for tool, reads := range e.ReleasedReads {
		for _, read := range reads {
			files := 0
			for _, c := range read.Where {
				if !slices.Contains(readComparisons, c.Compare) {
					return fmt.Errorf("a %s call compares %s by unknown %q", tool, c.Column, c.Compare)
				}
				if (c.Argument == "") == (c.Is == nil) {
					return fmt.Errorf("a %s call bounds %s by an argument or by a fixed value", tool, c.Column)
				}
				if c.File {
					files++
				}
			}
			if files > 1 || files == 1 && e.Database != RootDatabase {
				return fmt.Errorf("a %s call chooses one folder, for a root relation", tool)
			}
			if len(read.Select) == 0 || read.Newest != "" && read.Oldest != "" || read.Opens && len(read.Select) != 1 {
				return fmt.Errorf("a %s call selects columns, in one order, and opens one of them", tool)
			}
		}
	}
	return nil
}

// checkReleasedReads refuses a released read of a column that does not exist.
func checkReleasedReads(relations []Relation) error {
	columns := map[Name][]string{}
	for _, r := range relations {
		columns[r.Name] = slices.Concat(r.Columns, r.Arguments)
	}
	for _, r := range relations {
		for _, tool := range slices.Sorted(maps.Keys(r.ReleasedReads)) {
			for _, read := range r.ReleasedReads[tool] {
				named := map[Name][]string{r.Name: slices.Clone(read.Select)}
				for _, order := range []string{read.Newest, read.Oldest} {
					if order != "" {
						named[r.Name] = append(named[r.Name], order)
					}
				}
				for _, c := range read.Where {
					named[r.Name] = append(named[r.Name], c.Column)
					if c.From != nil {
						named[c.From.Relation] = append(named[c.From.Relation], c.From.Column, c.From.Key)
					}
				}
				for relation, used := range named {
					for _, column := range used {
						if !slices.Contains(columns[relation], column) {
							return fmt.Errorf("record relation %s: a %s call reads unknown column %s.%s", r.Name, tool, relation, column)
						}
					}
				}
			}
		}
	}
	return nil
}
