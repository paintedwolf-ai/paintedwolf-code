package promptcache

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func assertClassificationValid(t *testing.T, registry, name string, c SourceClassification) {
	t.Helper()
	if c.Tier == "" || c.Lifetime == "" || c.ActivationFixture == "" || c.ExercisedBy == "" {
		t.Fatalf("%s member %q has incomplete classification: %+v", registry, name, c)
	}
}

func TestDynamicRegistryDiscoveryAndEmissionCoverage(t *testing.T) {
	t.Run("actual assembly emissions require declared classification, placement, and observed value change", func(t *testing.T) {
		baseMsgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: "core standing v1"},
			{ID: "agents_md", Role: api.MessageRoleSystem, Content: "root agents v1", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h1", Role: api.MessageRoleUser, Content: "history row", Ord: 1, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{ID: "command_jobs_inject", Role: api.MessageRoleSystem, Content: "jobs v1"},
			{ID: "turn_state_inject", Role: api.MessageRoleSystem, Content: "turn v1"},
		}
		mutatedMsgs := append([]api.Message(nil), baseMsgs...)
		mutatedMsgs[0].Content = "core standing v2"
		mutatedMsgs[3].Content = "jobs v2"
		mutatedMsgs[4].Content = "turn v2"

		baseProv := modelcall.BuildPromptProvenance(baseMsgs, nil, "s1", "coord", "rev1")
		mutProv := modelcall.BuildPromptProvenance(mutatedMsgs, nil, "s1", "coord", "rev2")
		exercised := map[string]bool{
			"standing:system_prompt":   true,
			"tail:command_jobs_inject": true,
			"tail:turn_state_inject":   true,
		}
		testutil.FailErr(t, "verify emitted assembly sources", VerifyEmittedAssemblySources(baseProv, mutProv, exercised))

		// Negative 1: undeclared emission must fail by name.
		undeclaredMsgs := append(append([]api.Message(nil), mutatedMsgs...), api.Message{
			ID:      "sneaky_unclassified_tail",
			Role:    api.MessageRoleSystem,
			Content: "unclassified dynamic block",
		})
		undeclaredProv := modelcall.BuildPromptProvenance(undeclaredMsgs, nil, "s1", "coord", "rev3")
		err := VerifyEmittedAssemblySources(baseProv, undeclaredProv, exercised)
		if err == nil || !strings.Contains(err.Error(), "tail:sneaky_unclassified_tail") {
			t.Fatalf("undeclared emission must fail by name, got: %v", err)
		}

		// Negative 2: disabled fixture (no observed value change) must fail by name.
		disabledExercised := map[string]bool{"standing:agents_md": true}
		err = VerifyEmittedAssemblySources(baseProv, mutProv, disabledExercised)
		if err == nil || !strings.Contains(err.Error(), "standing:agents_md") {
			t.Fatalf("disabled activation fixture must fail by name, got: %v", err)
		}
	})

	t.Run("cutoff transition outcomes validate against manifest and fail undeclared reasons by name", func(t *testing.T) {
		for reason, cls := range cutoffReasonClassifications {
			assertClassificationValid(t, "cutoffTransitionReasons", reason, cls)
			testutil.FailErr(t, "verify "+reason, VerifyCutoffTransitionReason(reason))
		}
		err := VerifyCutoffTransitionReason("unclassified_cutoff_reason")
		if err == nil || !strings.Contains(err.Error(), "unclassified_cutoff_reason") {
			t.Fatalf("undeclared cutoff transition reason must fail by name, got: %v", err)
		}
	})

	t.Run("surfaceFacts", func(t *testing.T) {
		factMap := surface.SurfaceFacts{}.AsMap()
		facts := make([]string, 0, len(factMap))
		for fact := range factMap {
			facts = append(facts, fact)
		}
		slices.Sort(facts)
		if len(facts) == 0 {
			t.Fatal("discovered zero surface facts")
		}
		seen := make(map[string]bool, len(facts))
		for _, fact := range facts {
			if !surface.IsKnownFact(fact) {
				t.Errorf("surface fact %q from SurfaceFacts.AsMap is not registered in IsKnownFact", fact)
			}
			seen[fact] = true
			c, ok := surfaceFactClassifications[fact]
			if !ok {
				t.Errorf("unclassified surface fact %q", fact)
				continue
			}
			assertClassificationValid(t, "surface.SurfaceFacts", fact, c)
		}
		for fact := range surfaceFactClassifications {
			if !seen[fact] {
				t.Errorf("stale surface fact classification %q no longer exists", fact)
			}
		}
	})

	t.Run("oarFactCatalogueAndOccurrenceFacts", func(t *testing.T) {
		guards := oar.FactCatalogue()
		if len(guards) == 0 {
			t.Fatal("discovered zero OAR catalogue facts")
		}
		guardPublished := make(map[string]bool, len(guards))
		for _, info := range guards {
			if info.PublishedName != "" {
				guardPublished[info.PublishedName] = true
			}
			guardPublished[info.Name] = true
			c, err := ClassifyOARFact(info, false)
			testutil.FailErr(t, "classify OAR catalogue fact "+info.Name, err)
			assertClassificationValid(t, "oar.FactCatalogue", info.Name, c)
		}

		fnPublished := make(map[string]bool)
		for _, fn := range oar.ObservationFunctionCatalogue() {
			if fn.PublishedName != "" {
				fnPublished[fn.PublishedName] = true
			}
			fnPublished[fn.Name] = true
		}

		occurrences := discoverOAROccurrenceFacts(t, guardPublished, fnPublished)
		if len(occurrences) == 0 {
			t.Fatal("discovered zero OAR occurrence facts")
		}
		for _, info := range occurrences {
			if !oar.DeclaresCopyFact(info.PublishedName) {
				t.Errorf("OAR occurrence fact %q is not declared in DeclaresCopyFact", info.PublishedName)
			}
			c, err := ClassifyOARFact(info, true)
			testutil.FailErr(t, "classify OAR occurrence fact "+info.Name, err)
			assertClassificationValid(t, "oar.occurrence_facts", info.Name, c)
		}
	})

	t.Run("sessionProducerKinds", func(t *testing.T) {
		kinds := discoverSessionProducerKinds(t)
		if len(kinds) == 0 {
			t.Fatal("discovered zero SessionProducerKind members")
		}
		seen := make(map[modelcall.SessionProducerKind]bool, len(kinds))
		for _, kind := range kinds {
			if _, ok := modelcall.LookupSessionProducer(kind); !ok {
				t.Errorf("SessionProducerKind %q is not registered in LookupSessionProducer", kind)
			}
			seen[kind] = true
			c, ok := sessionProducerClassifications[kind]
			if !ok {
				t.Errorf("unclassified SessionProducerKind %q", kind)
				continue
			}
			assertClassificationValid(t, "modelcall.SessionProducerKind", string(kind), c)
		}
		for kind := range sessionProducerClassifications {
			if !seen[kind] {
				t.Errorf("stale SessionProducerKind classification %q no longer exists", kind)
			}
		}
	})
}

