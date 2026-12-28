package specsync

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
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
	file      string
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
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: value %q references undeclared group %q", rel, v.ID, g)
				}
			}
		}
		doc.file = rel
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
	groups := goVocabGroups{}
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

		wantTypeItems := make([]invariants.Item, 0, len(byPkg[dir]))
		for _, doc := range byPkg[dir] {
			wantTypeItems = append(wantTypeItems, invariants.InputItem(invariants.InputSite{File: doc.file, Key: doc.goTypeName()}))
		}
		r.ExactCoverage(callIdent("go_grouped_pred_types", dir),
			invariants.Side{Name: dir + " YAML grouped types", Items: wantTypeItems},
			invariants.Side{Name: dir + " Go predicate types", Items: groupTypeItems(goPreds)},
		)
		r.ExactCoverage(callIdent("go_grouped_slice_types", dir),
			invariants.Side{Name: dir + " YAML grouped types", Items: wantTypeItems},
			invariants.Side{Name: dir + " Go slice types", Items: groupTypeItems(goSlices)},
		)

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

			if obj, ok := pkg.Types.Scope().Lookup(typeName).(*types.TypeName); ok {
				groups[types.Unalias(obj.Type())] = wantGroups
			}
			gotPreds := goPreds[typeName]
			gotSlices := goSlices[typeName]
			r.ExactCoverage(callIdent("go_group_preds", dir, doc.Name),
				invariants.Side{Name: doc.Name + " YAML groups", Items: inputItems(doc.file, sortedMapKeys(wantGroups))},
				invariants.Side{Name: doc.Name + " Go predicate methods", Items: groupNameItems(gotPreds)},
			)
			r.ExactCoverage(callIdent("go_group_slices", dir, doc.Name),
				invariants.Side{Name: doc.Name + " YAML groups", Items: inputItems(doc.file, sortedMapKeys(wantGroups))},
				invariants.Side{Name: doc.Name + " Go slice functions", Items: groupNameItems(gotSlices)},
			)
			for _, pg := range sortedMapKeys(wantGroups) {
				if got, ok := gotPreds[pg]; ok {
					r.ExactCoverage(callIdent("go_group_pred_members", dir, doc.Name, pg),
						invariants.Side{Name: fmt.Sprintf("%s.Is%s() YAML", doc.Name, pg), Items: vocabMemberItems(doc.file, wantGroups[pg]), AllowEmptyReason: "a declared group may have zero members"},
						invariants.Side{Name: fmt.Sprintf("%s.Is%s() Go", doc.Name, pg), Items: got.members, AllowEmptyReason: "a declared group may have zero members"},
					)
				}
				if got, ok := gotSlices[pg]; ok {
					r.ExactCoverage(callIdent("go_group_slice_members", dir, doc.Name, pg),
						invariants.Side{Name: fmt.Sprintf("%s%sValues() YAML", doc.Name, pg), Items: vocabMemberItems(doc.file, wantGroups[pg]), AllowEmptyReason: "a declared group may have zero members"},
						invariants.Side{Name: fmt.Sprintf("%s%sValues() Go", doc.Name, pg), Items: got.members, AllowEmptyReason: "a declared group may have zero members"},
					)
				}
			}
		}
	}

	verifyGroupedVocabGoConsumers(r, wantGoFuncs, groups)
}

type generatedGoGroup struct {
	pos     token.Pos
	members []invariants.Item
}

func groupTypeItems(m map[string]map[string]generatedGoGroup) []invariants.Item {
	out := make([]invariants.Item, 0, len(m))
	for _, typeName := range sortedMapKeys(m) {
		var pos token.Pos
		for _, g := range sortedMapKeys(m[typeName]) {
			pos = m[typeName][g].pos
			break
		}
		out = append(out, invariants.GoItem(typeName, pos))
	}
	return out
}

func groupNameItems(m map[string]generatedGoGroup) []invariants.Item {
	out := make([]invariants.Item, 0, len(m))
	for _, g := range sortedMapKeys(m) {
		out = append(out, invariants.GoItem(g, m[g].pos))
	}
	return out
}

