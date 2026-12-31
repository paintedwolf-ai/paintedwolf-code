package vocabsets

import (
	"go/ast"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

// A declaration used for dispatch may legitimately project every member
// of a group. Resolve the map value type as well as the key type.
func goTableValue(info *types.Info, lit *ast.CompositeLit, module string) string {
	if info == nil || info.TypeOf(lit) == nil {
		return ""
	}
	m, ok := info.TypeOf(lit).Underlying().(*types.Map)
	if !ok {
		return ""
	}
	switch val := types.Unalias(m.Elem()).(type) {
	case *types.Basic:
		if val.Kind() == types.String {
			return "string"
		}
	case *types.Named:
		if pkg := val.Obj().Pkg(); pkg != nil {
			return strings.TrimPrefix(pkg.Path(), module+"/") + "." + val.Obj().Name()
		}
	case *types.Signature:
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				return ""
			}
			switch fn := kv.Value.(type) {
			case *ast.FuncLit:
			case *ast.Ident:
				if _, ok := info.Uses[fn].(*types.Func); !ok {
					return ""
				}
			default:
				return ""
			}
		}
		return "function"
	}
	return ""
}

// The form registry has a command builder for exactly the tools the catalog
// gives a command form.
func checkFormRegistry(r *invariants.Run) {
	language, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		r.Fatalf("load command form catalog: %v", err)
	}
	var want, have []string
	for _, item := range language.Tools {
		if item.Disposition == toolcontract.DispositionToolAndCommandForm {
			want = append(want, item.Tool)
		}
	}
	for _, form := range toolreach.FormTools() {
		have = append(have, form.Name)
	}
	slices.Sort(want)
	slices.Sort(have)
	if len(want) == 0 || !slices.Equal(have, want) {
		r.ReportInput(snib.InputSite{File: "lycaon/internal/toolreach/form.go", Key: "=formRegistry"}, invariants.ID{Call: "check", Finding: "violation", Key: "=formRegistry"}, "command forms are registered for %q, want %q", have, want)
	}
}

// Validate even the missing-table case: a removed or empty dispatch
// cannot be mistaken for a successful search with no matching sets.
func checkCatalogTables(r *invariants.Run, sets []LiteralSet) {
	cat, err := webresearch.LoadCatalog()
	if err != nil {
		r.Fatalf("load web research providers: %v", err)
	}
	custom, shapes := map[string]bool{}, map[string]bool{}
	for _, entry := range cat.Entries() {
		switch entry.EffectiveFamily() {
		case webresearch.FamilyCustom:
			custom[entry.ID] = true
		case webresearch.FamilyPackageRegistry:
			shapes[strings.TrimSpace(entry.FamilyParams["shape"])] = true
		}
	}
	checkFormRegistry(r)
	for _, projection := range []struct{ file, binding, domain, group string }{
		{"tools/native/command/program_child_output.go", "*programRun.childOutputs", "InvocationOutputStream", "process"},
	} {
		v, ok := invariants.Vocabularies(r.Corpus).ByName(projection.domain)
		if !ok {
			r.Fatalf("missing %s vocabulary", projection.domain)
		}
		values := v.Values
		if projection.group != "" {
			values = v.Groups[projection.group]
		}
		want := slices.Sorted(maps.Keys(values))
		observed := 0
		for i := range sets {
			s := &sets[i]
			if s.File != "lycaon/internal/"+projection.file || s.Location != projection.binding {
				continue
			}
			observed++
			if len(want) == 0 || s.Shape != "slice" || !slices.Equal(s.Members, want) {
				r.ReportInput(s.site(projection.binding), invariants.ID{Call: "check", Finding: "violation", Key: s.site(projection.binding).Key}, "%s covers %q, want %q", projection.binding, s.Members, want)
				continue
			}
			s.NonSet = "full projection checked against its catalog"
		}
		if observed != 1 {
			r.ReportInput(snib.InputSite{File: "lycaon/internal/" + projection.file, Key: projection.binding}, invariants.ID{Call: "check", Finding: "violation", Key: projection.binding}, "%s: found %d projections for %s, want one", projection.file, observed, projection.binding)
		}
	}
	providerKinds, ok := invariants.Vocabularies(r.Corpus).ByName("provider-kinds")
	if !ok {
		r.Fatalf("missing provider-kinds vocabulary")
	}
	errors, ok := invariants.Vocabularies(r.Corpus).ByName("ApiErrorCode")
	if !ok {
		r.Fatalf("missing API error vocabulary")
	}
	gates, ok := invariants.Vocabularies(r.Corpus).ByName("ApprovalGate")
	if !ok || !gates.Values["incomplete_facts"] {
		r.Fatalf("missing gate for incomplete evidence")
	}
	secretSurfaces, ok := invariants.Vocabularies(r.Corpus).ByName("ApprovalSecretSurface")
	if !ok {
		r.Fatalf("missing ApprovalSecretSurface vocabulary")
	}
	// Incomplete evidence is handled before postures run any gates.
	floors := maps.Clone(gates.Values)
	delete(floors, "incomplete_facts")
	for _, spec := range []struct {
		path, binding, domain string
		values                []string
		keys                  map[string]bool
	}{
		{"llm/provider_factory.go", "=driverConstructors", "", []string{"internal/catalogruntime.Factory"}, providerKinds.Values},
		{"webresearch/registry.go", "=customBuilders", "", []string{"function"}, custom},
		{"webresearch/package_registry.go", "=packageRegistryShapes", "", []string{"function"}, shapes},
		{"capabilityrequest/capability_request.go", "=socketResolveRejectCodes", "ApiErrorCode", []string{"internal/policycode.Code", "string"}, errors.Groups["socket_resolution"]},
		{"gate/posture.go", "=gateFloor", "ApprovalGate", []string{"internal/gate.Posture"}, floors},
		{"secretmatch/ask.go", "=surfaceFacts", "", []string{"internal/secretmatch.surfaceFact"}, secretSurfaces.Values},
	} {
		found := false
		for i := range sets {
			s := &sets[i]
			if s.File != "lycaon/internal/"+spec.path || s.Location != spec.binding {
				continue
			}
			found = true
			want := slices.Sorted(maps.Keys(spec.keys))
			if s.Shape != "map" || s.Domain != spec.domain || !slices.Contains(spec.values, s.TableValue) || !slices.Equal(s.Members, want) {
				r.ReportInput(s.site(spec.binding), invariants.ID{Call: "check", Finding: "violation", Key: s.site(spec.binding).Key}, "dispatch %s (%s to %s) covers %q, want %s to %v over %q", s.Location, s.Domain, s.TableValue, s.Members, spec.domain, spec.values, want)
				continue
			}
			s.NonSet = "verified dispatch over the active catalog"
		}
		if !found {
			r.ReportInput(snib.InputSite{File: "lycaon/internal/" + spec.path, Key: spec.binding}, invariants.ID{Call: "check", Finding: "violation", Key: spec.binding}, "missing dispatch %s in %s", spec.binding, spec.path)
		}
	}
}
