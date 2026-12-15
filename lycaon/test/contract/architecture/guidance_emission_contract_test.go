package contract

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

// Database guidance producers can name facts, modes, tools, and pack refs.
// All teaching copy and executable snippets belong to the template pack.
func TestDatabaseGuidanceProducersEmitFactsOnly(t *testing.T) {
	t.Parallel()
	root := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal")
	symbol := regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_-]*$")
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
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.BasicLit:
					if v.Kind == token.STRING {
						value, err := strconv.Unquote(v.Value)
						if err != nil || value != "" && !symbol.MatchString(value) {
							t.Errorf("%s must supply typed facts or identifiers only at %s", name, fset.Position(v.Pos()))
						}
					}
				case *ast.BinaryExpr:
					if v.Op == token.ADD {
						t.Errorf("%s constructs copy at %s", name, fset.Position(v.Pos()))
					}
				}
				return true
			})
		}
		if !found {
			t.Errorf("guidance producer %s missing from %s", name, path)
		}
	}
}
