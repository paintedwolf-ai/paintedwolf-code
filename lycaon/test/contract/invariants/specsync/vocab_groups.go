package specsync

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
	"gopkg.in/yaml.v3"
)

const denVocabGroupsPath = "lycaon-den/src/api/vocab-groups.generated.ts"

type groupedVocabDecl struct {
	Name      string            `yaml:"name"`
	GoPackage string            `yaml:"go_package"`
	GoType    string            `yaml:"go_type"`
	GoUntyped bool              `yaml:"go_untyped"`
	OpenAPI   bool              `yaml:"openapi"`
	Groups    map[string]string `yaml:"groups"`
	Values    []struct {
		ID     string   `yaml:"id"`
		Groups []string `yaml:"groups"`
	} `yaml:"values"`
}

func (d groupedVocabDecl) goPkgDir() string {
	if strings.TrimSpace(d.GoPackage) == "" {
		return "pkg/api"
	}
	return strings.TrimPrefix(strings.Trim(d.GoPackage, "/"), "lycaon/")
}

func (d groupedVocabDecl) goTypeName() string {
	if strings.TrimSpace(d.GoType) != "" {
		return d.GoType
	}
	return d.Name
}

func (d groupedVocabDecl) inDenGroups() bool {
	return strings.TrimSpace(d.GoPackage) == "" || d.OpenAPI
}

// groupedVocabulariesMatchGenerated derives every grouped wire vocabulary
// independently from docs/openapi/vocab/*.yaml and verifies the complete
// member x group relation against both generated Go (pkg/api) and generated
// Den (vocab-groups.generated.ts) in both directions, along with production
// consumers. It fails closed when declarations, generated outputs, or
// production consumers are empty.
func groupedVocabulariesMatchGenerated(r *invariants.Run) {
	declared := loadGroupedVocabDecls(r)
	r.Expect(len(declared), "grouped wire vocabularies in docs/openapi/vocab")

	verifyGroupedVocabsGo(r, declared)
	verifyGroupedVocabsDen(r, declared)
}

func loadGroupedVocabDecls(r *invariants.Run) map[string]groupedVocabDecl {
	files := r.Tree("docs/openapi/vocab", ".yaml", ".yml")
	out := map[string]groupedVocabDecl{}
	for _, f := range files {
		rel := "docs/openapi/vocab/" + f.Rel
		var doc groupedVocabDecl
		must(r, "decode "+rel, yaml.Unmarshal(f.Bytes(), &doc))
		if doc.Name == "" || len(doc.Groups) == 0 {
			continue
		}
		for _, v := range doc.Values {
			for _, g := range v.Groups {
				if _, ok := doc.Groups[g]; !ok {
					r.Report("%s: value %q references undeclared group %q", rel, v.ID, g)
				}
			}
		}
		out[doc.Name] = doc
	}
	return out
}

func verifyGroupedVocabsGo(r *invariants.Run, declared map[string]groupedVocabDecl) {
	byPkg := map[string][]groupedVocabDecl{}
	for _, name := range sortedMapKeys(declared) {
		doc := declared[name]
		if doc.GoUntyped {
			continue
		}
		dir := doc.goPkgDir()
		byPkg[dir] = append(byPkg[dir], doc)
	}
	r.Expect(len(byPkg), "Go packages with typed grouped vocabularies")

	// Track expected generated group helpers by (pkgImportPath, symbolKey) to
	// confirm production consumers call them.
	wantGoFuncs := map[string]map[string]bool{}
	for _, dir := range sortedMapKeys(byPkg) {
		pkg := r.TypedPackage(dir)
		constVals := pkgStringConstValues(pkg.Types)
		goPreds, goSlices := collectGeneratedGoGroups(pkg, constVals)
		r.Expect(len(goPreds), dir+" generated Go group predicate methods")
		r.Expect(len(goSlices), dir+" generated Go group slice functions")
		pkgPath := pkg.Types.Path()
		if wantGoFuncs[pkgPath] == nil {
			wantGoFuncs[pkgPath] = map[string]bool{}
		}

		wantTypes := make([]string, 0, len(byPkg[dir]))
		for _, doc := range byPkg[dir] {
			wantTypes = append(wantTypes, doc.goTypeName())
		}
		slices.Sort(wantTypes)
		r.Diff(dir+" Go grouped types (predicates) vs YAML", wantTypes, sortedMapKeys(goPreds))
		r.Diff(dir+" Go grouped types (slices) vs YAML", wantTypes, sortedMapKeys(goSlices))

		for _, doc := range byPkg[dir] {
			typeName := doc.goTypeName()
			wantGroups := map[string][]string{}
			for g := range doc.Groups {
				pg := toPascal(g)
				wantGroups[pg] = nil
				wantGoFuncs[pkgPath][typeName+".Is"+pg] = true
				wantGoFuncs[pkgPath][typeName+pg+"Values"] = true
			}
			for _, v := range doc.Values {
				for _, g := range v.Groups {
					pg := toPascal(g)
					wantGroups[pg] = append(wantGroups[pg], v.ID)
				}
			}
			for pg, list := range wantGroups {
				slices.Sort(list)
				wantGroups[pg] = list
			}

			gotPreds := goPreds[typeName]
			gotSlices := goSlices[typeName]
			r.Diff(doc.Name+" Go group predicate methods vs YAML", sortedMapKeys(wantGroups), sortedMapKeys(gotPreds))
			r.Diff(doc.Name+" Go group slice functions vs YAML", sortedMapKeys(wantGroups), sortedMapKeys(gotSlices))
			for _, pg := range sortedMapKeys(wantGroups) {
				if got, ok := gotPreds[pg]; ok {
					r.Diff(fmt.Sprintf("%s.Is%s() Go vs YAML", doc.Name, pg), wantGroups[pg], got)
				}
				if got, ok := gotSlices[pg]; ok {
					r.Diff(fmt.Sprintf("%s%sValues() Go vs YAML", doc.Name, pg), wantGroups[pg], got)
				}
			}
		}
	}

	// Verify that production Go code actually consumes generated group predicates
	// or group slice accessors (non-empty consumer selection).
	goConsumers := 0
	for _, p := range r.TypedPackages("internal", "cmd") {
		for _, obj := range p.Info.Uses {
			fn, ok := obj.(*types.Func)
			if !ok || fn.Pkg() == nil {
				continue
			}
			pkgFuncs := wantGoFuncs[fn.Pkg().Path()]
			if pkgFuncs == nil {
				continue
			}
			sig, ok := fn.Type().(*types.Signature)
			if !ok {
				continue
			}
			key := fn.Name()
			if recv := sig.Recv(); recv != nil {
				if named, ok := recv.Type().(*types.Named); ok {
					key = named.Obj().Name() + "." + fn.Name()
				}
			}
			if pkgFuncs[key] {
				goConsumers++
			}
		}
	}
	r.Expect(goConsumers, "production Go callers of generated vocabulary group helpers")
}

