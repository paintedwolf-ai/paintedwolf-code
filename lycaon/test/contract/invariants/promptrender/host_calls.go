package promptrender

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// issuedCalls holds the text of every call and call shape the host built in
// this process. Observation starts at package init so calls built before a
// sweep count.
var issuedCalls = func() *callSet {
	set := &callSet{texts: map[string]bool{}}
	hostsyntax.ObserveCalls(set.add)
	return set
}()

type callSet struct {
	mu    sync.Mutex
	texts map[string]bool
}

func (s *callSet) add(text string) {
	s.mu.Lock()
	s.texts[text] = true
	s.mu.Unlock()
}

func (s *callSet) has(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.texts[text]
}

// authoredUnit is one authored text a reader may receive: a template file, or
// one string of a YAML document.
type authoredUnit struct {
	path, text string
}

// authoredUnits reads the stock config and the site overlay. Released archive
// versions are fixed by their checksums and are not edited.
func authoredUnits(site string) ([]authoredUnit, error) {
	roots := []string{filepath.Join(configlayout.FindModuleRoot(), "config")}
	if hasSiteOverlayFiles(site) {
		roots = append(roots, site)
	}
	var units []authoredUnit
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "archive" {
					return filepath.SkipDir
				}
				return nil
			}
			found, err := readAuthored(path)
			units = append(units, found...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return units, nil
}

func readAuthored(path string) ([]authoredUnit, error) {
	ext := filepath.Ext(path)
	if ext != ".md" && ext != ".tmpl" && ext != ".yaml" && ext != ".yml" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if ext == ".md" || ext == ".tmpl" {
		return []authoredUnit{{path, string(raw)}}, nil
	}
	var doc any
	if yaml.Unmarshal(raw, &doc) != nil {
		return nil, nil
	}
	var units []authoredUnit
	walkStrings(doc, func(text string) { units = append(units, authoredUnit{path, text}) })
	return units, nil
}

func walkStrings(node any, visit func(string)) {
	switch v := node.(type) {
	case string:
		visit(v)
	case []any:
		for _, item := range v {
			walkStrings(item, visit)
		}
	case map[string]any:
		for _, item := range v {
			walkStrings(item, visit)
		}
	}
}

// splicedAuthoredCalls lists authored calls whose arguments are assembled by
// template expressions instead of coming whole from one host value.
func splicedAuthoredCalls(units []authoredUnit, known func(string) bool) []string {
	var out []string
	for _, unit := range units {
		for _, call := range toolvocab.CallsOf(known, unit.text) {
			if strings.Contains(call.Body, "{{") || strings.Contains(call.Body, "{%") {
				out = append(out, fmt.Sprintf("%s: %s", relConfigPath(unit.path), unit.text[call.Start:call.End]))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func relConfigPath(path string) string {
	if rel, err := filepath.Rel(configlayout.FindModuleRoot(), path); err == nil {
		return rel
	}
	return path
}

// renderedCallAudit checks each call a stock render shows: it is authored
// whole in a template or comes whole from a call an encoder built.
type renderedCallAudit struct {
	known    func(string) bool
	authored []string
	mu       sync.Mutex
	checked  int
	verdicts map[string]bool
	found    map[string]bool
}

func newRenderedCallAudit(units []authoredUnit, known func(string) bool) *renderedCallAudit {
	authored := make([]string, len(units))
	for i, unit := range units {
		authored[i] = unit.text
	}
	return &renderedCallAudit{known: known, authored: authored, verdicts: map[string]bool{}, found: map[string]bool{}}
}

func (a *renderedCallAudit) observe(name, out string) {
	for _, call := range toolvocab.CallsOf(a.known, out) {
		text := out[call.Start:call.End]
		if issuedCalls.has(text) {
			a.record(name, text, true)
			continue
		}
		a.record(name, text, a.isAuthored(text))
	}
}

func (a *renderedCallAudit) record(name, text string, whole bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checked++
	if !whole {
		a.found[fmt.Sprintf("%s: %s", name, text)] = true
	}
}

// isAuthored reports whether text appears whole in an authored unit.
func (a *renderedCallAudit) isAuthored(text string) bool {
	a.mu.Lock()
	verdict, seen := a.verdicts[text]
	a.mu.Unlock()
	if seen {
		return verdict
	}
	verdict = slices.ContainsFunc(a.authored, func(source string) bool { return strings.Contains(source, text) })
	a.mu.Lock()
	a.verdicts[text] = verdict
	a.mu.Unlock()
	return verdict
}

func (a *renderedCallAudit) checkedCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checked
}

func (a *renderedCallAudit) violations() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.found))
	for v := range a.found {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

var hostCallInvariant = invariants.Invariant{
	Name: "prompt-tool-calls-come-whole-from-host-values",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/hostsyntax", "NewToolCall"),
		invariants.Func("internal/toolvocab", "CallsOf"),
	},
	Check: func(r *invariants.Run) {
		s := stock(r)
		units, err := authoredUnits(s.Site)
		r.Must(err)
		r.Expect(len(units), "authored prompt units")
		for _, v := range splicedAuthoredCalls(units, s.Names.KnownName) {
			r.Report("authored call is spliced from template expressions: %s", v)
		}
		sum := cartesianSummary(r)
		r.Expect(sum.RenderedCallCount, "rendered calls checked")
		for _, v := range sum.HostCallViolations {
			r.Report("rendered call is neither authored whole nor host-built: %s", v)
		}
	},
}
