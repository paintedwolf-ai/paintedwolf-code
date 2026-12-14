package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
)

func TestSyncOARFactKeysMatchesCommittedAndDetectsStaleness(t *testing.T) {
	t.Parallel()
	moduleRoot, _, err := resolvePaths(filepath.Clean(filepath.Join("..", "..")))
	if err != nil {
		t.Fatalf("resolvePaths: %v", err)
	}
	if err := syncOARFactKeys(moduleRoot, true); err != nil {
		t.Fatalf("syncOARFactKeys check committed: %v", err)
	}

	tmpRoot := copyOARProfileToTempRoot(t, moduleRoot)
	outDir := filepath.Join(tmpRoot, "internal", "oar")
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		t.Fatalf("mkdir temp oar dir: %v", err)
	}
	if err := syncOARFactKeys(tmpRoot, false); err != nil {
		t.Fatalf("syncOARFactKeys write: %v", err)
	}

	generatedPath := filepath.Join(outDir, "fact_keys.generated.go")
	generated, err := os.ReadFile(generatedPath) // #nosec G304 -- temp test file
	if err != nil {
		t.Fatalf("read generated fact_keys.generated.go: %v", err)
	}
	committedPath := filepath.Join(moduleRoot, "internal", "oar", "fact_keys.generated.go")
	committed, err := os.ReadFile(committedPath) // #nosec G304 -- committed repo file
	if err != nil {
		t.Fatalf("read committed fact_keys.generated.go: %v", err)
	}
	if !bytes.Equal(generated, committed) {
		t.Fatal("generated fact_keys.generated.go differs from committed file")
	}

	if err := os.WriteFile(generatedPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale fact_keys.generated.go: %v", err)
	}
	if err := syncOARFactKeys(tmpRoot, true); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("syncOARFactKeys stale check = %v, want stale error", err)
	}

	if err := syncOARFactKeys(t.TempDir(), true); err == nil {
		t.Fatal("syncOARFactKeys on empty root succeeded, want missing profile error")
	}
}

