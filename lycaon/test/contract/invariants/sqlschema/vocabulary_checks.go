package sqlschema

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// valuesSource marks a schema value list whose vocabulary is a Go string type:
//
//	-- values:<module-relative dir>.<Type>
//	'a', 'b'
//
// Lists of vocabularies with a YAML definition sit between -- codegen:
// markers instead, and codegen-wire-enums writes them.
var valuesSource = regexp.MustCompile(`--\s*values:(\S+)\.(\w+)[ \t]*\n\s*((?:'[^']*'\s*,\s*)*'[^']*')`)

// Each schema value list marked with a Go vocabulary admits exactly the
// constants that type declares.
func enumColumnsMatchGo(r *invariants.Run) {
	text := r.Text(invariants.SchemaPath)
	marks := valuesSource.FindAllStringSubmatch(text, -1)
	if len(marks) == 0 {
		r.Report("%s marks no value list with its Go vocabulary", invariants.SchemaPath)
	}
	for _, m := range marks {
		dir, name := m[1], m[2]
		var listed []string
		for _, literal := range strings.Split(m[3], ",") {
			listed = append(listed, strings.Trim(strings.TrimSpace(literal), "'"))
		}
		declared := stringConstants(r, dir, name)
		if len(declared) == 0 {
			r.Report("values:%s.%s names no string type with constants", dir, name)
			continue
		}
		r.Diff("values:"+dir+"."+name, declared, listed)
	}
}

// stringConstants returns the sorted non-empty values of the constants of the
// named string type declared in the package at dir. An empty constant names
// an unset field, not a stored value.
func stringConstants(r *invariants.Run, dir, name string) []string {
	pkg := r.TypedPackage(dir)
	named, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		return nil
	}
	var out []string
	scope := pkg.Types.Scope()
	for _, ident := range scope.Names() {
		c, ok := scope.Lookup(ident).(*types.Const)
		if !ok || !types.Identical(c.Type(), named.Type()) || c.Val().Kind() != constant.String {
			continue
		}
		if value := constant.StringVal(c.Val()); value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	slices.Sort(out)
	return out
}

var (
	codegenRegion = regexp.MustCompile(`(?s)--\s*codegen:(\S+):start[^\n]*\n.*?--\s*codegen:(\S+):end`)
	markedList    = regexp.MustCompile(`--\s*values:\S+[ \t]*\n\s*(?:'[^']*'\s*,\s*)*'[^']*'`)
	columnList    = regexp.MustCompile(`([A-Za-z_][\w.]*)\s+(?:NOT\s+)?IN\s*\(\s*((?:'[^']*'\s*,\s*)*'[^']*')\s*\)`)
	vocabularyID  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// Every list of identifier values a SQL statement compares a column with comes
// from a declared vocabulary: a codegen region, or in the schema a Go-typed
// values: list. Statements live in the schema, in other .sql files and in Go
// string literals; migration steps are frozen and keep their literal lists. An
// empty value names an unset column and may stand beside the declared list.
func vocabularyListsHaveDeclaredSources(r *invariants.Run) {
	reportLiteralLists(r, invariants.SchemaPath, r.Text(invariants.SchemaPath))
	for _, f := range r.Tree("lycaon/internal", ".sql") {
		rel := path.Join("lycaon/internal", filepath.ToSlash(f.Rel))
		if rel != invariants.SchemaPath && !strings.Contains(rel, "/migrations/") {
			reportLiteralLists(r, rel, f.Text())
		}
	}
	statements := func(f *invariants.GoFile) bool {
		return !f.IsTest && !strings.HasSuffix(f.Rel, ".sql.go") && !strings.Contains(f.Rel, "/migrations/")
	}
	for _, f := range r.GoFiles(statements, "internal") {
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if text, err := strconv.Unquote(lit.Value); err == nil {
					reportLiteralLists(r, f.Site(lit.Pos()), text)
				}
			}
			return true
		})
	}
}

func reportLiteralLists(r *invariants.Run, source, sql string) {
	text := codegenRegion.ReplaceAllString(sql, "")
	text = markedList.ReplaceAllString(text, "")
	for _, m := range columnList.FindAllStringSubmatch(text, -1) {
		var declared []string
		for _, literal := range strings.Split(m[2], ",") {
			if value := strings.Trim(strings.TrimSpace(literal), "'"); value != "" {
				declared = append(declared, value)
			}
		}
		if len(declared) > 0 && !slices.ContainsFunc(declared, func(v string) bool { return !vocabularyID.MatchString(v) }) {
			r.Report("%s compares %s with a literal list (%s); declare it in a vocabulary and render it in a codegen region", source, m[1], strings.Join(declared, ", "))
		}
	}
}
