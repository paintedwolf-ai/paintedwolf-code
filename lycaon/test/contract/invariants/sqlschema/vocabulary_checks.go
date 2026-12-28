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

// valuesHeader parses a schema value-list marker comment body after "--":
//
//	-- values:<module-relative dir>.<Type>
//
// Lists of vocabularies with a YAML definition sit between -- codegen:
// markers instead, and codegen-wire-enums writes them.
var (
	valuesAny    = regexp.MustCompile(`^\s*values:(.*)$`)
	valuesHeader = regexp.MustCompile(`^\s*values:([A-Za-z0-9_./-]+)\.(\w+)\s*$`)
)

type schemaValueMark struct {
	dir       string
	typeName  string
	raw       string
	malformed bool
	literals  []string
	openIdx   int
	closeIdx  int
}

// Each schema value list marked with a Go vocabulary admits exactly the
// constants that type declares.
func enumColumnsMatchGo(r *invariants.Run) {
	text := r.Text(invariants.SchemaPath)
	marks := scanSchemaValueMarks(text)
	if len(marks) == 0 {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s marks no value list with its Go vocabulary", invariants.SchemaPath)
		return
	}
	for i, m := range marks {
		if m.malformed {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s has malformed values marker %q", invariants.SchemaPath, strings.TrimSpace(m.raw))
			continue
		}
		var listed []invariants.Item
		for _, literal := range m.literals {
			if literal == "" {
				continue
			}
			listed = append(listed, invariants.InputItem(invariants.InputSite{File: invariants.SchemaPath, Key: literal}))
		}
		declItems := stringConstantItems(r, m.dir, m.typeName)
		if len(declItems) == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "values:%s.%s names no string type with constants", m.dir, m.typeName)
			continue
		}
		r.ExactCoverage("values_"+strconv.Itoa(i),
			invariants.Side{Name: "Go " + m.dir + "." + m.typeName, Items: declItems},
			invariants.Side{Name: "schema.sql values:" + m.dir + "." + m.typeName, Items: listed},
		)
	}
}

// scanSchemaValueMarks finds every SQL line comment starting with "values:"
// outside quoted literals and block comments, and extracts the full enclosing
// parenthesized value list for each valid marker.
func scanSchemaValueMarks(sql string) []schemaValueMark {
	var marks []schemaValueMark
	var parens []int
	for i := 0; i < len(sql); {
		switch sql[i] {
		case '\'', '"':
			i = skipSQLQuoted(sql, i)
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				i = skipSQLBlockComment(sql, i)
				continue
			}
			i++
		case '(':
			parens = append(parens, i)
			i++
		case ')':
			if len(parens) > 0 {
				parens = parens[:len(parens)-1]
			}
			i++
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				end := i + 2
				for end < len(sql) && sql[end] != '\n' {
					end++
				}
				body := sql[i+2 : end]
				if valuesAny.MatchString(body) {
					marks = append(marks, parseSchemaValueMark(sql, body, parens))
				}
				i = end
				continue
			}
			i++
		default:
			i++
		}
	}
	return marks
}

func parseSchemaValueMark(sql, body string, parens []int) schemaValueMark {
	hdr := valuesHeader.FindStringSubmatch(body)
	if hdr == nil || len(parens) == 0 {
		return schemaValueMark{raw: body, malformed: true}
	}
	openIdx := parens[len(parens)-1]
	closeIdx, literals, ok := extractParenStringList(sql, openIdx)
	if !ok || len(literals) == 0 {
		return schemaValueMark{raw: body, malformed: true}
	}
	return schemaValueMark{
		dir:      hdr[1],
		typeName: hdr[2],
		raw:      body,
		literals: literals,
		openIdx:  openIdx,
		closeIdx: closeIdx,
	}
}

func extractParenStringList(sql string, openIdx int) (closeIdx int, literals []string, ok bool) {
	depth := 0
	for i := openIdx; i < len(sql); {
		switch sql[i] {
		case '(':
			depth++
			if depth > 1 {
				return 0, nil, false
			}
			i++
		case ')':
			depth--
			if depth == 0 {
				return i, literals, true
			}
			i++
		case '\'':
			val, next, closed := readSQLSingleQuoted(sql, i)
			if !closed {
				return 0, nil, false
			}
			literals = append(literals, val)
			i = next
		case '"':
			return 0, nil, false
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				i = skipSQLBlockComment(sql, i)
				continue
			}
			return 0, nil, false
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				i += 2
				for i < len(sql) && sql[i] != '\n' {
					i++
				}
				continue
			}
			return 0, nil, false
		case ',', ' ', '\t', '\r', '\n':
			i++
		default:
			return 0, nil, false
		}
	}
	return 0, nil, false
}

func skipSQLQuoted(sql string, start int) int {
	quote := sql[start]
	i := start + 1
	for i < len(sql) {
		if sql[i] == quote {
			i++
			if i < len(sql) && sql[i] == quote {
				i++
				continue
			}
			break
		}
		i++
	}
	return i
}

func readSQLSingleQuoted(sql string, start int) (string, int, bool) {
	var b strings.Builder
	i := start + 1
	for i < len(sql) {
		if sql[i] == '\'' {
			i++
			if i < len(sql) && sql[i] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return b.String(), i, true
		}
		b.WriteByte(sql[i])
		i++
	}
	return "", i, false
}

func skipSQLBlockComment(sql string, start int) int {
	i := start + 2
	for i < len(sql) {
		if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
			return i + 2
		}
		i++
	}
	return i
}

// stringConstantItems returns located GoItems for the non-empty values of the
// constants of the named string type declared in the package at dir. An empty
// constant names an unset field, not a stored value.
func stringConstantItems(r *invariants.Run, dir, name string) []invariants.Item {
	pkg := r.TypedPackage(dir)
	named, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		return nil
	}
	target := types.Unalias(named.Type())
	seen := map[string]bool{}
	var out []invariants.Item
	scope := pkg.Types.Scope()
	for _, ident := range scope.Names() {
		c, ok := scope.Lookup(ident).(*types.Const)
		if !ok || !types.Identical(types.Unalias(c.Type()), target) || c.Val().Kind() != constant.String {
			continue
		}
		if value := constant.StringVal(c.Val()); value != "" && !seen[value] {
			seen[value] = true
			out = append(out, invariants.GoItem(value, c.Pos()))
		}
	}
	return out
}

var (
	codegenRegion = regexp.MustCompile(`(?s)--\s*codegen:(\S+):start[^\n]*\n.*?--\s*codegen:(\S+):end`)
	columnList    = regexp.MustCompile(`([A-Za-z_][\w.]*)\s+(?i:(?:NOT\s+)?IN)\s*\(\s*((?:'[^']*'\s*,\s*)*'[^']*')\s*\)`)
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
		text = stripMarkedParenLists(text)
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

func stripMarkedParenLists(sql string) string {
	marks := scanSchemaValueMarks(sql)
	if len(marks) == 0 {
		return sql
	}
	var out strings.Builder
	out.Grow(len(sql))
	cursor := 0
	for _, m := range marks {
		if m.malformed || m.openIdx < cursor {
			continue
		}
		out.WriteString(sql[cursor : m.openIdx+1])
		cursor = m.closeIdx
	}
	out.WriteString(sql[cursor:])
	return out.String()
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