func discoverOAROccurrenceFacts(t *testing.T, guardPublished, fnPublished map[string]bool) []oar.FactInfo {
	t.Helper()
	path := filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "anchors", "oar-profile.yaml")
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read oar-profile.yaml", err)
	var doc struct {
		HostFacts []struct {
			Name string `yaml:"name"`
			Type string `yaml:"type"`
		} `yaml:"host_facts"`
	}
	testutil.FailErr(t, "unmarshal oar-profile.yaml", yaml.Unmarshal(raw, &doc))
	var out []oar.FactInfo
	for _, entry := range doc.HostFacts {
		name := strings.TrimSpace(entry.Name)
		if name == "" || guardPublished[name] || fnPublished[name] {
			continue
		}
		out = append(out, oar.FactInfo{
			Name:          oar.BareFactName(name),
			Type:          strings.TrimSpace(entry.Type),
			Class:         oar.FactClassStructural,
			Tier:          oar.FactTierHost,
			PublishedName: name,
		})
	}
	return out
}

func discoverSessionProducerKinds(t *testing.T) []modelcall.SessionProducerKind {
	t.Helper()
	path := filepath.Join(configlayout.FindModuleRoot(), "internal", "llm", "modelcall", "producer_kind.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	testutil.FailErr(t, "parse producer_kind.go", err)
	var out []modelcall.SessionProducerKind
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			ident, ok := vs.Type.(*ast.Ident)
			if !ok || ident.Name != "SessionProducerKind" {
				continue
			}
			for _, val := range vs.Values {
				lit, ok := val.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				unquoted, err := strconv.Unquote(lit.Value)
				testutil.FailErr(t, "unquote SessionProducerKind", err)
				out = append(out, modelcall.SessionProducerKind(unquoted))
			}
		}
	}
	return out
}
