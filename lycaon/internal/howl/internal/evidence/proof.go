// Package evidence proves when unresolved sites cannot affect the answer.
// Unsupported SQL remains executable with conservative whole-table evidence.
package evidence

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Prefix holds the literal before the only wildcard of path LIKE 'prefix%'.
type Scope struct{ Path, Prefix, CallerID, CalleeID, Callee string }

// Recognize requires a complete simple query, never a text fragment inside
// a view, join, subquery or compound. Bindings are trusted literal values.
func Recognize(p *admit.Plan, bindings map[string]any) Scope {
	tokens := p.Tokens
	table := "calls"
	if len(p.Reads) == 1 {
		for o := range p.Reads {
			if o.DB == "main" && (relation.PathLocal(o.Name) || relation.PrefixLocal(o.Name)) {
				table = o.Name
			}
		}
	}
	cols := p.Reads[admit.Object{DB: "main", Name: table}]
	if len(cols) == 0 {
		return Scope{}
	}
	for o := range p.Reads {
		if o.Name == "calls" && o.DB != "main" {
			return Scope{}
		}
	}

	start, from, where, end := -1, -1, -1, len(tokens)
	depth := 0
	for i, t := range tokens {
		switch strings.ToUpper(t) {
		case "SELECT":
			if start >= 0 || depth != 0 {
				return Scope{}
			}
			start = i
		case "FROM":
			if from >= 0 || depth != 0 {
				return Scope{}
			}
			from = i
		case "WHERE":
			if where >= 0 || depth != 0 {
				return Scope{}
			}
			where = i
		case "JOIN", "UNION", "INTERSECT", "EXCEPT", "WITH", "OR", "COLLATE", "WINDOW", "RETURNING":
			return Scope{}
		case "GROUP", "ORDER", "LIMIT", "HAVING", ";":
			if depth == 0 && end == len(tokens) {
				end = i
			}
		case "(":
			depth++
		case ")":
			depth--
		}
		if depth < 0 {
			return Scope{}
		}
	}
	if depth != 0 || start < 0 || from <= start || where <= from || where+1 >= end {
		return Scope{}
	}
	if start != 0 {
		prefix := tokens[:start]
		if len(prefix) < 3 {
			return Scope{}
		}
		switch admit.Fold(prefix[0]) {
		case "create":
			if admit.Fold(prefix[1]) != "table" || admit.Fold(prefix[len(prefix)-1]) != "as" {
				return Scope{}
			}
		case "insert":
			if admit.Fold(prefix[1]) != "into" {
				return Scope{}
			}
		default:
			return Scope{}
		}
	}
	root := tokens[from+1 : where]
	for _, r := range root {
		if strings.HasPrefix(r, "'") {
			return Scope{}
		}
	}
	if len(root) >= 3 && admit.Identifier(root[0]) == "main" && root[1] == "." {
		root = root[2:]
	}
	if len(root) == 0 || admit.Identifier(root[0]) != table {
		return Scope{}
	}
	alias := table
	if len(root) == 3 && strings.EqualFold(root[1], "AS") {
		root = root[1:]
	}
	if len(root) == 2 {
		alias = admit.Identifier(root[1])
	} else if len(root) != 1 {
		return Scope{}
	}
	return conditions(p, bindings, tokens[where+1:end], alias, cols)
}

// conditions reads a WHERE clause of column comparisons joined by AND,
// each column of the root read at most once. A path LIKE compares a prefix.
func conditions(p *admit.Plan, bindings map[string]any, rest []string, alias string, cols map[string]bool) Scope {
	var scope Scope
	for {
		if len(rest) >= 2 && rest[1] == "." {
			if strings.HasPrefix(rest[0], "'") || admit.Identifier(rest[0]) != alias {
				return Scope{}
			}
			rest = rest[2:]
		}
		like := len(rest) >= 3 && strings.EqualFold(rest[1], "LIKE")
		if len(rest) < 3 || (rest[1] != "=" && rest[1] != "==" && !like) {
			return Scope{}
		}
		if strings.HasPrefix(rest[0], "'") || !cols[admit.Identifier(rest[0])] {
			return Scope{}
		}
		rhs := rest[2]
		var value string
		if len(rhs) >= 2 && rhs[0] == '\'' && rhs[len(rhs)-1] == '\'' {
			value = strings.ReplaceAll(rhs[1:len(rhs)-1], "''", "'")
		} else if rhs == "?" && len(p.Params) == 1 && p.Params[0] == "" {
			value, _ = bindings["?"].(string)
		} else if len(rhs) > 0 && strings.ContainsAny(rhs[:1], ":@$") {
			found := false
			for _, param := range p.Params {
				if param == rhs {
					found = true
				}
			}
			if !found {
				return Scope{}
			}
			value, _ = bindings[rhs].(string)
		}
		if value == "" {
			return Scope{}
		}
		var field *string
		switch admit.Identifier(rest[0]) {
		case "path":
			field = &scope.Path
			if like {
				prefix, ok := strings.CutSuffix(value, "%")
				if !ok || prefix == "" || strings.ContainsAny(prefix, "%_") {
					return Scope{}
				}
				field, value = &scope.Prefix, prefix
			}
		case "caller_id":
			field = &scope.CallerID
		case "callee_id":
			field = &scope.CalleeID
		case "callee":
			field = &scope.Callee
		default:
			return Scope{}
		}
		if *field != "" || like && field != &scope.Prefix {
			return Scope{}
		}
		*field = value
		if len(rest) == 3 {
			return scope
		}
		if !strings.EqualFold(rest[3], "AND") {
			return Scope{}
		}
		rest = rest[4:]
	}
}

