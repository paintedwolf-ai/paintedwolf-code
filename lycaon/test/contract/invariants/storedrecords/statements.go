package storedrecords

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// statement is what one sqlc query does to its table.
type statement struct {
	table string
	// reads marks a SELECT, rewrites a query that changes rows it did not create.
	reads, rewrites bool
	// guarded marks a rewrite whose condition compares a column it sets, so that
	// a row another transaction changed first is left alone.
	guarded bool
	// keys are the parameters that only find the row, by folded name.
	keys map[string]bool
}

var (
	queryName    = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s`)
	lineComment  = regexp.MustCompile(`--[^\n]*`)
	selectFrom   = regexp.MustCompile(`(?is)\bSELECT\b.*?\bFROM\s+([a-z_]\w*)`)
	updateSet    = regexp.MustCompile(`(?is)^\s*(?:WITH\b.*?\)\s*)?UPDATE\s+([a-z_]\w*)\s+(?:AS\s+\w+\s+)?SET\b(.*?)(?:\bWHERE\b(.*))?$`)
	upsertSet    = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+([a-z_]\w*).*?\bON\s+CONFLICT\s*(?:\(([^)]*)\))?.*?\bDO\s+UPDATE\s+SET\b(.*?)(?:\bWHERE\b(.*?))?(?:\bRETURNING\b.*)?$`)
	replaceInto  = regexp.MustCompile(`(?is)\b(?:REPLACE\s+INTO|INSERT\s+OR\s+REPLACE\s+INTO)\s+([a-z_]\w*)`)
	setColumn    = regexp.MustCompile(`(?i)(?:^|,)\s*([a-z_]\w*)\s*=`)
	comparedTo   = regexp.MustCompile(`(?i)\b(?:\w+\.)?([a-z_]\w*)\s*(?:=|<>|!=|<=|>=|<|>|\bIS\b|\bIN\b|\bNOT\s+IN\b)`)
	namedArg     = regexp.MustCompile(`(?i)sqlc\.n?arg\((\w+)\)|@(\w+)`)
	comparedMark = regexp.MustCompile(`(?i)\b(?:\w+\.)?([a-z_]\w*)\s*(?:=|<>|!=|<=|>=|<|>|\bIS\b)\s*\?`)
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
			if st.rewrites {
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
		return statement{table: strings.ToLower(m[1]), rewrites: true, keys: map[string]bool{}}
	}
	if m := selectFrom.FindStringSubmatch(sql); m != nil && !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sql)), "INSERT") {
		return statement{table: strings.ToLower(m[1]), reads: true}
	}
	return statement{}
}

func rewrite(table, set, where, conflict string) statement {
	st := statement{table: strings.ToLower(table), rewrites: true, keys: map[string]bool{}}
	written := map[string]bool{}
	for _, m := range setColumn.FindAllStringSubmatch(set, -1) {
		written[foldName(m[1])] = true
	}
	for _, m := range comparedTo.FindAllStringSubmatch(where, -1) {
		if written[foldName(m[1])] {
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
