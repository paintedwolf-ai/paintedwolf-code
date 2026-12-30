package schema

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation/relationtest"
)

// Markdown describes logical relations, including the catalog namespace.
// It requires no provider, project roots or initialized workspace.
func Markdown() (string, error) {
	objects, err := Objects()
	if err != nil {
		return "", err
	}
	records, err := Records()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Workspace SQLite schema v%d\n\nDDL SHA-256 %x\n\n", Version, sha256.Sum256([]byte(Reference())))
	b.WriteString("Generated from [schema.sql](schema.sql). From the repository root run `UPDATE_WORKSPACE_SCHEMA=1 go -C lycaon test -count=1 -run ^TestGeneratedReference$ ./internal/howl/schema` to regenerate this reference.\n\n")
	b.WriteString("Graph relations are read-only virtual tables. Their logical indexes describe planner lookups. SQLite reports virtual declarations in sqlite_master and omits physical graph indexes. Use .schema for the logical declarations.\n\n")
	b.WriteString("A graph read requires access to every referenced root. Coverage applies to projected columns and to columns used only by filters or ordering. An unknown call result use affects calls.returned and calls.result_use. Check coverage and diagnostics before interpreting an empty result.\n\n")
	b.WriteString("The catalog lists visible tables and views, their sources, coverage and freshness. A saved table reflects a past observation. A view reads live data and reports unevaluated coverage until it runs.\n\n")
	b.WriteString("Record relations are read-only virtual tables over host records, one per entry in the relation catalog. The git relations live in each root database. The relations headed records. live in the main schema of the records database. A HIDDEN column is a table-valued argument.\n")
	for _, o := range append(objects, records...) {
		fmt.Fprintf(&b, "\n## %s\n\n```sql\n%s;\n```\n", o.Qualified(), o.SQL)
		if o.Qualified() == "package_evidence" {
			b.WriteString("\nPackage rows describe declarations in one authorized snapshot. A static named ES module import with an exact scoped npm dependency and a direct named function export at the declared entry point supply independent source and manifest witnesses. Match only across authorized roots with a unique package identity. An absent row, an ambiguous package or incomplete coverage cannot disprove a dependency. A Go require row pairs a static module-root import and a direct exact go.mod requirement. It has an empty member and supplies no local exporter version. Omitted or inaccessible manifests provide no proof. This does not inspect installed artifacts or establish runtime dispatch.\n\n```sql\nSELECT i.path, i.line, e.path, e.line, i.package_name, i.version, i.member\nFROM main.package_evidence i JOIN peer.package_evidence e\n  USING (ecosystem, package_name, version, member)\nWHERE i.role='import' AND e.role='export';\n```\n")
		}
		if o.Qualified() == "unresolved_calls" {
			b.WriteString("\nEvery call site without a unique proven callee is listed here instead of in calls, with exactly one reason. When an incomplete read of calls leaves sites out, its diagnostic ends with `unresolved_calls=N`, the number of such sites in the statement's path and caller scope.\n\n| reason | meaning |\n|---|---|\n")
			for _, r := range relationtest.UnresolvedReasons() {
				fmt.Fprintf(&b, "| `%s` | %s |\n", r.Name, r.Meaning)
			}
		}
		if o.Qualified() == "diagnostics" {
			b.WriteString("\nWhen an incomplete read leaves files out at the resource limit, its diagnostic ends with `resource_limit_files=N`, the number of such files in the statement's scope. A statement filtered by `path LIKE 'dir/%'` analyzes only the files under dir.\n")
		}
		if o.Qualified() == "changes" {
			b.WriteString("\nA modified declaration can carry a `documentation_only` diagnostic. This marks a substitution of ordinary prose in existing Go or Python line comments, with every intervening byte and delimiter unchanged. The location identifies the first changed comment. The comparison remains `modified` and the prose substitution supplies no changed value seed. This observation makes no runtime equivalence claim. Directives, strings, cgo preambles, malformed syntax and unsupported changes receive no such classification. A missing diagnostic says nothing about behavior.\n\n```sql\nSELECT x.path, x.name, d.line, d.col\nFROM changes x JOIN diagnostics d ON x.change_id=d.entity_id\nWHERE d.stage='comparison' AND d.relation='changes'\n  AND d.reason='documentation_only';\n```\n")
		}
		if o.Qualified() == "scan_runs" {
			b.WriteString("\n`coverage_state` is `NULL` while the scan has not ended.\n")
		}
	}
	return b.String(), nil
}
