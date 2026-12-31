package outbox

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// mutatingQueryTables maps sqlc queries to the tables they write.
func mutatingQueryTables(files []invariants.TreeFile) (map[string][]string, error) {
	out := map[string][]string{}
	err := eachQuery(files, func(name, body string) {
		seen := map[string]bool{}
		for _, match := range sqlcMutatingRe.FindAllStringSubmatch(body, -1) {
			table := strings.ToLower(match[1])
			// "UPDATE SET" inside an upsert names no table.
			if table == "set" || seen[table] {
				continue
			}
			seen[table] = true
			out[name] = append(out[name], table)
		}
	})
	return out, err
}

// eachQuery visits every sqlc query with its name and its text without
// comments, which name tables in prose ("so an update can carry").
func eachQuery(files []invariants.TreeFile, visit func(name, body string)) error {
	found := false
	for _, file := range files {
		src := file.Text()
		heads := sqlcQueryName.FindAllStringSubmatchIndex(src, -1)
		for i, head := range heads {
			end := len(src)
			if i+1 < len(heads) {
				end = heads[i+1][0]
			}
			found = true
			visit(src[head[2]:head[3]], sqlLineComment.ReplaceAllString(src[head[1]:end], ""))
		}
	}
	if !found {
		return fmt.Errorf("no sqlc queries")
	}
	return nil
}

var (
	sqlcQueryName  = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s`)
	sqlcMutatingRe = regexp.MustCompile(`(?is)\b(?:INSERT\s+(?:OR\s+\w+\s+)?INTO|UPDATE(?:\s+OR\s+\w+)?|DELETE\s+FROM)\s+([a-zA-Z_]\w*)`)
	sqlLineComment = regexp.MustCompile(`--[^\n]*`)
)

// Trigger is one trigger of the live schema.
type Trigger struct {
	Name, Table, SQL string
}

// Triggers lists the live schema's triggers.
func Triggers(r *invariants.Run) []Trigger {
	rows, err := invariants.Schema(r.Corpus).Query(`SELECT name, tbl_name, sql FROM sqlite_schema WHERE type = 'trigger' ORDER BY name`)
	r.Must(err)
	defer func() { _ = rows.Close() }()
	var out []Trigger
	for rows.Next() {
		var t Trigger
		r.Must(rows.Scan(&t.Name, &t.Table, &t.SQL))
		out = append(out, t)
	}
	r.Must(rows.Err())
	r.Expect(len(out), "schema triggers")
	return out
}

var triggerInsertInto = regexp.MustCompile(`(?is)\bINSERT\s+(?:OR\s+\w+\s+)?INTO\s+([a-zA-Z_]\w*)`)

// TriggerInserts names the tables one trigger inserts into.
func TriggerInserts(sql string) []string {
	var out []string
	seen := map[string]bool{}
	for _, match := range triggerInsertInto.FindAllStringSubmatch(sql, -1) {
		table := strings.ToLower(match[1])
		if !seen[table] {
			seen[table] = true
			out = append(out, table)
		}
	}
	return out
}
