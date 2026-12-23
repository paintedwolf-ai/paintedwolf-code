package archlint

import (
	"fmt"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// Vet runs per-package analyzers over the non-test packages matching
// patterns. A finding's key is its analyzer, package and message, which name
// symbols and never lines.
func Vet(dir string, patterns []string, analyzers []*analysis.Analyzer) ([]Finding, error) {
	root, err := OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	initial, err := packages.Load(&packages.Config{Dir: root.Path(), Mode: packages.LoadAllSyntax}, patterns...)
	if err != nil {
		return nil, err
	}
	if packages.PrintErrors(initial) > 0 {
		return nil, fmt.Errorf("packages contain errors")
	}
	graph, err := checker.Analyze(analyzers, initial, nil)
	if err != nil {
		return nil, err
	}
	var out []Finding
	for act := range graph.All() {
		if !act.IsRoot {
			continue
		}
		if act.Err != nil {
			return nil, fmt.Errorf("%s: %w", act, act.Err)
		}
		for _, d := range act.Diagnostics {

			out = append(out, Finding{
				Kind:    act.Analyzer.Name,
				Key:     act.Package.PkgPath + ": " + d.Message,
				Pos:     root.Pos(act.Package.Fset.Position(d.Pos)),
				Message: d.Message,
			})
		}
	}
	return out, nil
}
