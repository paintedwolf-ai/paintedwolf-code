package specsync

import (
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
	"github.com/paintedwolf-ai/snib"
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
	Values    []vocabValue      `yaml:"values"`
	file      string
}

type vocabValue struct {
	ID     string   `yaml:"id"`
	Groups []string `yaml:"groups"`
	line   int
}

func (v *vocabValue) UnmarshalYAML(node *yaml.Node) error {
	type plain vocabValue
	v.line = node.Line
	return node.Decode((*plain)(v))
}

// members is the declared side of one group, each value at its own line. An
// empty group names the whole vocabulary.
func (d groupedVocabDecl) members(name, group string) snib.Side {
	side := snib.Side{Name: name, AllowEmptyReason: "a declared group can have no members"}
	for _, v := range d.Values {
		if group == "" || slices.Contains(v.Groups, group) {
			side.Items = append(side.Items, snib.InputItem(snib.InputSite{File: d.file, Line: v.line, Key: memberKey(v.ID)}))
		}
	}
	return side
}

// memberKey encodes every value injectively so empty, whitespace, and
// lookalike literals remain distinct at the ExactCoverage boundary.
func memberKey(id string) string {
	return strconv.Quote(id)
}

func callIdent(parts ...string) string {
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteByte('_')
		}
		for _, r := range strings.ToLower(part) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
	}
	return b.String()
}

func (d groupedVocabDecl) groupNames() []string { return sortedMapKeys(d.Groups) }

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
					r.ReportInput(snib.InputSite{File: rel, Line: v.line, Key: memberKey(v.ID) + "." + g}, invariants.ID{Call: "check", Finding: "violation", Key: memberKey(v.ID) + "." + g}, "%s: value %q references undeclared group %q", rel, v.ID, g)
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

		pkgPos := pkg.Syntax()[0].Package
		var wantTypes []snib.Item
		for _, doc := range byPkg[dir] {
			wantTypes = append(wantTypes, snib.InputItem(snib.InputSite{File: doc.file, Line: 1, Key: doc.goTypeName()}))
		}
		declaredTypes := snib.Side{Name: dir + " declared grouped types", Items: wantTypes}
		r.ExactCoverage(callIdent("go_grouped_pred_types", dir), declaredTypes, invariants.SetAt(dir+" Go group predicates", pkgPos, sortedMapKeys(goPreds)))
		r.ExactCoverage(callIdent("go_grouped_slice_types", dir), declaredTypes, invariants.SetAt(dir+" Go group slices", pkgPos, sortedMapKeys(goSlices)))

		for _, doc := range byPkg[dir] {
			typeName := doc.goTypeName()
			byPascal := map[string]string{}
			for g := range doc.Groups {
				pg := toPascal(g)
				byPascal[pg] = g
				wantGoFuncs[pkgPath][typeName+".Is"+pg] = true
				wantGoFuncs[pkgPath][typeName+pg+"Values"] = true
			}
			wantGroups := map[string][]string{}
			for pg, g := range byPascal {
				for _, v := range doc.Values {
					if slices.Contains(v.Groups, g) {
						wantGroups[pg] = append(wantGroups[pg], v.ID)
					}
				}
				slices.Sort(wantGroups[pg])
			}
			obj, ok := pkg.Types.Scope().Lookup(typeName).(*types.TypeName)
			if !ok {
				r.Fatalf("%s declares no %s", dir, typeName)
			}
			groups[types.Unalias(obj.Type())] = wantGroups

			names := invariants.SetIn(doc.Name+" declared groups", doc.file, 1, sortedMapKeys(byPascal))
			for what, got := range map[string]map[string]goGroup{"predicates": goPreds[typeName], "slices": goSlices[typeName]} {
				r.ExactCoverage(callIdent("go_group_"+what, dir, doc.Name), names, invariants.SetAt(doc.Name+" Go group "+what, obj.Pos(), sortedMapKeys(got)))
				for _, pg := range sortedMapKeys(byPascal) {
					if group, ok := got[pg]; ok {
						members := make([]string, len(group.values))
						for i, value := range group.values {
							members[i] = memberKey(value)
						}
						side := invariants.SetAt(doc.Name+" "+pg+" Go "+what, group.pos, members)
						side.AllowEmptyReason = "a declared group can have no members"
						r.ExactCoverage(callIdent("go_group_"+what+"_members", dir, doc.Name, pg), doc.members(doc.Name+"."+byPascal[pg], byPascal[pg]), side)
					}
				}
			}
		}
	}

	verifyGroupedVocabGoConsumers(r, wantGoFuncs, groups)
}

// goGroup is the membership one generated Go helper returns.
type goGroup struct {
	values []string
	pos    token.Pos
}

