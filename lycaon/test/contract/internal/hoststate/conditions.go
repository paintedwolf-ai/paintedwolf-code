package hoststate

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/test/contract/internal/independence"
)

// ObservedVector is one distinct evaluation of a guard: its atoms' truths, the
// decision the production evaluator took, the recipient partition, the
// include tags enclosing the guard, outermost first, as unit:line, and the
// case that first produced it.
type ObservedVector struct {
	Atoms      []independence.Truth
	Decision   bool
	Recomposes bool
	Partition  string
	Path       []string
	Case       string
	Count      int
}

// ObservedCondition is every recorded evaluation of one guard. Site is the
// template branch ID or the rule#branch the coverage report uses.
type ObservedCondition struct {
	Site    string
	Family  string
	Source  string
	Atoms   []string
	Vectors []ObservedVector
	Decide  func(map[string]bool) bool
	// Errors are the distinct evaluation errors of an OAR condition;
	// ErrorsHandled reports that the rule declares on_error for them.
	Errors        []string
	ErrorsHandled bool
}

// ObserveConditions turns on atom recording for template arms and OAR
// conditions; each partition function names a render's or occurrence's
// recipient. Call it before Install.
func (t *CoverageTracker) ObserveConditions(templatePartition func(pongoplain.ScopeLookup) string, rulePartition func(*oar.GuardContext) string) {
	t.templateRec.ObserveConditions, t.templateRec.ObserveMissingValues, t.templateRec.Partition = true, true, templatePartition
	t.ruleRec.ObserveConditions, t.ruleRec.Partition = true, rulePartition
	label := func() string {
		if id := t.currentCase.Load(); id != nil {
			return *id
		}
		return ""
	}
	t.templateRec.Label, t.ruleRec.Label = label, label
}

