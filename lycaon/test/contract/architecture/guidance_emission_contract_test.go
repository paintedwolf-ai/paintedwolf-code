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

func databaseOrigin(e ast.Expr) string {
	if sel, ok := e.(*ast.SelectorExpr); ok {
		if id, ok := sel.X.(*ast.Ident); ok {
			return id.Name + "." + sel.Sel.Name
		}
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}
func quotedDatabaseOrigin(e ast.Expr, field string) bool {
	call, ok := e.(*ast.CallExpr)
	return ok && databaseOrigin(call.Fun) == "strconv.Quote" && len(call.Args) == 1 && databaseOrigin(call.Args[0]) == field
}

func databaseClaimOrigin(target *ast.IndexExpr, value ast.Expr) bool {
	key, ok := target.Index.(*ast.BasicLit)
	if !ok || key.Kind != token.STRING {
		return databaseOrigin(target.X) == "out" && databaseOrigin(value) == "row"
	}
	switch key.Value {
	case `"database_python"`:
		return quotedDatabaseOrigin(value, "c.Variable")
	case `"database_namespace"`:
		return databaseOrigin(value) == "c.Namespace"
	case `"database"`:
		return databaseOrigin(value) == "claim"
	case `"database_list"`, `"database_save"`, `"database_example"`, `"database_purpose"`:
		switch b := value.(type) {
		case *ast.CallExpr:
			return databaseOrigin(b.Fun) == "reader.CanReachProgram"
		case *ast.BinaryExpr:
			return b.Op.Precedence() == token.EQL.Precedence()
		default:
			return databaseOrigin(value) == "true" || databaseOrigin(value) == "anyWrite"
		}
	}
	return false
}

// Trace the text-bearing facts at the template boundary. A delegated value
// must have a known origin too: a function, package constant or computed
// expression is not a quoted operand, even if it happens to have type string.
func databaseGuidanceViolations(fn *ast.FuncDecl) []token.Pos {
	var bad []token.Pos
	check := func(e ast.Expr, allowed bool) {
		if !allowed {
			bad = append(bad, e.Pos())
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range v.Lhs {
				switch target := lhs.(type) {
				case *ast.IndexExpr:
					check(lhs, len(v.Lhs) == len(v.Rhs) && databaseClaimOrigin(target, v.Rhs[i]))
				case *ast.Ident:
					if target.Name == "text" && fn.Name.Name == "workspaceHelp" {
						call, ok := v.Rhs[0].(*ast.CallExpr)
						check(lhs, ok && databaseOrigin(call.Fun) == "req.WorkspaceHelp")
					}
				}
			}
		case *ast.KeyValueExpr:
			if id, ok := v.Key.(*ast.Ident); ok && id.Name == "Operand" {
				check(v.Value, databaseOrigin(v.Value) == "c.Operand")
			}
			if key, ok := v.Key.(*ast.BasicLit); ok && key.Kind == token.STRING {
				check(v.Value, key.Value == `"workspace_variable"` && quotedDatabaseOrigin(v.Value, "variable"))
			}
		case *ast.ReturnStmt:
			if len(v.Results) == 0 {
				break
			}
			first := v.Results[0]
			switch fn.Name.Name {
			case "DatabaseClaims":
				check(first, databaseOrigin(first) == "out")
			case "workspaceHelp":
				lit, ok := first.(*ast.BasicLit)
				check(first, databaseOrigin(first) == "text" || ok && lit.Value == `""`)
			case "renderWorkspaceHelp":
				call, ok := first.(*ast.CallExpr)
				if !ok || databaseOrigin(call.Fun) != "guidance.RenderGuidanceWithReach" || len(call.Args) != 4 {
					check(first, false)
					break
				}
				_, literal := call.Args[3].(*ast.CompositeLit)
				check(call.Args[3], literal)
			}
		}
		return true
	})
	return bad
}

func TestDatabaseGuidanceProducersEmitFactsOnly(t *testing.T) {
	t.Parallel()
	root := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal")
	for path, name := range map[string]string{
		"prompts/databases.go":             "DatabaseClaims",
		"toolhost/command_registration.go": "renderWorkspaceHelp",
		"portablepython/service.go":        "workspaceHelp",
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(root, path), nil, parser.SkipObjectResolution)
		contractcheck.FailErr(t, "parse guidance producer", err)
		found := false
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != name {
				continue
			}
			found = true
			for _, pos := range databaseGuidanceViolations(fn) {
				t.Errorf("%s supplies unverified text at %s", name, fset.Position(pos))
			}
		}
		if !found {
			t.Errorf("guidance producer %s missing from %s", name, path)
		}
	}
}

func TestDatabaseGuidanceOriginMutations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fn, body string
		allowed  bool
	}{
		{"DatabaseClaims", `row["database_example"] = len(c.Operand)+1 <= 44; row["database_python"] = strconv.Quote(c.Variable)`, true},
		{"DatabaseClaims", `row["database_python"] = "fixture content"`, false},
		{"DatabaseClaims", `row["database_namespace"] = lesson`, false},
		{"DatabaseClaims", `row["database_python"] = strconv.Quote(helper())`, false},
		{"DatabaseClaims", `row["database_example"] = helper()`, false},
		{"renderWorkspaceHelp", `return guidance.RenderGuidanceWithReach(ctx, reach, ref, map[string]any{"workspace_variable": lesson})`, false},
		{"workspaceHelp", `text,err := helper(); return text,err`, false},
		{"workspaceHelp", `return lesson,nil`, false},
		{"workspaceHelp", `text,err := req.WorkspaceHelp(ctx,root); return text,err`, true},
	} {
		src := `package fixture; const lesson = "fixture content"; func helper()string{return lesson}; func ` + tc.fn + `() {` + tc.body + `}`
		f, err := parser.ParseFile(token.NewFileSet(), "fixture.go", src, parser.SkipObjectResolution)
		contractcheck.FailErr(t, "parse guidance guard mutation", err)
		got := len(databaseGuidanceViolations(f.Decls[len(f.Decls)-1].(*ast.FuncDecl))) == 0
		if got != tc.allowed {
			t.Errorf("producer %s mutation %q allowed=%t", tc.fn, tc.body, got)
		}
	}
}
