package storedrecords

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// statement is what one SQL statement does to its table.
type statement struct {
	// table is the one a rewrite changes in rows it did not create.
	table string
	// reads are the tables a SELECT takes its result from.
	reads []string
	// columns are the columns a SELECT or RETURNING hands out by position; an
	// expression has none.
	columns []string
	// guarded marks a rewrite whose condition compares a column it sets, so that
	// a row another transaction changed first is left alone.
	guarded bool
	// returning marks a rewrite that hands out the rows it changed.
	returning bool
	// sets are the columns a rewrite changes, by folded name; nil is all.
	sets map[string]bool
	// keys are the parameters that only find the row, by folded name.
	keys map[string]bool
	// parameters are the bound values in order.
	parameters []parameter
	// unread marks a rewrite, or a statement of unknown kind, with a part known
	// only at run time.
	unread bool
}

// parameter is one bound value of a statement.
type parameter struct {
	name string
	// written marks a value that is put into a stored row.
	written bool
}

// writes reports a parameter whose value the statement puts into a stored row.
func (st statement) writes(parameter string, columns map[string]bool) bool {
	name := foldName(parameter)
	return !st.keys[name] && !st.leaves(name, columns)
}

// leaves reports a column of the table that the statement does not change.
func (st statement) leaves(name string, columns map[string]bool) bool {
	return st.sets != nil && columns[foldName(name)] && !st.sets[foldName(name)]
}

