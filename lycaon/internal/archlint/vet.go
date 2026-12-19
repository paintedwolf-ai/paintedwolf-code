package archlint

import (
	"fmt"
	"path/filepath"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// Vet runs per-package analyzers over the non-test packages matching
// patterns. A finding's key is its analyzer, package and message, which name
// symbols and never lines.
func Vet(dir string, patterns []string, analyzers []*analysis.Analyzer) ([]Finding, error) {
	root, err := canonicalDir(dir)
	if err != nil {
		return nil, err
	}
	initial, err := packages.Load(&packages.Config{Dir: root, Mode: packages.LoadAllSyntax}, patterns...)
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
			pos := act.Package.Fset.Position(d.Pos)
			pos.Filename = relToRoot(root, pos.Filename)
			out = append(out, Finding{
				Kind:    act.Analyzer.Name,
				Key:     act.Package.PkgPath + ": " + d.Message,
				Pos:     pos.String(),
				Message: d.Message,
			})
		}
	}
	return out, nil
}

func canonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func relToRoot(root, filename string) string {
	if rel, err := filepath.Rel(root, filename); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	if resolved, err := filepath.EvalSymlinks(filename); err == nil {
		if rel, err := filepath.Rel(root, resolved); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return filename
}
