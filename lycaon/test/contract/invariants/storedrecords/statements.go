package storedrecords

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// statement is what one sqlc query does to its table.
type statement struct {
	// table is the one a rewrite changes in rows it did not create.
	table string
	// reads are the tables a SELECT takes its result from.
	reads []string
	// guarded marks a rewrite whose condition compares a column it sets, so that
	// a row another transaction changed first is left alone.
	guarded bool
	// sets are the columns a rewrite changes, by folded name; nil is all.
	sets map[string]bool
	// keys are the parameters that only find the row, by folded name.
	keys map[string]bool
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

var (
	queryName    = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s`)
	lineComment  = regexp.MustCompile(`--[^\n]*`)
	selectFrom   = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+([a-z_]\w*)`)
	updateSet    = regexp.MustCompile(`(?is)^\s*(?:WITH\b.*?\)\s*)?UPDATE\s+([a-z_]\w*)\s+(?:AS\s+\w+\s+)?SET\b(.*?)(?:\bWHERE\b(.*))?$`)
	upsertSet    = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+([a-z_]\w*).*?\bON\s+CONFLICT\s*(?:\(([^)]*)\))?.*?\bDO\s+UPDATE\s+SET\b(.*?)(?:\bWHERE\b(.*?))?(?:\bRETURNING\b.*)?$`)
	replaceInto  = regexp.MustCompile(`(?is)\b(?:REPLACE\s+INTO|INSERT\s+OR\s+REPLACE\s+INTO)\s+([a-z_]\w*)`)
	setColumn    = regexp.MustCompile(`(?i)(?:^|,)\s*([a-z_]\w*)\s*=`)
	comparedTo   = regexp.MustCompile(`(?i)\b(?:\w+\.)?([a-z_]\w*)\s*(?:=|<>|!=|<=|>=|<|>|\bIS\b|\bIN\b|\bNOT\s+IN\b)`)
	namedArg     = regexp.MustCompile(`(?i)sqlc\.n?arg\((\w+)\)|@(\w+)`)
	comparedMark = regexp.MustCompile(`(?i)\b(?:\w+\.)?([a-z_]\w*)\s*(?:=|<>|!=|<=|>=|<|>|\bIS\b)\s*\?`)
	createTable  = regexp.MustCompile(`(?is)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z_]\w*)\s*\((.*?)\n\)`)
	columnName   = regexp.MustCompile(`(?m)^\s*([a-z_]\w*)\s+[A-Z]`)
	word         = regexp.MustCompile(`[a-zA-Z_]\w*`)
)

// foldName compares SQL names with the Go names sqlc makes of them.
func foldName(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, "_", ""))
}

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
			body := strings.TrimRight(strings.TrimSpace(lineComment.ReplaceAllString(src[head[1]:end], "")), ";")
			// The rest of the name line is the result kind.
			if _, rest, ok := strings.Cut(body, "\n"); ok && strings.HasPrefix(body, ":") {
				body = rest
			}
			st := parseStatement(body)
			if st.table != "" {
				rewrites++
			}
			out[src[head[2]:head[3]]] = st
		}
	}
	if rewrites == 0 {
		return nil, fmt.Errorf("no query changes a stored row")
	}
	return out, nil
}

func parseStatement(sql string) statement {
	if m := updateSet.FindStringSubmatch(sql); m != nil {
		return rewrite(m[1], m[2], m[3], "")
	}
	if m := upsertSet.FindStringSubmatch(sql); m != nil {
		return rewrite(m[1], m[3], m[4], m[2])
	}
	if m := replaceInto.FindStringSubmatch(sql); m != nil {
		return statement{table: strings.ToLower(m[1]), keys: map[string]bool{}}
	}
	var st statement
	if head := strings.ToUpper(strings.TrimSpace(sql)); strings.HasPrefix(head, "SELECT") || strings.HasPrefix(head, "WITH") {
		for _, m := range selectFrom.FindAllStringSubmatch(sql, -1) {
			st.reads = append(st.reads, strings.ToLower(m[1]))
		}
	}
	return st
}

func rewrite(table, set, where, conflict string) statement {
	st := statement{table: strings.ToLower(table), keys: map[string]bool{}}
	st.sets = map[string]bool{}
	for _, m := range setColumn.FindAllStringSubmatch(set, -1) {
		st.sets[foldName(m[1])] = true
	}
	for _, m := range comparedTo.FindAllStringSubmatch(where, -1) {
		if st.sets[foldName(m[1])] {
			st.guarded = true
		}
	}
	for _, name := range word.FindAllString(conflict, -1) {
		st.keys[foldName(name)] = true
	}
	for _, name := range parameters(where) {
		st.keys[name] = true
	}
	for _, name := range parameters(set) {
		delete(st.keys, name)
	}
	return st
}

func parameters(clause string) []string {
	var out []string
	for _, m := range namedArg.FindAllStringSubmatch(clause, -1) {
		out = append(out, foldName(m[1]+m[2]))
	}
	for _, m := range comparedMark.FindAllStringSubmatch(clause, -1) {
		out = append(out, foldName(m[1]))
	}
	return out
}

// tableColumns reads the folded column names of every table in the schema.
func tableColumns(schema string) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	for _, table := range createTable.FindAllStringSubmatch(lineComment.ReplaceAllString(schema, ""), -1) {
		columns := map[string]bool{}
		for _, column := range columnName.FindAllStringSubmatch(table[2], -1) {
			columns[foldName(column[1])] = true
		}
		out[strings.ToLower(table[1])] = columns
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the schema creates no table")
	}
	return out, nil
}
