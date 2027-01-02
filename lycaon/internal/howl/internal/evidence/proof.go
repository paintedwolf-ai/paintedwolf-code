// Package evidence proves when unresolved sites cannot affect the answer.
// Unsupported SQL remains executable with conservative whole-table evidence.
package evidence

import (
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Prefix holds what path LIKE 'prefix%' has before its only %.
type Scope struct{ Path, Prefix, CallerID, CalleeID, Callee, Name, Qualified, Module string }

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
		switch schema.Fold(prefix[0]) {
		case "create":
			if schema.Fold(prefix[1]) != "table" || schema.Fold(prefix[len(prefix)-1]) != "as" {
				return Scope{}
			}
		case "insert":
			if schema.Fold(prefix[1]) != "into" {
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
				if !ok || prefix == "" || strings.Contains(prefix, "%") {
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
		case "name":
			field = &scope.Name
		case "qualified_name":
			field = &scope.Qualified
		case "module":
			field = &scope.Module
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

// NamedPaths returns the literal path names explicitly stated in a simple
// single-table SELECT via WHERE path = '...' or WHERE path IN ('a', 'b')
// (including bound string parameters). Joins, subqueries, ORs, and compounds
// return nil so their paths are treated as a walk rather than agent-named.
func NamedPaths(p *admit.Plan, bindings map[string]any) []string {
	if p == nil || len(p.Reads) != 1 {
		return nil
	}
	var table string
	for o := range p.Reads {
		if o.DB != "main" {
			return nil
		}
		table = o.Name
	}
	if table == "" {
		return nil
	}
	tokens := p.Tokens
	start, from, where, end := -1, -1, -1, len(tokens)
	depth := 0
	for i, t := range tokens {
		switch strings.ToUpper(t) {
		case "SELECT":
			if start >= 0 || depth != 0 {
				return nil
			}
			start = i
		case "FROM":
			if from >= 0 || depth != 0 {
				return nil
			}
			from = i
		case "WHERE":
			if where >= 0 || depth != 0 {
				return nil
			}
			where = i
		case "JOIN", "UNION", "INTERSECT", "EXCEPT", "WITH", "OR", "WINDOW", "RETURNING":
			return nil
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
			return nil
		}
	}
	if depth != 0 || start < 0 || from <= start || where <= from || where+1 >= end {
		return nil
	}
	if start != 0 {
		prefix := tokens[:start]
		if len(prefix) < 3 {
			return nil
		}
		switch schema.Fold(prefix[0]) {
		case "create":
			if schema.Fold(prefix[1]) != "table" || schema.Fold(prefix[len(prefix)-1]) != "as" {
				return nil
			}
		case "insert":
			if schema.Fold(prefix[1]) != "into" {
				return nil
			}
		default:
			return nil
		}
	}
	root := tokens[from+1 : where]
	for _, r := range root {
		if strings.HasPrefix(r, "'") || r == "," {
			return nil
		}
	}
	if len(root) >= 3 && admit.Identifier(root[0]) == "main" && root[1] == "." {
		root = root[2:]
	}
	if len(root) == 0 || admit.Identifier(root[0]) != table {
		return nil
	}
	alias := table
	if len(root) == 3 && strings.EqualFold(root[1], "AS") {
		root = root[1:]
	}
	if len(root) == 2 {
		alias = admit.Identifier(root[1])
	} else if len(root) != 1 {
		return nil
	}

	whereTokens := tokens[where+1 : end]
	var out []string
	seen := map[string]bool{}
	for _, clause := range splitWhereAndClauses(whereTokens) {
		for _, v := range extractNamedPathPredicate(p, bindings, alias, clause) {
			if v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

func splitWhereAndClauses(whereTokens []string) [][]string {
	var clauses [][]string
	clauseStart := 0
	depth := 0
	for i, t := range whereTokens {
		switch {
		case t == "(":
			depth++
		case t == ")":
			depth--
		case depth == 0 && strings.EqualFold(t, "AND"):
			clauses = append(clauses, whereTokens[clauseStart:i])
			clauseStart = i + 1
		}
	}
	return append(clauses, whereTokens[clauseStart:])
}

func resolvePathLiteral(p *admit.Plan, bindings map[string]any, tok string) (string, bool) {
	if len(tok) >= 2 && tok[0] == '\'' && tok[len(tok)-1] == '\'' {
		val := strings.ReplaceAll(tok[1:len(tok)-1], "''", "'")
		return val, val != ""
	}
	if tok == "?" && len(p.Params) == 1 && p.Params[0] == "" {
		val, ok := bindings["?"].(string)
		return val, ok && val != ""
	}
	if len(tok) > 0 && strings.ContainsAny(tok[:1], ":@$") {
		if !slices.Contains(p.Params, tok) {
			return "", false
		}
		val, ok := bindings[tok].(string)
		return val, ok && val != ""
	}
	return "", false
}

func extractNamedPathPredicate(p *admit.Plan, bindings map[string]any, alias string, clause []string) []string {
	for len(clause) >= 2 && clause[0] == "(" && clause[len(clause)-1] == ")" {
		d := 0
		wrapped := true
		for i := 0; i < len(clause)-1; i++ {
			if clause[i] == "(" {
				d++
			} else if clause[i] == ")" {
				d--
				if d == 0 {
					wrapped = false
					break
				}
			}
		}
		if !wrapped {
			break
		}
		clause = clause[1 : len(clause)-1]
	}
	if len(clause) >= 2 && clause[1] == "." {
		if strings.HasPrefix(clause[0], "'") || admit.Identifier(clause[0]) != alias {
			return nil
		}
		clause = clause[2:]
	}
	if len(clause) < 3 || strings.HasPrefix(clause[0], "'") || admit.Identifier(clause[0]) != "path" {
		return nil
	}
	switch {
	case (clause[1] == "=" || clause[1] == "==") && len(clause) == 3:
		if v, ok := resolvePathLiteral(p, bindings, clause[2]); ok {
			return []string{v}
		}
	case strings.EqualFold(clause[1], "IN") && len(clause) >= 5 && clause[2] == "(" && clause[len(clause)-1] == ")":
		inner := clause[3 : len(clause)-1]
		if len(inner)%2 != 1 {
			return nil
		}
		items := make([]string, 0, (len(inner)+1)/2)
		for i := 0; i < len(inner); i += 2 {
			v, ok := resolvePathLiteral(p, bindings, inner[i])
			if !ok {
				return nil
			}
			items = append(items, v)
			if i+1 < len(inner) && inner[i+1] != "," {
				return nil
			}
		}
		return items
	}
	return nil
}

// positions locates the evidence columns read here in a snapshot's rows.
type positions struct {
	siteID, siteCaller, sitePath, siteReason, siteBounded int
	candidateSite, candidateID                            int
	callSite, callCaller, callCallee, callCalleeID        int
	gapReason, gapStage, gapRelation, gapPath, gapEntity  int
	gapSites                                              int
	definitionID, definitionName                          int
	coveragePath, coverageRelation, coverageComplete      int
}

var columns = sync.OnceValue(func() positions {
	objects, err := schema.Objects()
	if err != nil {
		panic("evidence columns: " + err.Error())
	}
	at := func(table, column string) int {
		i := slices.IndexFunc(objects, func(o schema.Object) bool { return o.Name == table })
		if i < 0 || objects[i].Position(column) < 0 {
			panic("evidence columns: undeclared " + table + "." + column)
		}
		return objects[i].Position(column)
	}
	return positions{
		siteID:           at("unresolved_calls", "site_id"),
		siteCaller:       at("unresolved_calls", "caller_id"),
		sitePath:         at("unresolved_calls", "path"),
		siteReason:       at("unresolved_calls", "reason"),
		siteBounded:      at("unresolved_calls", "bounded"),
		candidateSite:    at("call_candidates", "site_id"),
		candidateID:      at("call_candidates", "candidate_id"),
		callSite:         at("calls", "site_id"),
		callCaller:       at("calls", "caller_id"),
		callCallee:       at("calls", "callee"),
		callCalleeID:     at("calls", "callee_id"),
		gapReason:        at("diagnostics", "reason"),
		gapStage:         at("diagnostics", "stage"),
		gapRelation:      at("diagnostics", "relation"),
		gapPath:          at("diagnostics", "path"),
		gapEntity:        at("diagnostics", "entity_id"),
		gapSites:         at("diagnostics", "sites"),
		definitionID:     at("definitions", "id"),
		definitionName:   at("definitions", "qualified_name"),
		coveragePath:     at("coverage", "path"),
		coverageRelation: at("coverage", "relation"),
		coverageComplete: at("coverage", "complete"),
	}
})

type gaps struct {
	sites       map[string][]any
	calls       map[string][]any
	candidates  map[string][]string
	targets     map[string]bool
	diagnostics map[string][][]any
}

func index(s relation.Snapshot, scope Scope) gaps {
	at := columns()
	g := gaps{map[string][]any{}, map[string][]any{}, map[string][]string{}, map[string]bool{}, map[string][][]any{}}
	for _, r := range s.Tables["calls"] {
		g.calls[r[at.callSite].(string)] = r
	}
	for _, r := range s.Tables["unresolved_calls"] {
		g.sites[r[at.siteID].(string)] = r
	}
	for _, r := range s.Tables["call_candidates"] {
		id := r[at.candidateSite].(string)
		g.candidates[id] = append(g.candidates[id], r[at.candidateID].(string))
	}
	for _, r := range s.Tables["diagnostics"] {
		if r[at.gapRelation] == "calls" {
			path, _ := r[at.gapPath].(string)
			g.diagnostics[path] = append(g.diagnostics[path], r)
		}
	}
	if scope.CalleeID != "" {
		g.targets[scope.CalleeID] = true
	} else if scope.Callee != "" && complete(s, "definitions") {
		for _, r := range s.Tables["definitions"] {
			if r[at.definitionName] == scope.Callee {
				g.targets[r[at.definitionID].(string)] = true
			}
		}
	}
	return g
}

func complete(s relation.Snapshot, name string) bool {
	at := columns()
	found := false
	for _, r := range s.Tables["coverage"] {
		if r[at.coverageRelation] == name {
			found = true
			if r[at.coverageComplete] != int64(1) {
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
	at := columns()
	for _, d := range g.diagnostics[path] {
		if d[at.gapReason] == "unknown_result_use" && !cols["returned"] && !cols["result_use"] {
			continue
		}
		if g.concerns(d, path, scope) {
			return d[at.gapReason].(string)
		}
	}
	return ""
}

// concerns reports whether the site of a diagnostic may belong to the answer.
// Only a site proven to lie outside the scope does not.
func (g gaps) concerns(d []any, path string, scope Scope) bool {
	at := columns()
	id, _ := d[at.gapEntity].(string)
	if call, proven := g.calls[id]; proven {
		return (scope.CallerID == "" || call[at.callCaller] == scope.CallerID) &&
			(scope.CalleeID == "" || call[at.callCalleeID] == scope.CalleeID) &&
			(scope.Callee == "" || call[at.callCallee] == scope.Callee)
	}
	site, ok := g.sites[id]
	if !ok || site[at.sitePath] != path {
		return true
	}
	if scope.CallerID != "" && site[at.siteCaller] != nil && site[at.siteCaller] != scope.CallerID {
		return false
	}
	if site[at.siteBounded] != int64(1) || len(g.targets) == 0 || len(g.candidates[id]) == 0 || len(g.candidates[id]) > graph.MaxCandidates {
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
	case "lines":
		// Streaming lines coverage is checked after execution via module.LinesPartial().
		return ""
	case "coverage", "diagnostics":
		if complete(s, "files") {
			return ""
		}
		return "incomplete inventory"
	}
	at := columns()
	found := false
	var g *gaps
	for _, r := range s.Tables["coverage"] {
		if r[at.coverageRelation] != name {
			continue
		}
		found = true
		if r[at.coverageComplete] == int64(1) {
			continue
		}
		if name != "calls" {
			return "incomplete " + name
		}
		if g == nil {
			indexed := index(s, scope)
			g = &indexed
		}
		if reason := g.relevant(r[at.coveragePath].(string), scope, cols); reason != "" {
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
// A compact projection records only how many sites there are.
func Unresolved(s relation.Snapshot, scope Scope) int64 {
	at := columns()
	g := index(s, scope)
	var n int64
	for path, rows := range g.diagnostics {
		if scope.Path != "" && path != scope.Path {
			continue
		}
		for _, d := range rows {
			if path != "" && d[at.gapStage] == "resolution" && d[at.gapEntity] == nil {
				n += d[at.gapSites].(int64)
				continue
			}
			id, _ := d[at.gapEntity].(string)
			if site, ok := g.sites[id]; ok && d[at.gapReason] == site[at.siteReason] && g.concerns(d, path, scope) {
				n++
			}
		}
	}
	return n
}

// LimitedFiles counts the files in scope left out at the resource limit.
// A snapshot loaded for a path or prefix holds only files in that scope.
func LimitedFiles(s relation.Snapshot, scope Scope) int64 {
	at := columns()
	seen := map[string]bool{}
	for _, r := range s.Tables["diagnostics"] {
		path, _ := r[at.gapPath].(string)
		if r[at.gapReason] != "resource_limit" || path == "" || scope.Path != "" && path != scope.Path {
			continue
		}
		seen[path] = true
	}
	return int64(len(seen))
}
