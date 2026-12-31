package reach

import (
	"cmp"
	"fmt"
	"go/token"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint"
)

// Column is one stored column and where its table is declared.
type Column struct {
	Table, Name, Pos string
}

// sqlText is a string some reachable function holds, and that function's package.
type sqlText struct{ pkg, text string }

var (
	sqlNoise       = regexp.MustCompile(`--[^\n]*|'(?:[^']|'')*'`)
	sqlName        = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	createColumns  = regexp.MustCompile(`(?i)^\s*create\s+table\s+(?:if\s+not\s+exists\s+)?["` + "`" + `]?([a-z_][a-z0-9_]*)["` + "`" + `]?\s*\(`)
	renameTable    = regexp.MustCompile(`(?i)^\s*alter\s+table\s+["` + "`" + `]?([a-z_][a-z0-9_]*)["` + "`" + `]?\s+rename\s+to\b`)
	createLayout   = regexp.MustCompile(`(?i)^\s*(?:create\s+(?:virtual\s+)?table|create\s+index|alter\s+table)\b`)
	tableRule      = regexp.MustCompile(`(?i)^(?:primary|unique|foreign|check|constraint)\b`)
	enforcedColumn = regexp.MustCompile(`(?i)\b(?:primary\s+key|unique|references)\b`)
	insertColumns  = regexp.MustCompile(`(?i)\binto\s+["` + "`" + `]?\w+["` + "`" + `]?(?:\s+as\s+\w+)?\s*\([^()]*\)`)
	incomingRow    = regexp.MustCompile(`(?i)\bexcluded\s*\.\s*\w+`)
	assignments    = regexp.MustCompile(`(?i)\bset\b`)
	assignedName   = regexp.MustCompile(`^\s*(?:["` + "`" + `]?\w+["` + "`" + `]?|\([^()]*\))\s*=`)
	assignmentsEnd = regexp.MustCompile(`(?i)^(?:where|returning|from)\b`)
	wordOrParen    = regexp.MustCompile(`\w+|[()]`)
	wholeRow       = regexp.MustCompile(`(?i)\b(?:select\s+(?:distinct\s+|all\s+)?|returning\s+)\*|\.\s*\*|,\s*\*`)
)

// blank replaces each match with spaces, so offsets and lines stay.
func blank(re *regexp.Regexp, text string) string {
	return re.ReplaceAllStringFunc(text, blankText)
}

func blankText(text string) string {
	out := []byte(text)
	for i, b := range out {
		if b != '\n' {
			out[i] = ' '
		}
	}
	return string(out)
}

// statements splits SQL text without its comments and literals. Offsets are
// those in text.
func statements(text string, visit func(offset int, statement string)) {
	offset := 0
	for _, statement := range strings.SplitAfter(blank(sqlNoise, text), ";") {
		visit(offset, statement)
		offset += len(statement)
	}
}

// createdColumns lists the columns text's CREATE TABLE statements declare. The
// database itself uses those a key or a reference holds, so they are left out.
func createdColumns(text string, pos func(offset int) string) []Column {
	var out []Column
	statements(text, func(offset int, statement string) {
		m := createColumns.FindStringSubmatchIndex(statement)
		if m == nil {
			return
		}
		table := strings.ToLower(statement[m[2]:m[3]])
		enforced := map[string]bool{}
		var names []string
		for _, item := range listItems(statement[m[1]:]) {
			item = strings.TrimSpace(item)
			switch {
			case tableRule.MatchString(item):
				if enforcedColumn.MatchString(item) {
					for _, held := range lowerNames(item) {
						enforced[held] = true
					}
				}
			case !enforcedColumn.MatchString(item):
				names = append(names, strings.ToLower(sqlName.FindString(item)))
			}
		}
		for _, name := range names {
			if name != "" && !enforced[name] {
				out = append(out, Column{Table: table, Name: name, Pos: pos(offset + m[2])})
			}
		}
	})
	return out
}

func lowerNames(statement string) []string {
	return sqlName.FindAllString(strings.ToLower(statement), -1)
}

// listItems splits what follows an opening parenthesis at its commas, up to
// the closing one.
func listItems(text string) []string {
	var out []string
	depth, start := 0, 0
	for i := range len(text) {
		switch text[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return append(out, text[start:i])
			}
			depth--
		case ',':
			if depth == 0 {
				out = append(out, text[start:i])
				start = i + 1
			}
		}
	}
	return append(out, text[start:])
}

// withoutTargets blanks the columns that SET clauses assign and keeps the values.
func withoutTargets(statement string) string {
	out := []byte(statement)
	for _, set := range assignments.FindAllStringIndex(statement, -1) {
		at := set[1]
		for _, item := range listItems(assignmentList(statement[at:])) {
			if m := assignedName.FindStringIndex(item); m != nil {
				copy(out[at:], blankText(item[:m[1]]))
			}
			at += len(item) + 1
		}
	}
	return string(out)
}

