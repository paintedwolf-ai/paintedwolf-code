package graph

import (
	"slices"
)

// demand is the dependency closure of a prepared relation set. Syntactic
// predicates stay in SQLite. The resolver alone adds supporting evidence.
type demand map[string]bool

func closure(tables []string) demand {
	active := make(demand)
	for _, table := range tables {
		active[table] = true
		switch {
		case table == "coverage" || table == "diagnostics":
			for _, rel := range semantic {
				active[rel] = true
			}
		case slices.Contains(historical, table):
			active["calls"] = true
			active["returns"] = true
		}
	}
	if active["calls"] {
		active["definitions"] = true
		active["unresolved_calls"] = true
		active["call_candidates"] = true
	}
	return active
}
func (d demand) calls() bool {
	return d["edges"] || d["refs"] || d["calls"] || d["unresolved_calls"] || d["call_candidates"] || d["arguments"]
}
func (d demand) bindings() bool {
	return d.calls() || d["parameters"] || d["returns"] || d["imports"] || d["exports"]
}

// syntax reports whether any relation needs source files parsed.
func (d demand) syntax() bool {
	return slices.ContainsFunc(syntactic, func(rel string) bool { return d[rel] })
}

func (a *analysis) emit(name string, row ...any) {
	if !a.request[name] {
		return
	}
	a.rows.add(name, row...)
}

func (d demand) jsonPointers(u *unit) bool {
	return u.file.Lang == "json" && (d["nodes"] || d["edges"])
}

// Budget the requested projection, independent of the retained CST charge.
// A calls-only query never reserves output for all nodes or all edges.
func (d demand) estimate(u *unit) int64 {
	n := int64(len(u.nodes))
	projected := int64(4096) + n*112 + int64(len(u.decls))*512
	if d["nodes"] {
		projected += n * 320
	}
	if d.jsonPointers(u) {
		projected += int64(pointerQuota(u))
	}
	if d["edges"] {
		projected += n * 560
	}
	if d.bindings() {
		provider := providers[u.file.Lang]
		for _, node := range u.nodes {
			switch {
			case provider.call(node.Kind):
				projected += 1536
			case assignment(node.Kind):
				projected += 256
			case provider.function(node.Kind) || holds(u.file.Lang, node.Kind):
				projected += 512
			}
		}
	}
	return projected
}