type gaps struct {
	sites       map[string][]any
	candidates  map[string][]string
	targets     map[string]bool
	diagnostics map[string][][]any
}

func index(s relation.Snapshot, scope Scope) gaps {
	g := gaps{map[string][]any{}, map[string][]string{}, map[string]bool{}, map[string][][]any{}}
	for _, r := range s.Tables["unresolved_calls"] {
		g.sites[r[0].(string)] = r
	}
	for _, r := range s.Tables["call_candidates"] {
		id := r[0].(string)
		g.candidates[id] = append(g.candidates[id], r[1].(string))
	}
	for _, r := range s.Tables["diagnostics"] {
		if r[2] == "calls" {
			path, _ := r[4].(string)
			g.diagnostics[path] = append(g.diagnostics[path], r)
		}
	}
	if scope.CalleeID != "" {
		g.targets[scope.CalleeID] = true
	} else if scope.Callee != "" && complete(s, "definitions") {
		for _, r := range s.Tables["definitions"] {
			if r[2] == scope.Callee {
				g.targets[r[0].(string)] = true
			}
		}
	}
	return g
}

func complete(s relation.Snapshot, name string) bool {
	found := false
	for _, r := range s.Tables["coverage"] {
		if r[1] == name {
			found = true
			if r[2] != int64(1) {
				return false
			}
		}
	}
	return found
}

func (g gaps) relevant(path string, scope Scope, cols map[string]bool) string {
	if scope.Path != "" && path != "" && scope.Path != path {
		return ""
	}
	if len(g.diagnostics[path]) == 0 {
		return "missing call evidence"
	}
	for _, d := range g.diagnostics[path] {
		if d[0] == "unknown_result_use" && !cols["returned"] && !cols["result_use"] {
			continue
		}
		if g.concerns(d, path, scope) {
			return d[0].(string)
		}
	}
	return ""
}

// concerns reports whether the site of a diagnostic may belong to the answer.
// Only a site proven to lie outside the scope does not.
func (g gaps) concerns(d []any, path string, scope Scope) bool {
	id, _ := d[7].(string)
	site := g.sites[id]
	if len(site) < 8 || site[3] != path {
		return true
	}
	if scope.CallerID != "" && site[1] != nil && site[1] != scope.CallerID {
		return false
	}
	if site[7] != int64(1) || len(g.targets) == 0 || (len(g.candidates[id]) == 0 && site[6] != "proven_empty") || len(g.candidates[id]) > 64 {
		return true
	}
	return slices.ContainsFunc(g.candidates[id], func(target string) bool { return g.targets[target] })
}

// Reason returns the first relevant gap, including an absent inventory.
// All rows have passed schema validation before this function is called.
func Reason(s relation.Snapshot, name string, cols map[string]bool, scope Scope) string {
	switch name {
	case "snapshot", "capabilities":
		return ""
	case "coverage", "diagnostics":
		if complete(s, "files") {
			return ""
		}
		return "incomplete inventory"
	}
	found := false
	var g *gaps
	for _, r := range s.Tables["coverage"] {
		if r[1] != name {
			continue
		}
		found = true
		if r[2] == int64(1) {
			continue
		}
		if name != "calls" {
			return "incomplete " + name
		}
		if g == nil {
			indexed := index(s, scope)
			g = &indexed
		}
		if reason := g.relevant(r[0].(string), scope, cols); reason != "" {
			return reason
		}
	}
	if !found {
		return "missing coverage"
	}
	return ""
}

// Unresolved counts the call sites that may belong to the answer and are absent
// from calls because no unique callee was proven. Each such site has a
// resolution diagnostic.
// A compact projection records the sites without their identities.
func Unresolved(s relation.Snapshot, scope Scope) int64 {
	g := index(s, scope)
	var n int64
	for path, rows := range g.diagnostics {
		if scope.Path != "" && path != scope.Path {
			continue
		}
		for _, d := range rows {
			if path != "" && d[1] == "resolution" && d[7] == nil {
				n++
				continue
			}
			id, _ := d[7].(string)
			if site, ok := g.sites[id]; ok && d[0] == site[6] && g.concerns(d, path, scope) {
				n++
			}
		}
	}
	return n
}

// LimitedFiles counts the files in scope left out at the resource limit.
// A snapshot loaded for a path or prefix holds only files in that scope.
func LimitedFiles(s relation.Snapshot, scope Scope) int64 {
	seen := map[string]bool{}
	for _, r := range s.Tables["diagnostics"] {
		path, _ := r[4].(string)
		if r[0] != "resource_limit" || path == "" || scope.Path != "" && path != scope.Path {
			continue
		}
		seen[path] = true
	}
	return int64(len(seen))
}
