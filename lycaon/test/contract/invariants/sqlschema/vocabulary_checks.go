package sqlschema

import (
	"go/constant"
	"go/types"
	"regexp"
	"slices"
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

// requiredGoValueMarks pairs each Go-typed enum column table with the
// -- values: marker it must keep until vocabulary-lists-have-declared-sources
// enforces every unmarked SQL literal list globally.
var requiredGoValueMarks = []struct {
	table  string
	source string
}{
	{table: "sessions", source: "pkg/api.SessionPosture"},
	{table: "worker_jobs", source: "pkg/api.ExecutionTarget"},
	{table: "worker_jobs", source: "pkg/api.SpawnReason"},
	{table: "code_scans", source: "pkg/api.CodeScanStatus"},
}

// Each schema value list marked with a Go vocabulary admits exactly the
// constants that type declares.
func enumColumnsMatchGo(r *invariants.Run) {
	text := r.Text(invariants.SchemaPath)
	marks := valuesSource.FindAllStringSubmatch(text, -1)
	if len(marks) == 0 {
		r.Report("%s marks no value list with its Go vocabulary", invariants.SchemaPath)
	}
	seen := make(map[string]bool, len(marks))
	for _, m := range marks {
		dir, name := m[1], m[2]
		seen[dir+"."+name] = true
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
	for _, req := range requiredGoValueMarks {
		if hasTableDefinition(text, req.table) && !seen[req.source] {
			r.Report("%s table %s is missing -- values:%s", invariants.SchemaPath, req.table, req.source)
		}
	}
}

func hasTableDefinition(schemaSQL, table string) bool {
	return regexp.MustCompile(`(?i)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + regexp.QuoteMeta(table) + `\b`).MatchString(schemaSQL)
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
