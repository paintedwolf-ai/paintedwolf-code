package main

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/schema"
)

// reference describes the logical relations, including the catalog namespace.
func reference(reasons vocabulary) (string, error) {
	objects, err := schema.Objects()
	if err != nil {
		return "", err
	}
	records, err := schema.Records()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	sum := sha256.Sum256([]byte(schema.Reference()))
	fmt.Fprintf(&b, "# Workspace SQLite schema v%d\n\nDDL SHA-256 %x\n\n", schema.Version, sum)
	b.WriteString("Generated from [schema.sql](schema.sql). Run `./task codegen:workspace-schema` to regenerate this reference.\n\n")
	b.WriteString("Graph relations are read-only virtual tables. Their logical indexes describe planner lookups. SQLite reports virtual declarations in sqlite_master and omits physical graph indexes. Use .schema for the logical declarations.\n\n")
	b.WriteString("A graph read requires access to every referenced root. A statement ends with status 3 when something that was left out or could not be resolved may belong to its answer. An empty result without status 3 means that nothing matches. A statement narrows this when it reads one table and joins its conditions with AND: an equality on path, a path prefix, and in calls also an equality on caller_id, callee or callee_id. In every other statement, everything that was left out counts. Coverage describes each file and relation as a whole, so an incomplete row there does not by itself make an answer incomplete. Columns used only by filters or ordering count like projected ones. An unknown call result use affects calls.returned and calls.result_use.\n\n")
	b.WriteString("The catalog lists visible tables and views, their sources, coverage and freshness. A saved table reflects a past observation. A view reads live data and reports unevaluated coverage until it runs.\n\n")
	b.WriteString("Record relations are read-only virtual tables over host records, one per entry in the relation catalog. The git relations live in each root database. The relations headed records. live in the main schema of the records database. A HIDDEN column is a table-valued argument.\n")
	for _, o := range append(objects, records...) {
		fmt.Fprintf(&b, "\n## %s\n\n```sql\n%s;\n```\n", o.Qualified(), o.SQL)
		if o.Qualified() == "packages" {
			b.WriteString("\nOne row for each package that a manifest declares or requires, with the version as the manifest writes it. local_path is set when the package is taken from a directory. capabilities says for which languages manifests are read.\n")
		}
		if o.Qualified() == "exports" {
			b.WriteString("\nOne row for each name that other projects can import, under the module path they write. package_id is the declaring row of packages. definition_id is NULL when the name does not stand for one declaration of this project. path and line then give the statement that exports it. package_name is the name in the package clause of a Go package, which an import without an alias goes by. An npm package without an exports field has only its main module here.\n")
		}
		if o.Qualified() == "imports" {
			b.WriteString("\nmodule is the imported module and name the imported member, empty when the module itself is imported. For Go, JavaScript and TypeScript, module is the text of the import. For other languages its parts are joined by dots, and in Rust and Cairo a path into another package begins with the name of that package. local_name is the name the import has in its file. It is NULL when the import binds none, and for a Go import without an alias whose package is not in this project. package_id is the requires row of packages that decides the import.\n")
		}
		if o.Qualified() == "unresolved_calls" {
			b.WriteString("\nA call through an import has its import_id, and in member the name it reaches in the imported module. A Go import without an alias takes its name from the package it imports. When that package is not in this project, import_id is NULL and qualifier has the name written in the call. It belongs to the import with a NULL local_name, in the same file, whose exports have that package_name in the project that declares them.\n")
			b.WriteString("\nEvery call site without a unique proven callee is listed here instead of in calls, with exactly one reason. When an incomplete read of calls leaves sites out, its diagnostic ends with `unresolved_calls=N`, the number of such sites that may belong to the statement's answer.\n\n")
			for _, r := range reasons.Values {
				fmt.Fprintf(&b, "- `%s` %s\n", r.ID, strings.TrimSpace(r.Comment))
			}
		}
		if o.Qualified() == "diagnostics" {
			b.WriteString("\nWhen an incomplete read leaves files out at the resource limit, its diagnostic ends with `resource_limit_files=N`, the number of such files in the statement's scope. A statement filtered by `path LIKE 'dir/%'` analyzes only the files under dir.\n")
		}
		if o.Qualified() == "changes" {
			b.WriteString("\nA modified declaration can carry a `documentation_only` diagnostic. This marks a substitution of ordinary prose in existing Go or Python line comments, with every intervening byte and delimiter unchanged. The location identifies the first changed comment. The comparison remains `modified` and the prose substitution supplies no changed value seed. This observation makes no runtime equivalence claim. Directives, strings, cgo preambles, malformed syntax and unsupported changes receive no such classification. A missing diagnostic says nothing about behavior.\n\n```sql\nSELECT x.path, x.name, d.line, d.col\nFROM changes x JOIN diagnostics d ON x.change_id=d.entity_id\nWHERE d.stage='comparison' AND d.relation='changes'\n  AND d.reason='documentation_only';\n```\n")
		}
	}
	return b.String(), nil
}
