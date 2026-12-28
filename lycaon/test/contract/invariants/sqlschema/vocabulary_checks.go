package sqlschema

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path"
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
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s marks no value list with its Go vocabulary", invariants.SchemaPath)
	}
	for i, m := range marks {
		dir, name := m[1], m[2]
		var listed []invariants.Item
		for _, literal := range strings.Split(m[3], ",") {
			listed = append(listed, invariants.InputItem(invariants.InputSite{File: invariants.SchemaPath, Key: strings.Trim(strings.TrimSpace(literal), "'")}))
		}
		declared := stringConstants(r, dir, name)
		if len(declared) == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "values:%s.%s names no string type with constants", dir, name)
			continue
		}
		declItems := make([]invariants.Item, 0, len(declared))
		for _, v := range declared {
			declItems = append(declItems, invariants.InputItem(invariants.InputSite{File: "lycaon/" + dir, Key: v}))
		}
		r.ExactCoverage("values_"+strconv.Itoa(i),
			invariants.Side{Name: "Go " + dir + "." + name, Items: declItems},
			invariants.Side{Name: "schema.sql values:" + dir + "." + name, Items: listed},
		)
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

// Check literal IN lists in SQL and Go source. Frozen migrations retain
// their original lists and the empty string denotes an unset column.
func vocabularyListsHaveDeclaredSources(r *invariants.Run) {
	reportLiteralLists(r, invariants.SchemaPath, r.Text(invariants.SchemaPath), true)
	for _, f := range r.Tree("lycaon", ".sql") {
		root, _, _ := strings.Cut(f.Rel, "/")
		if !slices.Contains(invariants.Source, root) {
			continue
		}
		rel := path.Join("lycaon", f.Rel)
		if rel != invariants.SchemaPath && !strings.Contains(rel, "/migrations/") {
			reportLiteralLists(r, rel, f.Text(), false)
		}
	}
	statements := func(f *invariants.GoFile) bool {
		return !f.IsTest && !strings.HasSuffix(f.Rel, ".sql.go") && !strings.Contains(f.Rel, "/migrations/")
	}
	for _, f := range r.GoFiles(statements, invariants.Source...) {
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if text, err := strconv.Unquote(lit.Value); err == nil {
					reportLiteralLists(r, f.Site(lit.Pos()), text, false)
				}
			}
			return true
		})
	}
}

func reportLiteralLists(r *invariants.Run, source, sql string, allowMarked bool) {
	text := codegenRegion.ReplaceAllString(sql, "")
	if allowMarked {
		text = markedList.ReplaceAllString(text, "")
	}
	text = stripSQLLineComments(text)
	for _, m := range columnList.FindAllStringSubmatch(text, -1) {
		var declared []string
		for _, literal := range strings.Split(m[2], ",") {
			if value := strings.Trim(strings.TrimSpace(literal), "'"); value != "" {
				declared = append(declared, value)
			}
		}
		if len(declared) > 0 && !slices.ContainsFunc(declared, func(v string) bool { return !vocabularyID.MatchString(v) }) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s compares %s with a literal list (%s); declare it in a vocabulary and render it in a codegen region", source, m[1], strings.Join(declared, ", "))
		}
	}
}

// stripSQLLineComments removes SQL -- line comments outside single-quoted
// literals, double-quoted identifiers, and /* ... */ block comments.
func stripSQLLineComments(sql string) string {
	var out strings.Builder
	out.Grow(len(sql))
	for i := 0; i < len(sql); {
		switch sql[i] {
		case '\'', '"':
			quote := sql[i]
			out.WriteByte(quote)
			i++
			for i < len(sql) {
				out.WriteByte(sql[i])
				if sql[i] == quote {
					i++
					if i < len(sql) && sql[i] == quote {
						out.WriteByte(quote)
						i++
						continue
					}
					break
				}
				i++
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				out.WriteString("/*")
				i += 2
				for i < len(sql) {
					if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
						out.WriteString("*/")
						i += 2
						break
					}
					out.WriteByte(sql[i])
					i++
				}
				continue
			}
			out.WriteByte(sql[i])
			i++
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				i += 2
				for i < len(sql) && sql[i] != '\n' {
					i++
				}
				continue
			}
			out.WriteByte(sql[i])
			i++
		default:
			out.WriteByte(sql[i])
			i++
		}
	}
	return out.String()
}
