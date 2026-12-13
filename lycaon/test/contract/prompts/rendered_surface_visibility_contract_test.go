package contract

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostContentSourceModelVisibilityCartesian(t *testing.T) {
	t.Parallel()

	specs := append(api.AllHostContentSources(), api.HostContentSourceSpec{
		Source:       "undeclared_host_internal_source",
		ModelVisible: false,
	})
	origins := api.AllMessageOriginValues()
	authorities := []api.ContentAuthority{
		api.ContentAuthoritySystem,
		api.ContentAuthorityDeveloper,
		api.ContentAuthorityUser,
		api.ContentAuthorityNone,
		api.ContentAuthorityUnknown,
	}
	audiences := []transcript.ContentAudience{
		transcript.AudienceUtility,
		transcript.AudiencePublisher,
		transcript.AudiencePrivate,
	}

	for _, spec := range specs {
		for _, origin := range origins {
			for _, authority := range authorities {
				sentinel := fmt.Sprintf("SENTINEL_%s_%s_%s", spec.Source, origin, authority)
				wantVisible := expectedPartVisibility(origin, spec)

				msg := api.Message{
					ID:        "msg-1",
					Role:      api.MessageRoleUser,
					Origin:    origin,
					Authority: authority,
					TrustTier: api.ContentTrustTierTrusted,
					ContentParts: []api.MessageContentPart{{
						Content:   sentinel,
						Origin:    origin,
						Authority: authority,
						TrustTier: api.ContentTrustTierTrusted,
						Source:    spec.Source,
					}},
				}

				for _, audience := range audiences {
					once := transcript.ProjectFor(audience, []api.Message{msg})
					gotOnce := containsSentinel(once, sentinel)
					if gotOnce != wantVisible {
						t.Errorf("ProjectFor(%s) source=%q origin=%s authority=%s: visible=%v, want %v",
							audience, spec.Source, origin, authority, gotOnce, wantVisible)
					}
					twice := transcript.ProjectFor(audience, once)
					gotTwice := containsSentinel(twice, sentinel)
					if gotTwice != wantVisible {
						t.Errorf("ProjectFor(%s) second pass source=%q origin=%s authority=%s: visible=%v, want %v",
							audience, spec.Source, origin, authority, gotTwice, wantVisible)
					}
				}

				ctxMsgs := compaction.ContextMessagesFromAPI([]api.Message{msg})
				input, err := compaction.BuildCompactionInput(
					context.Background(),
					compaction.SessionInfo{ID: "session-iv-d"},
					ctxMsgs,
					4096,
					1024,
				)
				if err != nil {
					t.Fatalf("BuildCompactionInput source=%q origin=%s authority=%s: %v",
						spec.Source, origin, authority, err)
				}
				gotCompact := strings.Contains(input.Text, sentinel)
				if gotCompact != wantVisible {
					t.Errorf("BuildCompactionInput source=%q origin=%s authority=%s: visible=%v, want %v",
						spec.Source, origin, authority, gotCompact, wantVisible)
				}
			}
		}
	}
}

func expectedPartVisibility(origin api.MessageOrigin, spec api.HostContentSourceSpec) bool {
	if origin == api.MessageOriginHost {
		return spec.ModelVisible
	}
	return spec.Source != api.ContentSourcePolicyFeedback
}

func containsSentinel(messages []api.Message, sentinel string) bool {
	for _, msg := range messages {
		if strings.Contains(msg.Content, sentinel) {
			return true
		}
	}
	return false
}

