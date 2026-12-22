package contract

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil/guidancetest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/guidancescan"
)

func TestRecoverableHintCodesRenderFullRejectBlock(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	f := guidance.NewStaticRejectFormatter(cfg)

	for code, entry := range cfg.HintCodes {
		// OAR hints are never evaluated and carry no scenarios.
		if guidancetest.CopyOnlyEmit(entry.Emit) || entry.Kind == "hint" {
			continue
		}
		if entry.Severity == "info" && !strings.HasPrefix(entry.Emit, "guard:") && !strings.HasPrefix(entry.Emit, "rule:") {
			continue
		}
		if strings.TrimSpace(entry.What) == "" && strings.TrimSpace(entry.Message) == "" {
			t.Fatalf("hint %q missing what or message", code)
		}
		// Scenarios supply the template inputs.
		if len(entry.Scenarios) == 0 {
			t.Fatalf("hint %q missing scenarios", code)
		}
		assertBlock := func(label string, vars map[string]any) {
			raw, err := f.Format(code, vars)
			if err != nil {
				t.Fatalf("hint %q (%s) Format: %v", code, label, err)
			}
			if !strings.Contains(raw, "Code: "+code) {
				t.Fatalf("hint %q (%s) reject block lacks its code:\n%s", code, label, raw)
			}
		}
		assertBlock("default", map[string]any{
			"tool":    renderToolFor(entry, "read"),
			"path":    "src/main.go",
			"profile": "coordinator", "leg_id": "leg-1", "count": 3,
		})
		for _, sc := range entry.Scenarios {
			assertBlock(sc.ID, guidance.ScenarioVars(entry, sc))
		}
	}
}

// Every code an emission site names is registered. Whether every registered
// code is emitted is judged by arch-lint against what the product reaches.
func TestEmissionSitesNameRegisteredCodes(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	lycaonRoot := filepath.Join(root, "lycaon")
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	registered := make(map[string]bool, len(cfg.HintCodes))
	for code := range cfg.HintCodes {
		registered[code] = true
	}
	scan, err := guidancescan.ScanGuidanceEmission(lycaonRoot)
	contractcheck.FailErr(t, "scan guidance emission sites in internal/", err)

	var emittedNotRegistered []string
	for code := range scan.FormatCalls {
		if !registered[code] {
			emittedNotRegistered = append(emittedNotRegistered, code)
		}
	}
	for code := range scan.HintCodeRefs {
		if !registered[code] {
			emittedNotRegistered = append(emittedNotRegistered, code)
		}
	}
	sort.Strings(emittedNotRegistered)
	if len(emittedNotRegistered) > 0 {
		t.Fatalf("emit sites reference codes missing from hint registry: %v", emittedNotRegistered)
	}
}

// The delivery adapter is a direct handoff to the reach-aware pack
// renderer. The contents of its facts are verified at the projection boundary.
func workspacePackDelivery(fn *ast.FuncDecl) bool {
	if len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	call, ok := ret.Results[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 4 {
		return false
	}
	names := func(c *ast.CallExpr, pkg, name string) bool {
		s, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := s.X.(*ast.Ident)
		return ok && id.Name == pkg && s.Sel.Name == name
	}
	facts, ok := call.Args[3].(*ast.CallExpr)
	if !ok || !names(call, "guidance", "RenderGuidanceWithReach") || !names(facts, "prompts", "WorkspacePythonFacts") || len(facts.Args) != 3 {
		return false
	}
	params := fn.Type.Params.List
	if len(params) != 3 || len(params[1].Names) != 2 || len(params[2].Names) != 1 {
		return false
	}
	expected := []string{params[1].Names[0].Name, params[1].Names[1].Name, params[2].Names[0].Name}
	for i, arg := range facts.Args {
		id, ok := arg.(*ast.Ident)
		if !ok || id.Name != expected[i] {
			return false
		}
	}
	return true
}

func TestDatabaseGuidanceProducersEmitFactsOnly(t *testing.T) {
	t.Parallel()
	path := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal", "toolhost", "command_registration.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	contractcheck.FailErr(t, "parse delivery adapter", err)
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "renderWorkspaceHelp" {
			if !workspacePackDelivery(fn) {
				t.Fatal("workspace help must forward the authorized input directly to the pack")
			}
			return
		}
	}
	t.Fatal("missing workspace delivery adapter")
}

func TestDatabaseGuidanceOriginMutations(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{"namespace,basename,writable", "basename,namespace,writable", "basename,basename,writable", "delegated(),basename,writable", "namespace,delegated(),writable", "namespace,basename,delegated()", "constant,basename,writable", `namespace,"fixture",writable`, "namespace,basename,true", "basename"} {
		src := `package fixture; func render(ctx Context,namespace,basename string,writable bool)(string,error){return guidance.RenderGuidanceWithReach(ctx,reach,ref,prompts.WorkspacePythonFacts(` + expr + `))}`
		file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", src, parser.SkipObjectResolution)
		contractcheck.FailErr(t, "parse fixture", err)
		if workspacePackDelivery(file.Decls[0].(*ast.FuncDecl)) != (expr == "namespace,basename,writable") {
			t.Errorf("wrong origin verdict for %s", expr)
		}
	}
}
