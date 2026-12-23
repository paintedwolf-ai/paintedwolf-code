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
	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// authoredUnit is one authored text: a template file, or one string of a YAML
// document. Fixture marks scenario inputs a policy declares for its own
// checks; a render may show them, but they are not copy.
type authoredUnit struct {
	path, text string
	fixture    bool
}

// authoredUnits reads the prompt packs and the site overlay. Released archive
// versions are fixed by their checksums and are not edited; fixtures are not
// shown to a reader.
func authoredUnits(site string) ([]authoredUnit, error) {
	config := filepath.Join(configlayout.FindModuleRoot(), "config")
	roots := []string{filepath.Join(config, "packs"), filepath.Join(config, "oar-portable-pack")}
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
				if d.Name() == "archive" || d.Name() == "fixtures" {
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
		return []authoredUnit{{path: path, text: string(raw)}}, nil
	}
	var doc any
	if yaml.Unmarshal(raw, &doc) != nil {
		return nil, nil
	}
	var units []authoredUnit
	walkStrings(doc, false, func(text string, fixture bool) {
		units = append(units, authoredUnit{path: path, text: text, fixture: fixture})
	})
	return units, nil
}

// scenarioKey holds a rule's scenario inputs (guidance.HintEntryRule.Scenarios).
const scenarioKey = "x-paintedwolf-scenarios"

func walkStrings(node any, fixture bool, visit func(string, bool)) {
	switch v := node.(type) {
	case string:
		visit(v, fixture)
	case []any:
		for _, item := range v {
			walkStrings(item, fixture, visit)
		}
	case map[string]any:
		for key, item := range v {
			walkStrings(item, fixture || key == scenarioKey, visit)
		}
	}
}

