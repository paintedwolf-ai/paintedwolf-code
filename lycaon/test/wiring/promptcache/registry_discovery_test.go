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
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
	"github.com/lycaon/lycaon/test/wiring"
)

func assertClassificationValid(t *testing.T, registry, name string, c SourceClassification) {
	t.Helper()
	if c.Tier == "" || c.Lifetime == "" || c.ActivationFixture == "" || c.ExercisedBy == "" {
		t.Fatalf("%s member %q has incomplete classification: %+v", registry, name, c)
	}
}

func captureRealCoordinatorRequest(t *testing.T, agentsMD, planStep string) (string, modelcall.CompletionRequest) {
	t.Helper()
	project := t.TempDir()
	testutil.FailErr(t, "write AGENTS.md", os.WriteFile(filepath.Join(project, "AGENTS.md"), []byte(agentsMD), 0o644))
	script := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "", Text: "acknowledged"}}}
	h := wiring.BuildForTest(t, wiring.WithRecordedScript(script))
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, project)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	_, err = h.Workflows.Manager.Ambient.EnsureSessionWorkflow(t.Context(), sess.ID)
	testutil.FailErr(t, "bind session workflow", err)
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}
	_, err = h.ToolRegistry.Run(t.Context(), "update_progress", map[string]any{
		"replace": []any{map[string]any{"label": planStep, "state": "pending"}},
	}, tc)
	testutil.FailErr(t, "seed progress", err)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "inspect policy and progress")
	testutil.FailErr(t, "prompt", err)
	for _, req := range h.Recording.AllRequests() {
		if req.Debug.SessionID == sess.ID && req.Debug.ProducerKind == modelcall.ProducerCoordinator {
			return sess.ID, req
		}
	}
	t.Fatalf("no coordinator request recorded for session %s", sess.ID)
	return "", modelcall.CompletionRequest{}
}

