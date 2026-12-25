package sqlschema

import (
	"path"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const queriesDir = "lycaon/internal/db/queries"

var (
	sqlQueryNameRe   = regexp.MustCompile(`(?m)^--\s*name:\s*(\S+)`)
	sqlJSONExtractRe = regexp.MustCompile(`(?i)\bjson_extract\s*\(\s*([^,\s)]+(?:\s*\(\s*[^,)]+\s*,\s*[^)]*\))?)`)
	sqlNullIfRe      = regexp.MustCompile(`(?i)^nullif\s*\(\s*([^,\s)]+)`)
)

// Every json_extract on a stored column in internal/db/queries/*.sql must be
// guarded by json_valid on that same column so one malformed row never breaks
// a query for other rows.
func sqlQueriesGuardJSONExtractWithJSONValid(r *invariants.Run) {
	checked := 0
	for _, tf := range r.Tree(queriesDir, ".sql") {
		rel := path.Join(queriesDir, tf.Rel)
		text := r.Text(rel)
		base := path.Base(tf.Rel)
		for _, q := range splitNamedSQLQueries(text) {
			stripped := stripSQLComments(q.body)
			matches := sqlJSONExtractRe.FindAllStringSubmatch(stripped, -1)
			if len(matches) == 0 {
				continue
			}
			lowerBody := strings.ToLower(stripped)
			key := base + ":" + q.name
			for _, m := range matches {
				arg := strings.TrimSpace(m[1])
				if nm := sqlNullIfRe.FindStringSubmatch(arg); len(nm) == 2 {
					arg = strings.TrimSpace(nm[1])
				}
				// Skip subqueries and json_each virtual table values (value, c.value, k.value).
				lowerArg := strings.ToLower(arg)
				if strings.HasPrefix(arg, "(") || lowerArg == "value" || strings.HasSuffix(lowerArg, ".value") {
					continue
				}
				checked++
				guard := "json_valid(" + strings.ToLower(arg) + ")"
				if !strings.Contains(lowerBody, guard) && !r.Exempt(key) {
					r.Report("%s (%s): json_extract(%s, ...) is not guarded by %s", tf.Rel, q.name, arg, guard)
				}
			}
		}
	}
	r.Expect(checked, "json_extract calls on stored SQL columns")
}

type namedSQLQuery struct {
	name string
	body string
}

func splitNamedSQLQueries(text string) []namedSQLQuery {
	locs := sqlQueryNameRe.FindAllStringSubmatchIndex(text, -1)
	out := make([]namedSQLQuery, 0, len(locs))
	for i, loc := range locs {
		name := text[loc[2]:loc[3]]
		start := loc[0]
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		out = append(out, namedSQLQuery{name: name, body: text[start:end]})
	}
	return out
}

func stripSQLComments(sql string) string {
	lines := strings.Split(sql, "\n")
	for i, line := range lines {
		if idx := strings.Index(line, "--"); idx >= 0 {
			lines[i] = line[:idx]
		}
	}
	return strings.Join(lines, "\n")
}