func collectGeneratedGoGroups(pkg *invariants.TypedPackage, constVals map[string]string) (preds, sliceFns map[string]map[string]generatedGoGroup) {
	preds = map[string]map[string]generatedGoGroup{}
	sliceFns = map[string]map[string]generatedGoGroup{}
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
							preds[recvName] = map[string]generatedGoGroup{}
						}
						preds[recvName][group] = generatedGoGroup{pos: fn.Pos(), members: vals}
					}
				}
			}
			if fn.Recv == nil && strings.HasSuffix(fn.Name.Name, "Values") && !strings.HasPrefix(fn.Name.Name, "All") {
				if typeName, vals, ok := returnSliceConstValues(fn.Body, constVals); ok {
					group := strings.TrimSuffix(strings.TrimPrefix(fn.Name.Name, typeName), "Values")
					if typeName != "" && group != "" {
						if sliceFns[typeName] == nil {
							sliceFns[typeName] = map[string]generatedGoGroup{}
						}
						sliceFns[typeName][group] = generatedGoGroup{pos: fn.Pos(), members: vals}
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
	wantTableItems := make([]invariants.Item, 0, len(wantByConst))
	for _, k := range sortedMapKeys(wantByConst) {
		wantTableItems = append(wantTableItems, invariants.InputItem(invariants.InputSite{File: wantByConst[k].file, Key: k}))
	}
	r.ExactCoverage("den_vocab_group_tables",
		invariants.Side{Name: "YAML grouped vocab tables", Items: wantTableItems},
		invariants.Side{Name: "Den vocab-groups.generated.ts tables", Items: inputItems(denVocabGroupsPath, sortedMapKeys(denTables))},
	)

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
		r.ExactCoverage(callIdent("den_table_members", doc.Name),
			invariants.Side{Name: doc.Name + " YAML members", Items: vocabMemberItems(doc.file, sortedMapKeys(wantMembers))},
			invariants.Side{Name: doc.Name + " Den table members", Items: vocabMemberItems(denVocabGroupsPath, sortedMapKeys(gotTable))},
		)
		for _, member := range sortedMapKeys(wantMembers) {
			if gotGroups, exists := gotTable[member]; exists {
				r.ExactCoverage(callIdent("den_member_groups", doc.Name, member),
					invariants.Side{Name: fmt.Sprintf("%s[%s] YAML groups", doc.Name, member), Items: inputItems(doc.file, wantMembers[member]), AllowEmptyReason: "a vocabulary member may belong to no groups"},
					invariants.Side{Name: fmt.Sprintf("%s[%s] Den groups", doc.Name, member), Items: inputItems(denVocabGroupsPath, gotGroups), AllowEmptyReason: "a vocabulary member may belong to no groups"},
				)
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
		r.ExactCoverage(callIdent("den_group_preds", doc.Name),
			invariants.Side{Name: doc.Name + " YAML predicates", Items: inputItems(doc.file, wantPreds)},
			invariants.Side{Name: doc.Name + " Den predicates", Items: inputItems(denVocabGroupsPath, gotPreds)},
		)
	}

	verifyGroupedVocabDenConsumers(r, declared, denPreds)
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

func switchCaseConstValues(body *ast.BlockStmt, constVals map[string]string) ([]invariants.Item, bool) {
	var vals []invariants.Item
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		cc, ok := n.(*ast.CaseClause)
		if !ok || len(cc.List) == 0 {
			return true
		}
		found = true
		for _, expr := range cc.List {
			if v, ok := resolveConstOrLit(expr, constVals); ok {
				vals = append(vals, invariants.GoItem(vocabMemberKey(v), expr.Pos()))
			}
		}
		return true
	})
	if !found {
		return nil, false
	}
	return vals, true
}

func returnSliceConstValues(body *ast.BlockStmt, constVals map[string]string) (string, []invariants.Item, bool) {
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
		vals := make([]invariants.Item, 0, len(lit.Elts))
		for _, elt := range lit.Elts {
			if v, ok := resolveConstOrLit(elt, constVals); ok {
				vals = append(vals, invariants.GoItem(vocabMemberKey(v), elt.Pos()))
			}
		}
		return typeName, vals, true
	}
	return "", nil, false
}

func vocabMemberKey(v string) string {
	return strconv.Quote(v)
}

func vocabMemberItems(file string, members []string) []invariants.Item {
	keys := make([]string, len(members))
	for i, m := range members {
		keys[i] = vocabMemberKey(m)
	}
	return inputItems(file, keys)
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