func TestDynamicRegistryDiscoveryAndEmissionCoverage(t *testing.T) {
	t.Run("actual assembly emissions require declared classification, placement, and observed value change", func(t *testing.T) {
		sessA, reqA := captureRealCoordinatorRequest(t, "# Policy Alpha\nFollow rule alpha.\n", "Plan alpha step")
		sessB, reqB := captureRealCoordinatorRequest(t, "# Policy Beta\nFollow rule beta.\n", "Plan beta step")

		baseProv := modelcall.BuildPromptProvenance(reqA.Messages, reqA.Tools, sessA, "coordinator", "rev1")
		mutProv := modelcall.BuildPromptProvenance(reqB.Messages, reqB.Tools, sessB, "coordinator", "rev2")
		exercised := map[string]bool{
			modelcall.StandingSystemPromptSourceID: true,
			"history:agents_md":                    true,
			"tail:" + hostmarker.TurnStateBlockID:  true,
		}
		testutil.FailErr(t, "verify real emitted assembly sources", VerifyEmittedAssemblySources(baseProv, mutProv, reqA.Messages, reqB.Messages, exercised))

		// Negative 1: undeclared named emission must fail by name.
		undeclaredMsgs := append(append([]api.Message(nil), reqB.Messages...), api.Message{
			ID:      "sneaky_unclassified_tail",
			Role:    api.MessageRoleSystem,
			Content: "unclassified dynamic block",
		})
		undeclaredProv := modelcall.BuildPromptProvenance(undeclaredMsgs, reqB.Tools, sessB, "coordinator", "rev3")
		err := VerifyEmittedAssemblySources(baseProv, undeclaredProv, reqA.Messages, undeclaredMsgs, exercised)
		if err == nil || !strings.Contains(err.Error(), "tail:sneaky_unclassified_tail") {
			t.Fatalf("undeclared named emission must fail by name, got: %v", err)
		}

		// Negative 2: undeclared ID-less block must fail rather than matching a positional fallback.
		idlessMsgs := append(append([]api.Message(nil), reqB.Messages...), api.Message{
			Role:    api.MessageRoleSystem,
			Content: "unclassified idless tail block",
		})
		idlessProv := modelcall.BuildPromptProvenance(idlessMsgs, reqB.Tools, sessB, "coordinator", "rev4")
		err = VerifyEmittedAssemblySources(baseProv, idlessProv, reqA.Messages, idlessMsgs, exercised)
		if err == nil || !strings.Contains(err.Error(), "tail:system:") {
			t.Fatalf("undeclared id-less emission must fail, got: %v", err)
		}

		// Negative 3: exercised source missing from both sides must fail by name.
		stripAgentsMD := func(in []api.Message) []api.Message {
			out := make([]api.Message, 0, len(in))
			for _, m := range in {
				if m.RequestAssembly.Role == requestframe.ProjectGuidance {
					continue
				}
				out = append(out, m)
			}
			return out
		}
		noAgentsA := stripAgentsMD(reqA.Messages)
		noAgentsB := stripAgentsMD(reqB.Messages)
		noAgentsProvA := modelcall.BuildPromptProvenance(noAgentsA, reqA.Tools, sessA, "coordinator", "rev5")
		noAgentsProvB := modelcall.BuildPromptProvenance(noAgentsB, reqB.Tools, sessB, "coordinator", "rev6")
		err = VerifyEmittedAssemblySources(noAgentsProvA, noAgentsProvB, noAgentsA, noAgentsB, exercised)
		if err == nil || !strings.Contains(err.Error(), "history:agents_md") {
			t.Fatalf("missing exercised source on both sides must fail by name, got: %v", err)
		}

		// Negative 4: disabled fixture (no observed value change) must fail by name.
		disabledExercised := map[string]bool{"history:agents_md": true}
		err = VerifyEmittedAssemblySources(baseProv, baseProv, reqA.Messages, reqA.Messages, disabledExercised)
		if err == nil || !strings.Contains(err.Error(), "history:agents_md") {
			t.Fatalf("disabled activation fixture must fail by name, got: %v", err)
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
		bindings, err := oar.HostBindings(oar.InstalledEngineDeclaration())
		testutil.FailErr(t, "assemble installed OAR bindings", err)
		var occurrences []oar.FactInfo
		for _, info := range guards {
			c, err := ClassifyOARFact(info, false)
			testutil.FailErr(t, "classify OAR catalogue fact "+info.Name, err)
			assertClassificationValid(t, "oar.FactCatalogue", info.Name, c)
			if info.Tier != oar.FactTierHost {
				continue
			}
			for _, binding := range bindings.FactBindings(info.PublishedName) {
				if binding.Capture == oar.CaptureOccurrence {
					occurrences = append(occurrences, info)
					break
				}
			}
		}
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

// discoverSessionProducerKinds reads the registeredSessionProducers registry
// across the entire internal/llm/modelcall package, resolving string constants
// and identifier references rather than parsing a single file's literal consts.
func discoverSessionProducerKinds(t *testing.T) []modelcall.SessionProducerKind {
	t.Helper()
	dir := filepath.Join(configlayout.FindModuleRoot(), "internal", "llm", "modelcall")
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read modelcall package dir", err)
	fset := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		testutil.FailErr(t, "parse "+name, err)
		if file.Name != nil && file.Name.Name == "modelcall" {
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		t.Fatalf("no modelcall package files parsed in %s", dir)
	}

	constExprs := map[string]ast.Expr{}
	var registryLit *ast.CompositeLit
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				switch gen.Tok {
				case token.CONST:
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							constExprs[name.Name] = vs.Values[i]
						}
					}
				case token.VAR:
					for i, name := range vs.Names {
						if name.Name == "registeredSessionProducers" && i < len(vs.Values) {
							if lit, ok := vs.Values[i].(*ast.CompositeLit); ok {
								registryLit = lit
							}
						}
					}
				default: // Only these two declare names with values.
				}
			}
		}
	}
	if registryLit == nil {
		t.Fatalf("registeredSessionProducers slice not found in %s", dir)
	}

	var resolveString func(expr ast.Expr, depth int) (string, bool)
	resolveString = func(expr ast.Expr, depth int) (string, bool) {
		if depth > 16 || expr == nil {
			return "", false
		}
		switch e := expr.(type) {
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				s, err := strconv.Unquote(e.Value)
				return s, err == nil
			}
		case *ast.Ident:
			return resolveString(constExprs[e.Name], depth+1)
		case *ast.ParenExpr:
			return resolveString(e.X, depth+1)
		case *ast.CallExpr:
			if len(e.Args) == 1 {
				return resolveString(e.Args[0], depth+1)
			}
		}
		return "", false
	}

	var out []modelcall.SessionProducerKind
	for _, elt := range registryLit.Elts {
		specLit, ok := elt.(*ast.CompositeLit)
		if !ok {
			t.Fatalf("unexpected non-composite element in registeredSessionProducers: %T", elt)
		}
		var kindExpr ast.Expr
		for _, field := range specLit.Elts {
			kv, ok := field.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Kind" {
				kindExpr = kv.Value
				break
			}
		}
		val, ok := resolveString(kindExpr, 0)
		if !ok || val == "" {
			t.Fatalf("could not resolve registeredSessionProducers Kind expression: %#v", kindExpr)
		}
		out = append(out, modelcall.SessionProducerKind(val))
	}
	return out
}