func collectGeneratedGoGroups(pkg *invariants.TypedPackage, constVals map[string]string) (preds, sliceFns map[string]map[string]goGroup) {
	preds = map[string]map[string]goGroup{}
	sliceFns = map[string]map[string]goGroup{}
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
							preds[recvName] = map[string]goGroup{}
						}
						preds[recvName][group] = goGroup{vals, fn.Pos()}
					}
				}
			}
			if fn.Recv == nil && strings.HasSuffix(fn.Name.Name, "Values") && !strings.HasPrefix(fn.Name.Name, "All") {
				if typeName, vals, ok := returnSliceConstValues(fn.Body, constVals); ok {
					group := strings.TrimSuffix(strings.TrimPrefix(fn.Name.Name, typeName), "Values")
					if typeName != "" && group != "" {
						if sliceFns[typeName] == nil {
							sliceFns[typeName] = map[string]goGroup{}
						}
						sliceFns[typeName][group] = goGroup{vals, fn.Pos()}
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

	denTables := map[string]map[string]denGroups{} // SCREAMING_NAME -> member
	tableLines := map[string]int{}
	denPreds := map[string]int{} // exported function names by line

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
						tableLines[strings.TrimSuffix(constName, "_GROUPS")] = int(node.StartPoint().Row) + 1
					}
				}
			}
		case "function_declaration":
			if nameNode := node.ChildByFieldName("name", lang); nameNode != nil {
				denPreds[nameNode.Text(src)] = int(node.StartPoint().Row) + 1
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
	wantTables := snib.Side{Name: "declared grouped vocabularies"}
	for _, key := range sortedMapKeys(wantByConst) {
		wantTables.Items = append(wantTables.Items, snib.InputItem(snib.InputSite{File: wantByConst[key].file, Line: 1, Key: key}))
	}
	gotTables := snib.Side{Name: "Den group tables"}
	for _, key := range sortedMapKeys(denTables) {
		gotTables.Items = append(gotTables.Items, snib.InputItem(snib.InputSite{File: denVocabGroupsPath, Line: tableLines[key], Key: key}))
	}
	r.ExactCoverage("den_vocab_group_tables", wantTables, gotTables)

	for _, constKey := range sortedMapKeys(wantByConst) {
		doc := wantByConst[constKey]
		gotTable, ok := denTables[constKey]
		if !ok {
			continue
		}
		gotMembers := snib.Side{Name: doc.Name + " Den table"}
		for _, member := range sortedMapKeys(gotTable) {
			gotMembers.Items = append(gotMembers.Items, snib.InputItem(snib.InputSite{File: denVocabGroupsPath, Line: gotTable[member].line, Key: memberKey(member)}))
		}
		r.ExactCoverage(callIdent("den_table_members", doc.Name), doc.members(doc.Name+" declared values", ""), gotMembers)
		for _, v := range doc.Values {
			got, exists := gotTable[v.ID]
			if !exists {
				continue
			}
			want := invariants.SetIn(doc.Name+"["+v.ID+"] declared groups", doc.file, v.line, v.Groups)
			have := invariants.SetIn(doc.Name+"["+v.ID+"] Den groups", denVocabGroupsPath, got.line, got.names)
			want.AllowEmptyReason = "a value can belong to no group"
			have.AllowEmptyReason = want.AllowEmptyReason
			r.ExactCoverage(callIdent("den_member_groups", doc.Name, v.ID), want, have)
		}
		prefix := "is" + doc.Name
		wantPreds := make([]string, 0, len(doc.Groups))
		for _, g := range doc.groupNames() {
			wantPreds = append(wantPreds, prefix+toPascal(g))
		}
		gotPreds := snib.Side{Name: doc.Name + " Den group predicates"}
		for _, fn := range sortedMapKeys(denPreds) {
			if strings.HasPrefix(fn, prefix) && fn != prefix {
				gotPreds.Items = append(gotPreds.Items, snib.InputItem(snib.InputSite{File: denVocabGroupsPath, Line: denPreds[fn], Key: fn}))
			}
		}
		r.ExactCoverage(callIdent("den_group_preds", doc.Name), invariants.SetIn(doc.Name+" declared predicates", doc.file, 1, wantPreds), gotPreds)
	}

	verifyGroupedVocabDenConsumers(r, declared, denPreds)
}

// denGroups is one member's row in a generated Den group table.
type denGroups struct {
	names []string
	line  int
}

func parseDenGroupTable(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (map[string]denGroups, bool) {
	obj := findFirstNode(node, lang, "object")
	if obj == nil {
		return nil, false
	}
	out := map[string]denGroups{}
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
		out[member] = denGroups{groups, int(child.StartPoint().Row) + 1}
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
		if !ok || len(cc.List) == 0 || !returnsTrue(cc.Body) {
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

// returnsTrue reports whether a case answers yes; only those values are members.
func returnsTrue(body []ast.Stmt) bool {
	if len(body) != 1 {
		return false
	}
	ret, ok := body[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && identName(ret.Results[0]) == "true"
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