// MissingValues returns every {{ expr }} interpolation that evaluated to nil or
// empty string during observed renders, sorted deterministically.
func (t *CoverageTracker) MissingValues() []pongoplain.MissingValueHit {
	t.mu.Lock()
	specs := make(map[string][]pongoplain.BranchSpec, len(t.templateSpecs))
	for k, v := range t.templateSpecs {
		specs[k] = v
	}
	resolve := t.resolveRef
	t.mu.Unlock()

	t.templateRec.Mu.Lock()
	out := make([]pongoplain.MissingValueHit, 0, len(t.templateRec.MissingValues))
	for _, hit := range t.templateRec.MissingValues {
		item := *hit
		if unit, ok := attributeTemplate(item.Template, specs, resolve); ok {
			item.Template = unit
		}
		out = append(out, item)
	}
	t.templateRec.Mu.Unlock()
	slices.SortFunc(out, func(a, b pongoplain.MissingValueHit) int {
		if a.Template != b.Template {
			return strings.Compare(a.Template, b.Template)
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		if a.Col != b.Col {
			return a.Col - b.Col
		}
		return strings.Compare(a.Expr, b.Expr)
	})
	return out
}

// Fork returns a tracker sharing t's registered templates, rules and
// attribution with fresh recorders, so one render's observations can be read
// alone without registering the templates again.
func (t *CoverageTracker) Fork() *CoverageTracker {
	f := NewCoverageTracker()
	t.mu.Lock()
	f.templateSpecs, f.inlineOwners, f.ruleSpecs, f.resolveRef = t.templateSpecs, t.inlineOwners, t.ruleSpecs, t.resolveRef
	t.mu.Unlock()
	t.templateRec.Mu.Lock()
	f.templateRec.Aliases = t.templateRec.Aliases
	templatePartition, observe := t.templateRec.Partition, t.templateRec.ObserveConditions
	t.templateRec.Mu.Unlock()
	if observe {
		f.ObserveConditions(templatePartition, t.ruleRec.Partition)
	}
	return f
}

// SetCase names the case whose renders and occurrences follow, so observed
// vectors carry the state that produced them.
func (t *CoverageTracker) SetCase(id string) { t.currentCase.Store(&id) }

// Conditions returns every observed guard, template guards keyed by their
// registered unit like Report's branches.
func (t *CoverageTracker) Conditions() []ObservedCondition {
	t.mu.Lock()
	specs := make(map[string][]pongoplain.BranchSpec, len(t.templateSpecs))
	for k, v := range t.templateSpecs {
		specs[k] = v
	}
	resolve := t.resolveRef
	t.mu.Unlock()

	var out []ObservedCondition
	t.templateRec.Mu.Lock()
	byID := map[string]*ObservedCondition{}
	for _, hit := range t.templateRec.Conditions {
		unit, ok := attributeTemplate(hit.Template, specs, resolve)
		if !ok {
			continue
		}
		site := strings.Replace(hit.BranchID, hit.Template, unit, 1)
		oc := byID[site]
		if oc == nil {
			oc = &ObservedCondition{Site: site, Family: "template", Source: hit.Source, Atoms: hit.Atoms, Decide: templateDecider(hit.Source)}
			byID[site] = oc
		}
		for _, v := range hit.Vectors {
			oc.Vectors = mergeVector(oc.Vectors, ObservedVector{
				Atoms: templateTruths(v.Atoms), Decision: v.Decision, Recomposes: v.Recomposes,
				Partition: v.Partition, Path: attributePath(v.Path, specs, resolve), Case: v.Label, Count: v.Count,
			})
		}
	}
	t.templateRec.Mu.Unlock()
	for _, oc := range byID {
		out = append(out, *oc)
	}

	t.ruleRec.Mu.Lock()
	for key, hit := range t.ruleRec.Conditions {
		oc := ObservedCondition{
			Site: key, Family: "oar", Source: hit.Source, Atoms: hit.Atoms, Decide: hit.Decide,
			Errors: slices.Clone(hit.Errors), ErrorsHandled: hit.Handled,
		}
		for _, v := range hit.Vectors {
			oc.Vectors = append(oc.Vectors, ObservedVector{
				Atoms: ruleTruths(v.Atoms), Decision: v.Decision, Recomposes: v.Recomposes,
				Partition: v.Partition, Case: v.Label, Count: v.Count,
			})
		}
		out = append(out, oc)
	}
	t.ruleRec.Mu.Unlock()
	slices.SortFunc(out, func(a, b ObservedCondition) int { return strings.Compare(a.Site, b.Site) })
	return out
}

func mergeVector(vs []ObservedVector, v ObservedVector) []ObservedVector {
	for i := range vs {
		if vs[i].Decision == v.Decision && vs[i].Partition == v.Partition &&
			slices.Equal(vs[i].Atoms, v.Atoms) && slices.Equal(vs[i].Path, v.Path) {
			vs[i].Count += v.Count
			return vs
		}
	}
	return append(vs, v)
}

// attributePath names each enclosing include tag by its registered unit.
func attributePath(path []string, specs map[string][]pongoplain.BranchSpec, resolve func(string) (string, bool)) []string {
	out := make([]string, len(path))
	for i, p := range path {
		out[i] = p
		cut := strings.LastIndex(p, ":L")
		if cut < 0 {
			continue
		}
		if unit, ok := attributeTemplate(p[:cut], specs, resolve); ok {
			out[i] = unit + p[cut:]
		}
	}
	return out
}

func templateDecider(source string) func(map[string]bool) bool {
	expr, err := pongoplain.ParseExpression(source)
	if err != nil {
		return nil
	}
	return expr.Decide
}

func templateTruths(in []pongoplain.Truth) []independence.Truth {
	out := make([]independence.Truth, len(in))
	for i, v := range in {
		switch v {
		case pongoplain.True:
			out[i] = independence.True
		case pongoplain.False:
			out[i] = independence.False
		case pongoplain.Unknown:
		}
	}
	return out
}

func ruleTruths(in []oarcore.Truth) []independence.Truth {
	out := make([]independence.Truth, len(in))
	for i, v := range in {
		switch v {
		case oarcore.True:
			out[i] = independence.True
		case oarcore.False:
			out[i] = independence.False
		case oarcore.Unknown:
		}
	}
	return out
}