func TestHostContentSourcesUseDeclaredConstants(t *testing.T) {
	t.Parallel()

	lycaonRoot := lycaonRepoRoot(t)
	declaredConsts := parseDeclaredHostSourceConsts(t, filepath.Join(lycaonRoot, "pkg", "api", "content_sources.go"))
	registered := make(map[string]bool)
	for _, spec := range api.AllHostContentSources() {
		registered[spec.Source] = true
	}
	for name, val := range declaredConsts {
		if !registered[val] {
			t.Errorf("pkg/api/content_sources.go declares %s = %q without registering it in AllHostContentSources()", name, val)
		}
	}
	if len(declaredConsts) != len(registered) {
		t.Errorf("declared ContentSource* constants (%d) != AllHostContentSources() (%d)", len(declaredConsts), len(registered))
	}

	fset := token.NewFileSet()
	err := filepath.WalkDir(lycaonRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") || strings.Contains(d.Name(), ".generated.") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(lycaonRoot, path)
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			switch {
			case isMessageContentPartType(lit.Type):
				checkHostPartLiteral(t, fset, rel, lit, declaredConsts)
			case isMessageContentPartSliceType(lit.Type):
				for _, elem := range lit.Elts {
					if elemLit, ok := elem.(*ast.CompositeLit); ok {
						checkHostPartLiteral(t, fset, rel, elemLit, declaredConsts)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk lycaon source: %v", err)
	}
}

func TestModelProjectedWritersAreScoped(t *testing.T) {
	t.Parallel()

	allowedDirs := map[string]bool{
		"internal/llm/transcript": true,
		"internal/llm/compaction": true,
		"internal/session/history": true,
	}

	lycaonRoot := lycaonRepoRoot(t)
	fset := token.NewFileSet()
	err := filepath.WalkDir(lycaonRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") || strings.Contains(d.Name(), ".generated.") {
			return nil
		}
		rel, _ := filepath.Rel(lycaonRoot, path)
		dir := filepath.ToSlash(filepath.Dir(rel))
		if allowedDirs[dir] {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.KeyValueExpr:
				if ident, ok := node.Key.(*ast.Ident); ok && ident.Name == "ModelProjected" && !isFalseIdent(node.Value) {
					pos := fset.Position(node.Pos())
					t.Errorf("%s:%d sets ModelProjected outside declared projection owners", rel, pos.Line)
				}
			case *ast.AssignStmt:
				for i, lhs := range node.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "ModelProjected" {
						continue
					}
					if i < len(node.Rhs) && isFalseIdent(node.Rhs[i]) {
						continue
					}
					pos := fset.Position(lhs.Pos())
					t.Errorf("%s:%d assigns ModelProjected outside declared projection owners", rel, pos.Line)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk lycaon source: %v", err)
	}
}

func lycaonRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func parseDeclaredHostSourceConsts(t *testing.T, path string) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := make(map[string]string)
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
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "ContentSource") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", name.Name, err)
				}
				out[name.Name] = val
			}
		}
	}
	return out
}

func isMessageContentPartType(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name == "MessageContentPart"
	case *ast.SelectorExpr:
		return e.Sel.Name == "MessageContentPart"
	default:
		return false
	}
}

func isMessageContentPartSliceType(expr ast.Expr) bool {
	arr, ok := expr.(*ast.ArrayType)
	return ok && arr.Len == nil && isMessageContentPartType(arr.Elt)
}

func checkHostPartLiteral(t *testing.T, fset *token.FileSet, rel string, lit *ast.CompositeLit, declaredConsts map[string]string) {
	var originExpr, sourceExpr ast.Expr
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Origin":
			originExpr = kv.Value
		case "Source":
			sourceExpr = kv.Value
		}
	}
	if !isHostOriginExpr(originExpr) || sourceExpr == nil {
		return
	}
	pos := fset.Position(sourceExpr.Pos())
	switch s := sourceExpr.(type) {
	case *ast.BasicLit:
		if s.Kind == token.STRING {
			if val, err := strconv.Unquote(s.Value); err == nil && val == "" {
				return
			}
		}
		t.Errorf("%s:%d uses bare host content source literal %s; use a declared api.ContentSource* constant", rel, pos.Line, s.Value)
	case *ast.SelectorExpr:
		if _, ok := declaredConsts[s.Sel.Name]; !ok {
			t.Errorf("%s:%d uses undeclared host content source constant %s", rel, pos.Line, s.Sel.Name)
		}
	case *ast.Ident:
		if _, ok := declaredConsts[s.Name]; !ok {
			t.Errorf("%s:%d uses undeclared host content source identifier %s", rel, pos.Line, s.Name)
		}
	default:
		t.Errorf("%s:%d uses non-constant host content source expression", rel, pos.Line)
	}
}

func isHostOriginExpr(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name == "MessageOriginHost"
	case *ast.SelectorExpr:
		return e.Sel.Name == "MessageOriginHost"
	default:
		return false
	}
}

func isFalseIdent(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "false"
}
