package sqlschema

import (
	"go/ast"
	"go/constant"
	"go/types"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

// valuesSource marks a schema value list whose vocabulary is a Go string type:
//
//	IN (
//	    -- values:<module-relative dir>.<Type>
//	    'a', 'b'
//	)
//
// Lists of vocabularies with a YAML definition sit between -- codegen:
// markers instead, and codegen-wire-enums writes them.
var valuesSource = regexp.MustCompile(`(?is)\bIN\s*\(([^)]*--\s*values:(\S+)\.(\w+)[^)]*)\)`)

// Each schema value list marked with a Go vocabulary admits exactly the
// constants that type declares.
func enumColumnsMatchGo(r *invariants.Run) {
	text := r.Text(invariants.SchemaPath)
	marks := valuesSource.FindAllStringSubmatchIndex(text, -1)
	r.Expect(len(marks), "schema value lists marked with their Go vocabulary")
	for i, m := range marks {
		name := text[m[4]:m[5]] + "." + text[m[6]:m[7]]
		listed := snib.Side{Name: "schema list values:" + name}
		body := text[m[2]:m[3]]
		// Strip SQL line comments while preserving offsets by blanking comment bytes.
		clean := blankLineComments(body)
		for _, q := range quotedValue.FindAllStringSubmatchIndex(clean, -1) {
			if q[2] == q[3] {
				continue // the unset field, which stringConstants leaves out too
			}
			at := m[2] + q[2]
			listed.Items = append(listed.Items, snib.InputItem(invariants.TextSite(invariants.SchemaPath, text, at, text[at:m[2]+q[3]])))
		}
		declared := stringConstants(r, text[m[4]:m[5]], text[m[6]:m[7]])
		if len(declared) == 0 {
			r.ReportInput(invariants.TextSite(invariants.SchemaPath, text, m[0], name), invariants.ID{Call: "check", Finding: "violation", Key: name}, "values:%s names no string type with constants", name)
			continue
		}
		r.ExactCoverage("values_"+strconv.Itoa(i), snib.Side{Name: name, Items: declared}, listed)
	}
}

func blankLineComments(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] == '-' && i+1 < len(b) && b[i+1] == '-' {
			for i < len(b) && b[i] != '\n' {
				b[i] = ' '
				i++
			}
		}
	}
	return string(b)
}

var quotedValue = regexp.MustCompile(`'([^']*)'`)

// stringConstants returns the non-empty values of the constants of the named
// string type declared in the package at dir. An empty constant names an
// unset field, not a stored value.
func stringConstants(r *invariants.Run, dir, name string) []snib.Item {
	pkg := r.TypedPackage(dir)
	scope := pkg.Types.Scope()
	named, ok := scope.Lookup(name).(*types.TypeName)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []snib.Item
	for _, ident := range scope.Names() {
		c, ok := scope.Lookup(ident).(*types.Const)
		if !ok || !types.Identical(c.Type(), named.Type()) || c.Val().Kind() != constant.String {
			continue
		}
		if value := constant.StringVal(c.Val()); value != "" && !seen[value] {
			seen[value] = true
			out = append(out, snib.GoItem(value, c.Pos()))
		}
	}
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
	const message = "compares %s with a literal list (%s); declare it in a vocabulary and render it in a codegen region"
	sqlFile := func(rel, text string, allowMarked bool) {
		for _, list := range literalLists(text, allowMarked) {
			r.ReportInput(invariants.TextSite(rel, text, list.offset, rel+":"+list.column), invariants.ID{Call: "check", Finding: "violation", Key: rel + ":" + list.column}, message, list.column, strings.Join(list.values, ", "))
		}
	}
	sqlFile(invariants.SchemaPath, r.Text(invariants.SchemaPath), true)
	for _, f := range r.Tree("lycaon", ".sql") {
		root, _, _ := strings.Cut(f.Rel, "/")
		if !slices.Contains(invariants.Source, root) {
			continue
		}
		rel := path.Join("lycaon", f.Rel)
		if rel != invariants.SchemaPath && !strings.Contains(rel, "/migrations/") {
			sqlFile(rel, f.Text(), false)
		}
	}
	statements := func(f *invariants.GoFile) bool {
		return !f.IsTest && !strings.HasSuffix(f.Rel, ".sql.go") && !strings.Contains(f.Rel, "/migrations/")
	}
	for _, f := range r.GoFiles(statements, invariants.Source...) {
		invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, text string) {
			for _, list := range literalLists(text, false) {
				r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos()) + ":" + list.column}, message, list.column, strings.Join(list.values, ", "))
			}
		})
	}
}

// literalList is one IN list whose values are written out in place.
type literalList struct {
	column string
	values []string
	offset int
}

func literalLists(sql string, allowMarked bool) []literalList {
	text := blankMatches(codegenRegion, sql)
	if allowMarked {
		text = blankMatches(markedList, text)
	}
	text = blankSQLLineComments(text)
	var out []literalList
	for _, m := range columnList.FindAllStringSubmatchIndex(text, -1) {
		var declared []string
		for _, literal := range quotedValue.FindAllStringSubmatch(text[m[4]:m[5]], -1) {
			if literal[1] != "" {
				declared = append(declared, literal[1])
			}
		}
		if len(declared) > 0 && !slices.ContainsFunc(declared, func(v string) bool { return !vocabularyID.MatchString(v) }) {
			out = append(out, literalList{text[m[2]:m[3]], declared, m[2]})
		}
	}
	return out
}

// blankMatches replaces each match with spaces so offsets still locate the
// source text.
func blankMatches(re *regexp.Regexp, text string) string {
	return re.ReplaceAllStringFunc(text, func(match string) string {
		return strings.Map(func(c rune) rune {
			if c == '\n' {
				return c
			}
			return ' '
		}, match)
	})
}

// blankSQLLineComments blanks SQL -- line comments outside single-quoted
// literals, double-quoted identifiers, and /* ... */ block comments.
func blankSQLLineComments(sql string) string {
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
				for i < len(sql) && sql[i] != '\n' {
					out.WriteByte(' ')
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