// authoredCallIssues lists authored calls that are spliced from template
// expressions, outside the call grammar, or rejected by their tool's schema.
func authoredCallIssues(units []authoredUnit, known func(string) bool, schema callSchemas) []string {
	var out []string
	for _, unit := range units {
		if unit.fixture {
			continue
		}
		for _, call := range toolvocab.CallsOf(known, unit.text) {
			text := unit.text[call.Start:call.End]
			at := relConfigPath(unit.path) + ": " + text
			if strings.Contains(call.Body, "{{") || strings.Contains(call.Body, "{%") {
				out = append(out, "spliced from template expressions: "+at)
				continue
			}
			for _, issue := range schema.issues(text) {
				out = append(out, issue+": "+at)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// callSchemas checks call text against the grammar NewToolCall emits and the
// named tool's argument schema. A tool is mentioned by its bare name; a call
// is a call and must be one the tool accepts.
type callSchemas func(tool string) (map[string]any, bool)

// stockCallSchemas reads each tool's full argument schema from the stock catalog.
func stockCallSchemas(s *Stock) callSchemas {
	return func(tool string) (map[string]any, bool) {
		meta, ok := s.Schemas.ToolMeta(tool)
		return meta.ArgsSchema, ok && meta.ArgsSchema != nil
	}
}

func (schemas callSchemas) issues(text string) []string {
	call, err := hostsyntaxtest.ParseToolCall(text)
	if err != nil {
		return []string{"outside the call grammar (" + err.Error() + ")"}
	}
	schema, ok := schemas(call.Tool)
	if !ok {
		return []string{"names a tool with no argument schema"}
	}
	return toolvocabtest.ParsedCallIssues(schema, call)
}

func relConfigPath(path string) string {
	if rel, err := filepath.Rel(configlayout.FindModuleRoot(), path); err == nil {
		return rel
	}
	return path
}

// renderedCallAudit checks each call a stock render shows: it is authored
// literally in that render's template/policy copy (outside dynamic spans) or
// comes whole from a sealed hostsyntax.Encoded span emitted at that exact
// occurrence. No global text pool or substring matching is used.
type renderedCallAudit struct {
	known   func(string) bool
	schemas callSchemas
	mu      sync.Mutex
	checked int
	issued  map[string]string
	found   map[string]bool
}

// What the audit reports about a rendered call.
const (
	callUnsourced    = "neither authored whole nor host-built"
	hostCallRejected = "host-built call is rejected"
	callUnobserved   = "output observation failed"
)

func newRenderedCallAudit(known func(string) bool, schemas callSchemas) *renderedCallAudit {
	return &renderedCallAudit{known: known, schemas: schemas, issued: map[string]string{}, found: map[string]bool{}}
}

// observe checks each call occurrence in a render against the exact emitted
// hostsyntax byte spans and dynamic output spans in out. A host-built call must
// be one its tool accepts and credits only the specific emitted byte span that
// produced it (never borrowing credit across separate occurrences in the same
// render); a declared CallShape only accepts spans the call parser classifies
// as outlines, never bypassing call validation for spans that parse as calls.
// Any call overlapping a dynamic span without a matching sealed host span is
// rejected, even if an identical call appears in a fixture, another template,
// or adjacent authored text in the same render. Missing or divergent
// observation fails closed explicitly.
func (a *renderedCallAudit) observe(name, out string, obs pongoplain.OutputObservation) {
	if !obs.Observed {
		reason := obs.ObserveErr
		if reason == "" {
			reason = "missing provenance observation"
		}
		a.record(name, "<observation>", callUnobserved+": "+reason)
		return
	}
	for _, call := range toolvocab.CallsOf(a.known, out) {
		text := out[call.Start:call.End]
		_, parseErr := hostsyntaxtest.ParseToolCall(text)
		var matchedCall, matchedShape bool
		for _, ev := range obs.Emitted {
			if ev.Start < 0 || ev.End > len(out) || call.Start < ev.Start || call.End > ev.End {
				continue
			}
			switch typed := ev.Value.(type) {
			case hostsyntax.ToolCall:
				if c := typed.Call(); c != "" && c == text && out[ev.Start:ev.End] == typed.String() {
					matchedCall = true
				}
			case hostsyntax.CallShape:
				if s := typed.String(); s != "" && s == text && out[ev.Start:ev.End] == s {
					matchedShape = true
				}
			}
		}
		switch {
		case matchedCall:
			a.record(name, text, a.issuedVerdict(text))
		case matchedShape:
			if parseErr == nil {
				a.record(name, text, a.issuedVerdict(text))
			} else {
				a.record(name, text, "")
			}
		case !spanOverlapsAny(call.Start, call.End, obs.DynamicSpans):
			// Every byte of this call came directly from literal static
			// authored template/policy copy in this render, outside all
			// dynamic interpolations.
			a.record(name, text, "")
		default:
			a.record(name, text, callUnsourced)
		}
	}
}

func spanOverlapsAny(start, end int, spans []pongoplain.ByteSpan) bool {
	for _, s := range spans {
		if start < s.End && s.Start < end {
			return true
		}
	}
	return false
}

// issuedVerdict validates a host-built call once per distinct text.
func (a *renderedCallAudit) issuedVerdict(text string) string {
	key := "issued:" + text
	a.mu.Lock()
	verdict, seen := a.issued[key]
	a.mu.Unlock()
	if seen {
		return verdict
	}
	verdict = strings.Join(a.schemas.issues(text), "; ")
	if verdict != "" {
		verdict = hostCallRejected + ": " + verdict
	}
	a.mu.Lock()
	a.issued[key] = verdict
	a.mu.Unlock()
	return verdict
}

func (a *renderedCallAudit) record(name, text, problem string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checked++
	if problem != "" {
		a.found[fmt.Sprintf("%s (%s): %s", problem, name, text)] = true
	}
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
		for _, v := range authoredCallIssues(units, s.Names.KnownName, stockCallSchemas(s)) {
			r.Report("authored call %s", v)
		}
		sum := cartesianSummary(r)
		r.Expect(sum.RenderedCallCount, "rendered calls checked")
		for _, v := range sum.HostCallViolations {
			r.Report("rendered call %s", v)
		}
	},
}