func TestCollectAndGenerateOARFactKeys(t *testing.T) {
	t.Parallel()
	decl := &oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "testhost.mutates", Type: "bool", ToolProperty: "mutates_path"},
			{Name: "testhost.can_read", Type: "bool"},
			{Name: "testhost.shared_flag", Type: "bool"},
		},
	}
	env := &oarcore.Environment{
		Facts: map[string]oarcore.FactDecl{
			"shared_flag":          {Type: oarcore.TypeBool, Tier: oarcore.TierCore},
			"count_val":            {Type: oarcore.TypeInt, Tier: oarcore.TierCore},
			"ratio_val":            {Type: oarcore.TypeDouble, Tier: oarcore.TierCore},
			"label_val":            {Type: oarcore.TypeString, Tier: oarcore.TierCore},
			"items_val":            {Type: oarcore.TypeListString, Tier: oarcore.TierStandard, Profile: "std.list"},
			"meta_val":             {Type: oarcore.TypeMap, Tier: oarcore.TierCore},
			"records_val":          {Type: oarcore.TypeListMap, Tier: oarcore.TierCore},
			"testhost.shared_flag": {Type: oarcore.TypeBool, Tier: oarcore.TierHost},
			"testhost.mutates":     {Type: oarcore.TypeBool, Tier: oarcore.TierHost},
			"testhost.can_read":    {Type: oarcore.TypeBool, Tier: oarcore.TierHost},
		},
	}

	entries, err := collectOARFactKeyEntries(decl, env)
	if err != nil {
		t.Fatalf("collectOARFactKeyEntries: %v", err)
	}
	wantEntries := map[string]oarFactKeyEntry{
		"KeySharedFlag": {
			varName: "KeySharedFlag", published: "shared_flag",
			goType: "bool", oarType: "oarcore.TypeBool",
		},
		"KeyHostSharedFlag": {
			varName: "KeyHostSharedFlag", published: "testhost.shared_flag",
			goType: "bool", oarType: "oarcore.TypeBool",
		},
		"KeyCountVal": {
			varName: "KeyCountVal", published: "count_val",
			goType: "int64", oarType: "oarcore.TypeInt",
		},
		"KeyRatioVal": {
			varName: "KeyRatioVal", published: "ratio_val",
			goType: "float64", oarType: "oarcore.TypeDouble",
		},
		"KeyLabelVal": {
			varName: "KeyLabelVal", published: "label_val",
			goType: "string", oarType: "oarcore.TypeString",
		},
		"KeyItemsVal": {
			varName: "KeyItemsVal", published: "items_val",
			goType: "[]string", oarType: "oarcore.TypeListString", profile: "std.list",
		},
		"KeyMetaVal": {
			varName: "KeyMetaVal", published: "meta_val",
			goType: "map[string]any", oarType: "oarcore.TypeMap",
		},
		"KeyRecordsVal": {
			varName: "KeyRecordsVal", published: "records_val",
			goType: "[]map[string]any", oarType: "oarcore.TypeListMap",
		},
		"KeyMutates": {
			varName: "KeyMutates", published: "testhost.mutates",
			goType: "bool", oarType: "oarcore.TypeBool", toolProp: "mutates_path",
		},
		"KeyCanRead": {
			varName: "KeyCanRead", published: "testhost.can_read",
			goType: "bool", oarType: "oarcore.TypeBool", canCall: "can_read",
		},
	}
	if len(entries) != len(wantEntries) {
		t.Fatalf("collectOARFactKeyEntries returned %d entries, want %d", len(entries), len(wantEntries))
	}
	for _, got := range entries {
		want, ok := wantEntries[got.varName]
		if !ok {
			t.Errorf("unexpected collected entry %+v", got)
			continue
		}
		if got != want {
			t.Errorf("entry %s = %+v, want %+v", got.varName, got, want)
		}
	}

	src, err := generateOARFactKeysSource(entries)
	if err != nil {
		t.Fatalf("generateOARFactKeysSource: %v", err)
	}
	parsedKeys, parsedToolProps, parsedCanCall := parseGeneratedOARFactKeys(t, src)
	if len(parsedKeys) != len(wantEntries) {
		t.Fatalf("parsed %d key declarations, want %d", len(parsedKeys), len(wantEntries))
	}
	for name, want := range wantEntries {
		got, ok := parsedKeys[name]
		if !ok {
			t.Errorf("generated source missing var %s", name)
			continue
		}
		wantFn := "NewFactKey"
		if want.profile != "" {
			wantFn = "NewProfileFactKey"
		}
		if got.fn != wantFn || got.goType != want.goType || got.published != want.published ||
			got.oarType != want.oarType || got.profile != want.profile {
			t.Errorf("generated var %s = %+v, want fn=%s goType=%s published=%s oarType=%s profile=%q",
				name, got, wantFn, want.goType, want.published, want.oarType, want.profile)
		}
	}
	wantToolProps := map[string]string{"mutates_path": "KeyMutates"}
	if !maps.Equal(parsedToolProps, wantToolProps) {
		t.Errorf("generatedToolPropertyFacts = %v, want %v", parsedToolProps, wantToolProps)
	}
	wantCanCall := map[string]string{"can_read": "KeyCanRead"}
	if !maps.Equal(parsedCanCall, wantCanCall) {
		t.Errorf("generatedCanCallFactKeys = %v, want %v", parsedCanCall, wantCanCall)
	}

	badEnv := &oarcore.Environment{
		Facts: map[string]oarcore.FactDecl{
			"unknown_val": {Type: oarcore.FactType("mystery"), Tier: oarcore.TierCore},
		},
	}
	if _, err := collectOARFactKeyEntries(decl, badEnv); err == nil {
		t.Fatal("collectOARFactKeyEntries accepted unsupported fact type, want error")
	}
}

type parsedFactKeyDecl struct {
	fn        string
	goType    string
	published string
	oarType   string
	profile   string
}

