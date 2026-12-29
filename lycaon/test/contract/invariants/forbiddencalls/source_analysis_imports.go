package forbiddencalls

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Catalogs and command hosts consume parsing and binding. Any edge back,
// even through an otherwise innocent helper, prevents their composition.
// SQL integration tests can exercise the engine without production imports.
var sourceAnalysisImports = []invariants.Invariant{{
	Name:    "shared-source-analysis-is-independent-of-its-consumers",
	Claim:   "Shared parsing and binding never import a catalog, command host or tool, directly or through a helper, so each consumer can compose them.",
	Anchors: []invariants.Anchor{invariants.Package("internal/repomap"), invariants.Package("internal/sourceparse"), invariants.Package("internal/sourcegraph/graph"), invariants.Package("internal/tsparse")},
	Check:   checkAnalysisImports,
}}

func checkAnalysisImports(r *invariants.Run) {
	g := r.Go()
	groups := map[string][]*invariants.GoFile{}
	var pending []string
	via := map[string]string{}
	for _, f := range g.Files() {
		if f.IsTest {
			continue
		}
		groups[f.Dir] = append(groups[f.Dir], f)
		if f.Dir == "internal/repomap" || f.Dir == "internal/sourceparse" || f.Dir == "internal/tsparse" || strings.HasPrefix(f.Dir, "internal/sourcegraph/") {
			if _, ok := via[f.Dir]; !ok {
				via[f.Dir] = ""
				pending = append(pending, f.Dir)
			}
		}
	}
	for len(pending) > 0 {
		dir := pending[0]
		pending = pending[1:]
		for _, f := range groups[dir] {
			for _, spec := range f.Syntax().Imports {
				imported, err := strconv.Unquote(spec.Path.Value)
				r.Must(err)
				child, local := strings.CutPrefix(imported, g.Module+"/")
				if !local {
					continue
				}
				switch {
				case child == "internal/tools", child == "internal/sourceeffect", child == "internal/sourceledger",
					child == "internal/toolhost", child == "internal/sourcecatalog", strings.HasPrefix(child, "internal/sourcecatalog/"), strings.HasPrefix(child, "internal/howl/"):
					chain := dir + " -> " + child
					for parent := via[dir]; parent != ""; parent = via[parent] {
						chain = parent + " -> " + chain
					}
					r.ReportAt(spec.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + child}, "shared analysis reaches its consumer: %s", chain)
				default:
					if _, ok := via[child]; !ok {
						via[child] = dir
						pending = append(pending, child)
					}
				}
			}
		}
	}
}
