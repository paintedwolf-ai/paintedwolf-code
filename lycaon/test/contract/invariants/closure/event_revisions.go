package closure

import (
	"go/ast"
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

type eventTopicVocab struct {
	Values []struct {
		ID      string `yaml:"id"`
		Payload string `yaml:"payload"`
	} `yaml:"values"`
}

// revisionedEventTopics discovers every EventTopic from EventTopic.yaml whose
// wire payload carries a numeric revision (or whose envelope carries the
// revision directly, as session does).
func revisionedEventTopics(r *invariants.Run) map[string]bool {
	var vocab eventTopicVocab
	r.Must(yaml.Unmarshal(r.Bytes("docs/openapi/vocab/EventTopic.yaml"), &vocab))
	apiPkg := r.TypedPackage("pkg/api")
	revisioned := map[string]bool{
		string(api.EventTopicSession): true,
	}
	for _, entry := range vocab.Values {
		if entry.ID == "" || entry.Payload == "" {
			continue
		}
		schema := path.Base(entry.Payload)
		obj := apiPkg.Types.Scope().Lookup(schema)
		if obj == nil {
			continue
		}
		if carriesNumericRevision(obj.Type(), 0) {
			revisioned[entry.ID] = true
		}
	}
	return revisioned
}

func carriesNumericRevision(typ types.Type, depth int) bool {
	if typ == nil {
		return false
	}
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	st, ok := typ.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Name() == "Revision" {
			ft := f.Type()
			if ptr, ok := ft.(*types.Pointer); ok {
				ft = ptr.Elem()
			}
			if basic, ok := ft.Underlying().(*types.Basic); ok && basic.Info()&types.IsInteger != 0 {
				return true
			}
		}
		if depth == 0 && carriesNumericRevision(f.Type(), depth+1) {
			return true
		}
	}
	return false
}

// Every topic whose events carry a revision stamps PublishKey.EntityRevision on
// every publish or enqueue site, and non-outbox direct publishes outside
// internal/events go through a single publisher per topic so events of one
// entity never go back.
func revisionedEventTopicsNeverRegress(r *invariants.Run) {
	revisioned := revisionedEventTopics(r)
	r.Expect(len(revisioned), "revisioned event topics")

	directSites := map[string][]string{}
	eventsPkgDirect := map[string]bool{}
	for _, pkg := range r.TypedPackages("internal") {
		funcDecls := map[string]*ast.FuncDecl{}
		for _, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
					funcDecls[fn.Name.Name] = fn
				}
			}
		}
		for _, file := range pkg.Syntax() {
			var stack []ast.Node
			ast.Inspect(file, func(n ast.Node) bool {
				if n == nil {
					if len(stack) > 0 {
						stack = stack[:len(stack)-1]
					}
					return false
				}
				stack = append(stack, n)
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !slices.Contains(publishMethods, sel.Sel.Name) {
					return true
				}
				topic, keyArg := publishTopicAndKey(pkg, call)
				if topic == "" || !revisioned[topic] {
					return true
				}
				pos := r.Types().Fset.Position(call.Pos())
				loc := pos.Filename
				if idx := strings.Index(loc, "lycaon/"); idx >= 0 {
					loc = loc[idx:]
				}
				if keyArg == nil || !keySetsEntityRevision(pkg, keyArg, nearestFuncBody(stack), funcDecls) {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: topic}, "publishes revisioned topic %q without setting PublishKey.EntityRevision", topic)
				}
				if sel.Sel.Name == "Publish" {
					if pkg.Types.Path() == "github.com/lycaon/lycaon/internal/events" {
						eventsPkgDirect[topic] = true
					} else {
						directSites[topic] = append(directSites[topic], loc)
					}
				}
				return true
			})
		}
	}
	for _, topic := range slices.Sorted(maps.Keys(directSites)) {
		sites := directSites[topic]
		if len(sites) > 1 || eventsPkgDirect[topic] {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "revisioned topic %q has competing direct Publish sites outside internal/events (%s); route through one ordered publisher", topic, strings.Join(sites, ", "))
		}
	}
}

func publishTopicAndKey(pkg *invariants.TypedPackage, call *ast.CallExpr) (string, ast.Expr) {
	var topic string
	var keyArg ast.Expr
	for _, arg := range call.Args {
		tv, ok := pkg.Info.Types[arg]
		if !ok {
			continue
		}
		if tv.Value != nil && isEventTopic(tv.Type) {
			topic = strings.Trim(tv.Value.ExactString(), `"`)
		}
		if isPublishKey(tv.Type) {
			keyArg = arg
		}
	}
	return topic, keyArg
}

func isPublishKey(typ types.Type) bool {
	named, ok := typ.(*types.Named)
	return ok && named.Obj().Name() == "PublishKey" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "github.com/lycaon/lycaon/internal/events"
}

func nearestFuncBody(stack []ast.Node) ast.Node {
	for i := len(stack) - 1; i >= 0; i-- {
		switch fn := stack[i].(type) {
		case *ast.FuncLit:
			return fn.Body
		case *ast.FuncDecl:
			return fn.Body
		}
	}
	return nil
}

func keySetsEntityRevision(pkg *invariants.TypedPackage, expr ast.Expr, body ast.Node, funcDecls map[string]*ast.FuncDecl) bool {
	if compositeSetsField(expr, "EntityRevision") {
		return true
	}
	if call, ok := expr.(*ast.CallExpr); ok {
		return helperSetsEntityRevision(call, funcDecls)
	}
	ident, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	obj := pkg.Info.Uses[ident]
	if obj == nil || body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range assign.Lhs {
			// key.EntityRevision = ...
			if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "EntityRevision" {
				if id, ok := sel.X.(*ast.Ident); ok && pkg.Info.Uses[id] == obj {
					found = true
					return false
				}
			}
			// key := PublishKey{..., EntityRevision: ...} or key := helper(...)
			if id, ok := lhs.(*ast.Ident); ok && (pkg.Info.Defs[id] == obj || pkg.Info.Uses[id] == obj) && i < len(assign.Rhs) {
				rhs := assign.Rhs[i]
				if compositeSetsField(rhs, "EntityRevision") {
					found = true
					return false
				}
				if call, ok := rhs.(*ast.CallExpr); ok && helperSetsEntityRevision(call, funcDecls) {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

func compositeSetsField(expr ast.Expr, field string) bool {
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return false
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
			return true
		}
	}
	return false
}

func helperSetsEntityRevision(call *ast.CallExpr, funcDecls map[string]*ast.FuncDecl) bool {
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		return false
	}
	fn := funcDecls[id.Name]
	if fn == nil || fn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.CompositeLit:
			if compositeSetsField(node, "EntityRevision") {
				found = true
				return false
			}
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "EntityRevision" {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}