func parseGeneratedOARFactKeys(t *testing.T, src []byte) (
	keys map[string]parsedFactKeyDecl,
	toolProps map[string]string,
	canCall map[string]string,
) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fact_keys.generated.go", src, 0)
	if err != nil {
		t.Fatalf("parse generated OAR fact keys source: %v", err)
	}
	keys = make(map[string]parsedFactKeyDecl)
	toolProps = make(map[string]string)
	canCall = make(map[string]string)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
				continue
			}
			name := vs.Names[0].Name
			switch name {
			case "generatedToolPropertyFacts":
				lit, ok := vs.Values[0].(*ast.CompositeLit)
				if !ok {
					t.Fatalf("generatedToolPropertyFacts value is %T, want *ast.CompositeLit", vs.Values[0])
				}
				for _, elt := range lit.Elts {
					item, ok := elt.(*ast.CompositeLit)
					if !ok {
						t.Fatalf("tool property element is %T, want *ast.CompositeLit", elt)
					}
					var prop, key string
					for _, field := range item.Elts {
						kv, ok := field.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						switch types.ExprString(kv.Key) {
						case "Property":
							prop = mustUnquoteASTString(t, kv.Value)
						case "Key":
							key = types.ExprString(kv.Value)
						}
					}
					toolProps[prop] = key
				}
			case "generatedCanCallFactKeys":
				lit, ok := vs.Values[0].(*ast.CompositeLit)
				if !ok {
					t.Fatalf("generatedCanCallFactKeys value is %T, want *ast.CompositeLit", vs.Values[0])
				}
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						t.Fatalf("can-call element is %T, want *ast.KeyValueExpr", elt)
					}
					canCall[mustUnquoteASTString(t, kv.Key)] = types.ExprString(kv.Value)
				}
			default:
				call, ok := vs.Values[0].(*ast.CallExpr)
				if !ok {
					t.Fatalf("var %s value is %T, want *ast.CallExpr", name, vs.Values[0])
				}
				idx, ok := call.Fun.(*ast.IndexExpr)
				if !ok {
					t.Fatalf("var %s call target is %T, want *ast.IndexExpr", name, call.Fun)
				}
				if len(call.Args) < 2 || len(call.Args) > 3 {
					t.Fatalf("var %s call has %d args, want 2 or 3", name, len(call.Args))
				}
				parsed := parsedFactKeyDecl{
					fn:        types.ExprString(idx.X),
					goType:    types.ExprString(idx.Index),
					published: mustUnquoteASTString(t, call.Args[0]),
					oarType:   types.ExprString(call.Args[1]),
				}
				if len(call.Args) == 3 {
					parsed.profile = mustUnquoteASTString(t, call.Args[2])
				}
				keys[name] = parsed
			}
		}
	}
	return keys, toolProps, canCall
}

func mustUnquoteASTString(t *testing.T, expr ast.Expr) string {
	t.Helper()
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		t.Fatalf("expected string literal, got %T (%s)", expr, types.ExprString(expr))
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		t.Fatalf("unquote %s: %v", lit.Value, err)
	}
	return s
}

func TestReviewFactsValidationAndSync(t *testing.T) {
	t.Parallel()
	moduleRoot, _, err := resolvePaths(filepath.Clean(filepath.Join("..", "..")))
	if err != nil {
		t.Fatalf("resolvePaths: %v", err)
	}

	if _, err := collectReviewFactEntries(&oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "other.field", Type: "string", ReviewDetail: "field"},
		},
	}); err == nil || !strings.Contains(err.Error(), "outside the host namespace") {
		t.Fatalf("collectReviewFactEntries outside namespace = %v, want namespace error", err)
	}

	if _, err := collectReviewFactEntries(&oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "testhost.flag", Type: "bool", ReviewDetail: "flag"},
		},
	}); err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("collectReviewFactEntries unsupported type = %v, want unsupported type error", err)
	}

	if _, err := generateReviewDetailsDeclaredSource([]reviewFactEntry{
		{published: "testhost.flag", oarType: "oarcore.TypeBool"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported oarType") {
		t.Fatalf("generateReviewDetailsDeclaredSource unsupported oarType = %v, want error", err)
	}

	if err := syncReviewFacts(t.TempDir(), true); err == nil {
		t.Fatal("syncReviewFacts on empty root succeeded, want missing profile error")
	}

	tmpRoot := copyOARProfileToTempRoot(t, moduleRoot)
	for _, rel := range []string{
		filepath.Join("internal", "workflow", "review", "reviewdetails"),
		filepath.Join("internal", "workflow", "review"),
		filepath.Join("internal", "oar"),
	} {
		if err := os.MkdirAll(filepath.Join(tmpRoot, rel), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
	}
	if err := syncReviewFacts(tmpRoot, false); err != nil {
		t.Fatalf("syncReviewFacts write: %v", err)
	}
	if err := syncReviewFacts(tmpRoot, true); err != nil {
		t.Fatalf("syncReviewFacts check fresh: %v", err)
	}
	stalePath := filepath.Join(tmpRoot, "internal", "workflow", "review", "facts.generated.go")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale review facts: %v", err)
	}
	if err := syncReviewFacts(tmpRoot, true); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("syncReviewFacts stale check = %v, want stale error", err)
	}
}

func copyOARProfileToTempRoot(t *testing.T, moduleRoot string) string {
	t.Helper()
	tmpRoot := t.TempDir()
	profileRel := filepath.Join("config", filepath.FromSlash(config.OARProfile.String()))
	raw, err := os.ReadFile(filepath.Join(moduleRoot, profileRel)) // #nosec G304 -- bundled profile under moduleRoot
	if err != nil {
		t.Fatalf("read bundled OAR profile: %v", err)
	}
	dst := filepath.Join(tmpRoot, profileRel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatalf("mkdir temp profile dir: %v", err)
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatalf("write temp OAR profile: %v", err)
	}
	return tmpRoot
}