func collectGeneratedGoGroups(pkg *invariants.TypedPackage, constVals map[string]string) (preds, sliceFns map[string]map[string][]string) {
	preds = map[string]map[string][]string{}
	sliceFns = map[string]map[string][]string{}
	for _, f := range pkg.Files {
		if !strings.HasSuffix(f.Rel, ".generated.go") {
			continue
		}
		for _, decl := range f.Syntax().Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if fn.Recv != nil && len(fn.Recv.List) == 1 && strings.HasPrefix(fn.Name.Name, "Is") {
				recvName := identName(fn.Recv.List[0].Type)
				group := strings.TrimPrefix(fn.Name.Name, "Is")
				if recvName != "" && group != "" {
					if vals, ok := switchCaseConstValues(fn.Body, constVals); ok {
						if preds[recvName] == nil {
							preds[recvName] = map[string][]string{}
						}
						preds[recvName][group] = vals
					}
				}
			}
			if fn.Recv == nil && strings.HasSuffix(fn.Name.Name, "Values") && !strings.HasPrefix(fn.Name.Name, "All") {
				if typeName, vals, ok := returnSliceConstValues(fn.Body, constVals); ok {
					group := strings.TrimSuffix(strings.TrimPrefix(fn.Name.Name, typeName), "Values")
					if typeName != "" && group != "" {
						if sliceFns[typeName] == nil {
							sliceFns[typeName] = map[string][]string{}
						}
						sliceFns[typeName][group] = vals
					}
				}
			}
		}
	}
	return preds, sliceFns
}

func verifyGroupedVocabsDen(r *invariants.Run, declared map[string]groupedVocabDecl) {
	src := r.Bytes(denVocabGroupsPath)
	tree, lang, err := invariants.ParseTreeSitter("typescript", src)
	must(r, "parse "+denVocabGroupsPath, err)
	defer tree.Release()

	denTables := map[string]map[string][]string{} // SCREAMING_NAME -> member -> sorted groups
	denPreds := map[string]bool{}                 // exported function names

	var walk func(*gotreesitter.Node)
	walk = func(node *gotreesitter.Node) {
		if node == nil {
			return
		}
		switch node.Type(lang) {
		case "variable_declarator":
			nameNode := node.ChildByFieldName("name", lang)
			valNode := node.ChildByFieldName("value", lang)
			if nameNode != nil && valNode != nil {
				constName := nameNode.Text(src)
				if strings.HasSuffix(constName, "_GROUPS") {
					if tbl, ok := parseDenGroupTable(valNode, lang, src); ok {
						denTables[strings.TrimSuffix(constName, "_GROUPS")] = tbl
					}
				}
			}
		case "function_declaration":
			if nameNode := node.ChildByFieldName("name", lang); nameNode != nil {
				denPreds[nameNode.Text(src)] = true
			}
		}
		for i := 0; i < node.NamedChildCount(); i++ {
			walk(node.NamedChild(i))
		}
	}
	walk(tree.RootNode())
	r.Expect(len(denTables), "Den vocab-groups.generated.ts group tables")
	r.Expect(len(denPreds), "Den vocab-groups.generated.ts exported predicates")

	wantByConst := map[string]groupedVocabDecl{}
	for name, doc := range declared {
		if !doc.inDenGroups() {
			continue
		}
		wantByConst[toScreamingSnake(name)] = doc
	}
	r.Expect(len(wantByConst), "wire-exposed grouped vocabularies for Den")
	r.Diff("Den vocab-groups.generated.ts tables vs YAML", sortedMapKeys(wantByConst), sortedMapKeys(denTables))

	for _, constKey := range sortedMapKeys(wantByConst) {
		doc := wantByConst[constKey]
		gotTable, ok := denTables[constKey]
		if !ok {
			continue
		}
		wantMembers := make(map[string][]string, len(doc.Values))
		for _, v := range doc.Values {
			gs := append([]string(nil), v.Groups...)
			slices.Sort(gs)
			wantMembers[v.ID] = gs
		}
		r.Diff(doc.Name+" Den table members vs YAML", sortedMapKeys(wantMembers), sortedMapKeys(gotTable))
		for _, member := range sortedMapKeys(wantMembers) {
			if gotGroups, exists := gotTable[member]; exists {
				r.Diff(fmt.Sprintf("%s[%s] Den groups vs YAML", doc.Name, member), wantMembers[member], gotGroups)
			}
		}
		wantPreds := make([]string, 0, len(doc.Groups))
		for g := range doc.Groups {
			wantPreds = append(wantPreds, "is"+doc.Name+toPascal(g))
		}
		prefix := "is" + doc.Name
		var gotPreds []string
		for fn := range denPreds {
			if strings.HasPrefix(fn, prefix) && fn != prefix {
				gotPreds = append(gotPreds, fn)
			}
		}
		r.Diff(doc.Name+" Den group predicates vs YAML", wantPreds, gotPreds)
	}
}