var queryName = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s+:(\w+)`)

// foldName compares SQL names with the Go names sqlc makes of them.
func foldName(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, "_", ""))
}

// statements reads the queries sqlc generates methods for, by method name.
func statements(files []invariants.TreeFile) (map[string]statement, error) {
	out := map[string]statement{}
	rewrites := 0
	for _, file := range files {
		src := file.Text()
		heads := queryName.FindAllStringSubmatchIndex(src, -1)
		for i, head := range heads {
			end := len(src)
			if i+1 < len(heads) {
				end = heads[i+1][0]
			}
			parsed := parse(src[head[1]:end])
			if len(parsed) != 1 {
				return nil, fmt.Errorf("query %s holds %d statements", src[head[2]:head[3]], len(parsed))
			}
			if parsed[0].table != "" {
				rewrites++
			}
			out[src[head[2]:head[3]]] = parsed[0]
		}
	}
	if rewrites == 0 {
		return nil, fmt.Errorf("no query changes a stored row")
	}
	return out, nil
}

// parse reads every statement of a text. Triggers are declarations.
func parse(sql string) []statement {
	var out []statement
	ts := lex(sql)
	for len(ts) > 0 {
		end := ts.end()
		if one := ts[:end]; len(one) > 0 {
			out = append(out, parseOne(one))
		}
		ts = ts[min(end+1, len(ts)):]
	}
	return out
}

// end is the index of the semicolon that ends the first statement.
func (ts tokens) end() int {
	trigger := len(ts) > 2 && ts[0].isWord("create") && (ts[1].isWord("trigger") || ts[2].isWord("trigger"))
	for i, t := range ts {
		if t.is(";") && (!trigger || i > 0 && ts[i-1].isWord("end")) {
			return i
		}
	}
	return len(ts)
}

func parseOne(ts tokens) statement {
	named := map[string]bool{}
	start := 0
	if ts[0].isWord("with") {
		start = ts.next(0, "select", "insert", "update", "delete", "replace", "values")
		for _, t := range ts[:start] {
			if t.isName() {
				named[t.text] = true
			}
		}
	}
	if start == len(ts) || ts[start].kind == tokenHole {
		return statement{unread: true}
	}
	switch body := ts[start:]; {
	case body[0].isWord("update"):
		return parseUpdate(ts, body)
	case body[0].isWord("insert", "replace"):
		return parseInsert(ts, body)
	case body[0].isWord("select"):
		return statement{reads: tablesRead(ts, named), columns: handedOut(body[1:]), parameters: bound(ts, nil)}
	default:
		return statement{parameters: bound(ts, nil)}
	}
}

func parseUpdate(all, ts tokens) statement {
	at := 1
	if at < len(ts) && ts[at].isWord("or") {
		at += 2
	}
	table, _ := ts.name(at)
	set := ts.next(at, "set")
	end := ts.next(set, "from", "where", "returning")
	where := ts.next(end, "where")
	return rewrite(all, table, nil, ts[min(set+1, len(ts)):end], ts[min(where, len(ts)):ts.next(where, "returning")], ts[ts.next(end, "returning"):], nil)
}

func parseInsert(all, ts tokens) statement {
	replaces := ts[0].isWord("replace") || len(ts) > 2 && ts[1].isWord("or") && ts[2].isWord("replace")
	into := ts.next(0, "into")
	table, at := ts.name(into + 1)
	var columns []string
	if at < len(ts) && ts[at].is("(") {
		for _, column := range ts[at+1 : ts.closing(at)].split(",") {
			name, _ := column.name(0)
			columns = append(columns, name)
		}
	}
	conflict := len(ts)
	for i := ts.next(at, "on"); i+1 < len(ts); i = ts.next(i+1, "on") {
		if ts[i+1].isWord("conflict") {
			conflict = i
			break
		}
	}
	returning := ts[ts.next(at, "returning"):]
	if replaces {
		st := statement{table: table, keys: map[string]bool{}, parameters: bound(all, nil), returning: len(returning) > 0, unread: all.hasHole()}
		for i := range st.parameters {
			st.parameters[i].written = true
		}
		return st
	}
	update := ts.next(conflict, "set")
	if update == len(ts) {
		return statement{parameters: bound(all, nil)}
	}
	var key tokens
	if conflict+2 < len(ts) && ts[conflict+2].is("(") {
		key = ts[conflict+3 : ts.closing(conflict+2)]
	}
	where := ts.next(update, "where")
	return rewrite(all, table, key, ts[update+1:ts.next(update, "where", "returning")], ts[where:ts.next(where, "returning")], returning,
		insertedColumns(columns, ts[at:conflict]))
}

// insertedColumns names the column each parameter of a VALUES list goes into,
// by the parameter's place in the list.
func insertedColumns(columns []string, ts tokens) []string {
	values := ts.next(0, "values")
	var out []string
	for at := values + 1; at < len(ts) && ts[at].is("("); at = ts.closing(at) + 2 {
		for i, value := range ts[at+1 : ts.closing(at)].split(",") {
			for _, t := range value {
				if t.kind != tokenParameter {
					continue
				}
				if i < len(columns) {
					out = append(out, columns[i])
				} else {
					out = append(out, "")
				}
			}
		}
	}
	return out
}

func rewrite(all tokens, table string, key, set, where, returning tokens, inserted []string) statement {
	st := statement{table: table, keys: map[string]bool{}, sets: map[string]bool{}, returning: len(returning) > 0, unread: all.hasHole()}
	for _, assignment := range set.split(",") {
		target, _, _ := assignment.cut("=")
		for _, t := range target {
			if t.isName() {
				st.sets[foldName(t.text)] = true
			}
		}
	}
	if len(returning) > 0 {
		st.columns = handedOut(returning[1:])
	}
	st.guarded = guards(where, table, st.sets)
	for _, t := range key {
		if t.isName() {
			st.keys[foldName(t.text)] = true
		}
	}
	for i := range where {
		if name := where.parameterName(i); name != "" {
			st.keys[name] = true
		}
	}
	for i := range set {
		delete(st.keys, set.parameterName(i))
	}
	st.parameters = bound(all, func(i int) bool {
		return within(all, set, i)
	})
	next := 0
	for i := range st.parameters {
		if st.parameters[i].written || next == len(inserted) {
			continue
		}
		column := foldName(inserted[next])
		st.parameters[i].written = column == "" || st.sets[column]
		next++
	}
	return st
}

// within reports whether index i of all lies in its subslice part.
func within(all, part tokens, i int) bool {
	from := offset(all, part)
	return from <= i && i < from+len(part)
}

// offset is where part begins in all, of which it is a subslice.
func offset(all, part tokens) int { return cap(all) - cap(part) }

func (ts tokens) cut(symbol string) (before, after tokens, found bool) {
	parts := ts.split(symbol)
	if len(parts) == 1 {
		return ts, nil, false
	}
	return parts[0], ts[len(parts[0])+1:], true
}

// bound lists the parameters in the order their values are passed.
func bound(ts tokens, written func(int) bool) []parameter {
	var out []parameter
	for i, t := range ts {
		if t.kind == tokenParameter {
			out = append(out, parameter{name: t.text, written: written != nil && written(i)})
		}
	}
	return out
}

func (t lexeme) compares() bool {
	return t.kind == tokenSymbol && slices.Contains([]string{"=", "==", "<>", "!=", "<=", ">=", "<", ">"}, t.text) ||
		t.isWord("is", "in", "not", "between", "like")
}

// parameterName is the folded name of the parameter at i: its own, or that of
// the column it is compared with or assigned to.
func (ts tokens) parameterName(i int) string {
	if ts[i].kind != tokenParameter {
		return ""
	}
	if name := ts[i].text; name != "" && (name[0] < '0' || name[0] > '9') {
		return foldName(name)
	}
	if i >= 2 && ts[i-1].compares() && ts[i-2].isName() {
		return foldName(ts[i-2].text)
	}
	return ""
}

// guards reports a condition on a column that the rewrite sets. A subquery
// over another table compares that table's columns.
func guards(where tokens, table string, sets map[string]bool) bool {
	for i := 0; i < len(where); i++ {
		if where[i].is("(") && i+1 < len(where) && where[i+1].isWord("select") {
			group := where[i+1 : where.closing(i)]
			if read := tablesRead(group, nil); len(read) != 1 || read[0] != table {
				i = where.closing(i)
				continue
			}
		}
		if where[i].isName() && sets[foldName(where[i].text)] && where.compared(i) {
			return true
		}
	}
	return false
}

// compared reports a comparison beside the name at i or beside the function
// call that holds it.
func (ts tokens) compared(i int) bool {
	first, last := i, i
	for {
		for first >= 2 && ts[first-1].is(".") {
			first -= 2
		}
		if last+1 < len(ts) && ts[last+1].compares() || first > 0 && ts[first-1].compares() {
			return true
		}
		open := ts.opening(first)
		if open < 1 || !ts[open-1].isName() || ts[open-1].isWord("and", "or", "where", "not", "in") {
			return false
		}
		first, last = open-1, ts.closing(open)
	}
}

// opening is the index of the parenthesis around i, or -1.
func (ts tokens) opening(i int) int {
	depth := 0
	for i--; i >= 0; i-- {
		if ts[i].is(")") {
			depth++
		} else if ts[i].is("(") {
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

// tablesRead lists the tables of every FROM and JOIN but the statement's own
// named subqueries. A table known only at run time is the empty name.
func tablesRead(ts tokens, named map[string]bool) []string {
	var out []string
	add := func(at int) int {
		if at < len(ts) && ts[at].is("(") {
			return ts.closing(at) + 1
		}
		name, after := ts.name(at)
		if after < len(ts) && ts[after].is("(") {
			return ts.closing(after) + 1 // A table function.
		}
		if !named[name] && !slices.Contains(out, name) {
			out = append(out, name)
		}
		return after
	}
	for i := range ts {
		if ts[i].isWord("join") {
			add(i + 1)
		}
		if !ts[i].isWord("from") || i > 0 && ts[i-1].isWord("distinct") {
			continue
		}
		at := add(i + 1)
		for at < len(ts) {
			if ts[at].isWord("as") {
				at++
			} else if ts[at].is(",") {
				at = add(at + 1)
			} else if ts[at].isName() && !ts[at].isWord("where", "join", "left", "inner", "cross", "order", "group", "limit", "on", "indexed", "not", "union", "except", "intersect", "having", "natural", "window") {
				at++
			} else {
				break
			}
		}
	}
	return out
}

// handedOut lists the plain columns of a result list by position.
func handedOut(ts tokens) []string {
	var out []string
	for _, item := range ts[:ts.next(0, "from")].split(",") {
		if len(item) > 0 && item[0].isWord("distinct", "all") {
			item = item[1:]
		}
		if as := item.next(0, "as"); as < len(item) {
			item = item[:as]
		}
		name, after := item.name(0)
		if after != len(item) {
			name = ""
		}
		out = append(out, name)
	}
	return out
}

// createdTables adds the folded column names of the tables a text declares.
func createdTables(sql string, out map[string]map[string]bool) {
	ts := lex(sql)
	for len(ts) > 0 {
		end := ts.end()
		if one := ts[:end]; len(one) > 3 && one[0].isWord("create") {
			at := one.next(0, "table")
			if at+1 < len(one) && one[at+1].isWord("if") {
				at += 3
			}
			if name, after := one.name(at + 1); at < len(one) && name != "" && after < len(one) && one[after].is("(") {
				columns := map[string]bool{}
				for _, column := range one[after+1 : one.closing(after)].split(",") {
					if len(column) > 0 && column[0].isName() && !column[0].isWord("primary", "unique", "check", "foreign", "constraint") {
						columns[foldName(column[0].text)] = true
					}
				}
				out[name] = columns
			}
		}
		ts = ts[min(end+1, len(ts)):]
	}
}