// assignmentList cuts text where the SET clause it starts with ends.
func assignmentList(text string) string {
	depth := 0
	for _, word := range wordOrParen.FindAllStringIndex(text, -1) {
		switch text[word[0]] {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth < 0 || depth == 0 && assignmentsEnd.MatchString(text[word[0]:]) {
			return text[:word[0]]
		}
	}
	return text
}

// columnReads collects which columns SQL reads. A name counts for every table
// its statement names, so a finding is certain and a miss is possible.
type columnReads struct {
	tables map[string]bool
	read   map[string]bool // "table.column", and "table.*" for whole rows
}

func (r *columnReads) mark(tables, names []string) {
	for _, table := range tables {
		for _, name := range names {
			r.read[table+"."+name] = true
		}
	}
}

// add notes what text reads and returns the tables it names. A statement that
// names none may be a part of one put together elsewhere in its package; its
// names are returned instead.
func (r *columnReads) add(text string) (tables, fragment []string) {
	statements(text, func(_ int, statement string) {
		names := lowerNames(statement)
		var named []string
		for _, name := range names {
			if r.tables[name] {
				named = append(named, name)
			}
		}
		if len(named) == 0 {
			fragment = append(fragment, names...)
			return
		}
		tables = append(tables, named...)
		if createLayout.MatchString(statement) {
			return
		}
		if wholeRow.MatchString(statement) {
			r.mark(named, []string{"*"})
		}
		r.mark(named, lowerNames(withoutTargets(blank(incomingRow, blank(insertColumns, statement)))))
	})
	return tables, fragment
}

// writeOnlyColumns reports columns of the schema file, and of the tables
// reachable code creates, that no reachable statement reads. A table that
// unread already names is not reported again column by column, and a queried
// schema's columns are read by its users.
func writeOnlyColumns(schema Schema, unread []archlint.Finding, passes []*pass) []archlint.Finding {
	texts, queried := map[sqlText]string{}, map[sqlText]bool{}
	for _, p := range passes {
		maps.Copy(queried, p.queried)
		for text, pos := range p.texts {
			texts[text] = pos
		}
	}
	columns := slices.Clone(schema.Columns)
	reads := columnReads{tables: map[string]bool{}, read: map[string]bool{}}
	for text, pos := range texts {
		created := createdColumns(text.text, func(int) string { return pos })
		for _, c := range created {
			reads.tables[c.Table] = true
		}
		if !queried[text] {
			columns = append(columns, created...)
		}
	}
	// Two stores may each have a table of one name; the first place is named.
	slices.SortFunc(columns, func(a, b Column) int {
		return cmp.Or(cmp.Compare(a.Table, b.Table), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Pos, b.Pos))
	})
	columns = slices.CompactFunc(columns, func(a, b Column) bool { return a.Table == b.Table && a.Name == b.Name })

	for _, c := range columns {
		reads.tables[c.Table] = true
	}
	for _, body := range schema.Readers {
		reads.add(body)
	}
	tables, fragments := map[string][]string{}, map[string][]string{}
	for text := range texts {
		named, fragment := reads.add(text.text)
		tables[text.pkg] = append(tables[text.pkg], named...)
		fragments[text.pkg] = append(fragments[text.pkg], fragment...)
	}
	for pkg, named := range tables {
		slices.Sort(named)
		reads.mark(slices.Compact(named), fragments[pkg])
	}

	inSchema := map[string]bool{}
	for _, t := range schema.Tables {
		inSchema[strings.ToLower(t.Name)] = true
	}
	known := map[string]bool{}
	for _, f := range unread {
		known[strings.ToLower(f.Key)] = true
	}
	for text := range texts {
		statements(text.text, func(_ int, statement string) {
			if m := renameTable.FindStringSubmatch(statement); m != nil {
				if name := strings.ToLower(m[1]); !inSchema[name] {
					known[name] = true
				}
			}
		})
	}
	var out []archlint.Finding
	for _, c := range columns {
		key := c.Table + "." + c.Name
		if known[c.Table] || reads.read[c.Table+".*"] || reads.read[key] {
			continue
		}
		out = append(out, archlint.Finding{
			Kind: KindWriteOnlyColumn, Key: key, Pos: c.Pos,
			Message: "column " + key + " is stored but no shipped program reads it",
		})
	}
	return out
}

// recordText keeps a string that may be SQL, with the first place known for it.
func (p *pass) recordText(cfg Config, pkg, text string, pos token.Position) {
	key := sqlText{pkg: pkg, text: text}
	if at := p.texts[key]; at != "" {
		return
	}
	p.texts[key] = ""
	if pos.IsValid() {
		p.texts[key] = relPos(cfg.Dir, pos)
	}
}

// linePos names the line of an offset in the text of the file at path.
func linePos(path, text string) func(offset int) string {
	return func(offset int) string {
		return fmt.Sprintf("%s:%d", path, 1+strings.Count(text[:offset], "\n"))
	}
}