func parseDenGroupTable(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (map[string][]string, bool) {
	obj := findFirstNode(node, lang, "object")
	if obj == nil {
		return nil, false
	}
	out := map[string][]string{}
	for i := 0; i < obj.NamedChildCount(); i++ {
		child := obj.NamedChild(i)
		if child.Type(lang) != "pair" {
			continue
		}
		k := child.ChildByFieldName("key", lang)
		v := child.ChildByFieldName("value", lang)
		if k == nil || v == nil || v.Type(lang) != "array" {
			continue
		}
		member := strings.Trim(k.Text(src), `"'`)
		var groups []string
		for j := 0; j < v.NamedChildCount(); j++ {
			elt := v.NamedChild(j)
			if elt.Type(lang) == "string" {
				groups = append(groups, strings.Trim(elt.Text(src), `"'`))
			}
		}
		slices.Sort(groups)
		out[member] = groups
	}
	return out, len(out) > 0
}

func findFirstNode(node *gotreesitter.Node, lang *gotreesitter.Language, wantType string) *gotreesitter.Node {
	if node == nil {
		return nil
	}
	if node.Type(lang) == wantType {
		return node
	}
	for i := 0; i < node.NamedChildCount(); i++ {
		if found := findFirstNode(node.NamedChild(i), lang, wantType); found != nil {
			return found
		}
	}
	return nil
}

func pkgStringConstValues(pkg *types.Package) map[string]string {
	out := map[string]string{}
	for _, name := range pkg.Scope().Names() {
		if c, ok := pkg.Scope().Lookup(name).(*types.Const); ok && c.Val().Kind() == constant.String {
			out[name] = constant.StringVal(c.Val())
		}
	}
	return out
}

func switchCaseConstValues(body *ast.BlockStmt, constVals map[string]string) ([]string, bool) {
	var vals []string
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		cc, ok := n.(*ast.CaseClause)
		if !ok || len(cc.List) == 0 {
			return true
		}
		found = true
		for _, expr := range cc.List {
			if v, ok := resolveConstOrLit(expr, constVals); ok {
				vals = append(vals, v)
			}
		}
		return true
	})
	if !found {
		return nil, false
	}
	slices.Sort(vals)
	return vals, true
}

func returnSliceConstValues(body *ast.BlockStmt, constVals map[string]string) (string, []string, bool) {
	for _, stmt := range body.List {
		ret, ok := stmt.(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			continue
		}
		lit, ok := ret.Results[0].(*ast.CompositeLit)
		if !ok {
			continue
		}
		arr, ok := lit.Type.(*ast.ArrayType)
		if !ok {
			continue
		}
		typeName := identName(arr.Elt)
		vals := make([]string, 0, len(lit.Elts))
		for _, elt := range lit.Elts {
			if v, ok := resolveConstOrLit(elt, constVals); ok {
				vals = append(vals, v)
			}
		}
		slices.Sort(vals)
		return typeName, vals, true
	}
	return "", nil, false
}

func resolveConstOrLit(expr ast.Expr, constVals map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.Ident:
		v, ok := constVals[e.Name]
		return v, ok
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	}
	return "", false
}

func identName(expr ast.Expr) string {
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func toPascal(s string) string {
	var b strings.Builder
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' }) {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

func toScreamingSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			prev := s[i-1]
			if prev >= 'a' && prev <= 'z' {
				b.WriteByte('_')
			}
		}
		b.WriteString(strings.ToUpper(string(r)))
	}
	return b.String()
}

func sortedMapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
