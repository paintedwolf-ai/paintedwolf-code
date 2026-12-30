package sourceparse

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// projectPair is a project and others that it may use: the one it means, and
// some that share a package name or export names with that one.
type projectPair struct {
	uses   workspace
	means  workspace
	others []workspace
	// links are the calls into the package, as "path:line version member path".
	links []string
}

func projectPairs() map[string]projectPair {
	const price = "export function price() {}\nexport const string = () => 1;\n"
	const goPrice = "package coin\n\nfunc Price() {}\n\nfunc hidden() {}\n"
	return map[string]projectPair{
		"npm": {
			uses: workspace{
				"package.json":          "{\n  \"name\": \"shop\",\n  \"dependencies\": {\n    \"till\": \"^9.0.0\"\n  }\n}\n",
				"apps/web/package.json": "{\"name\": \"web\",\n \"dependencies\": {\"till\": \"^2.1.0\"}}\n",
				"apps/web/main.ts":      "import { price as cost } from 'till';\nimport * as t from 'till/more';\nimport { price } from './own';\ncost();\nt.string();\nprice();\n",
				"apps/web/own.ts":       price,
			},
			means: workspace{
				"packages/till/package.json":  `{"name": "till", "version": "2.1.4", "exports": {".": "./src/index.ts", "./more": "./dist/more.js"}}`,
				"packages/till/tsconfig.json": `{"compilerOptions": {"outDir": "dist"}, "include": ["src/**/*"]}`,
				"packages/till/src/index.ts":  "export * from './more';\n",
				"packages/till/src/more.ts":   price,
			},
			others: []workspace{
				{"package.json": `{"name": "drawer", "exports": {".": "./index.ts", "./more": "./index.ts"}}`, "index.ts": price},
				{"go.mod": "module till\n", "till.go": goPrice},
			},
			links: []string{"apps/web/main.ts:4 ^2.1.0 price packages/till/src/more.ts", "apps/web/main.ts:5 ^2.1.0 string packages/till/src/more.ts"},
		},
		"rust": {
			uses: workspace{
				"Cargo.toml":  "[package]\nname = \"shop\"\nedition = \"2021\"\n\n[dependencies]\ncoin = { package = \"big-till\", version = \"1.2\" }\n",
				"src/main.rs": "use coin::price;\nuse coin::drawer;\n\nfn main() {\n    price();\n    drawer::open();\n}\n",
			},
			means: workspace{
				"Cargo.toml":     "[package]\nname = \"big-till\"\nversion = \"1.2.3\"\nedition = \"2021\"\n\n[lib]\nname = \"till\"\n",
				"src/lib.rs":     "pub mod drawer;\nmod prices;\npub use prices::price;\n",
				"src/drawer.rs":  "pub fn open() {}\npub(crate) fn hidden() {}\n",
				"src/prices.rs":  "pub fn price() {}\n",
				"src/bin/run.rs": "pub fn price() {}\n",
			},
			others: []workspace{
				{"Cargo.toml": "[package]\nname = \"coin\"\nversion = \"1.2.3\"\nedition = \"2021\"\n", "src/lib.rs": "pub mod drawer;\npub fn price() {}\n", "src/drawer.rs": "pub fn open() {}\n"},
				{"Cargo.toml": "[package]\nname = \"big-till\"\nversion = \"1.2.3\"\nedition = \"2021\"\n", "src/lib.rs": "mod drawer;\nfn price() {}\n", "src/drawer.rs": "pub fn open() {}\n"},
			},
			links: []string{"src/main.rs:5 1.2 price src/prices.rs", "src/main.rs:6 1.2 drawer src/lib.rs"},
		},
		"go": {
			uses: workspace{
				"go.mod": "module example.com/shop\n\nrequire (\n\texample.org/till v1.2.0\n\texample.org/till/deep v0.1.0\n)\n",
				"main.go": "package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.org/till/slips.v3\"\n\t\"example.org/till/tills\"\n\tdeep \"example.org/till/deep/coin\"\n)\n\n" +
					"func main() {\n\tcoin.Price()\n\tpaper.Price()\n\tdeep.Price()\n\tfmt.Println()\n}\n",
			},
			means: workspace{
				"go.mod": "module example.org/till\n", "tills/price.go": goPrice, "slips.v3/price.go": "package paper\n\nfunc Price() {}\n", "internal/coin/price.go": goPrice,
				"deep/go.mod": "module example.org/till/deep\n", "deep/coin/price.go": goPrice,
			},
			others: []workspace{
				{"go.mod": "module example.org/drawer\n", "tills/price.go": goPrice},
				{"go.mod": "module example.org/till\n", "slips.v3/price.go": "package slips\n\nfunc Price() {}\n"},
				{"package.json": `{"name": "example.org/till", "main": "index.ts"}`, "index.ts": price},
			},
			links: []string{"main.go:12 v1.2.0 Price tills/price.go", "main.go:13 v1.2.0 Price slips.v3/price.go", "main.go:14 v0.1.0 Price deep/coin/price.go"},
		},
	}
}

func records(t *testing.T, snap relation.Snapshot, table string) []map[string]any {
	t.Helper()
	cols := schemaCols(t, table)
	var out []map[string]any
	for _, row := range snap.Tables[table] {
		if len(row) != len(cols) {
			t.Fatalf("%s: %d values for %d columns", table, len(row), len(cols))
		}
		record := map[string]any{}
		for name, i := range cols {
			record[name] = row[i]
		}
		out = append(out, record)
	}
	return out
}

func loadRelations(t *testing.T, w workspace, tables ...string) relation.Snapshot {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
	src := graph.NewSourceWithBudget(cache, w, New(), nil)
	t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
	snap, err := src.Load(t.Context(), tables)
	testutil.FailErr(t, "load relations", err)
	return snap
}

// linksInto follows the calls of one project to the exports of another by the
// keys of the relations alone.
func linksInto(t *testing.T, from, to relation.Snapshot) []string {
	t.Helper()
	by := func(rows []map[string]any, key string, value any) []map[string]any {
		return slices.DeleteFunc(rows, func(r map[string]any) bool { return value == nil || r[key] != value })
	}
	out := []string{}
	for _, c := range records(t, from, "unresolved_calls") {
		through := by(records(t, from, "imports"), "id", c["import_id"])
		if c["qualifier"] != nil {
			through = slices.DeleteFunc(by(records(t, from, "imports"), "path", c["path"]), func(i map[string]any) bool { return i["local_name"] != nil })
		}
		for _, i := range through {
			for _, r := range by(records(t, from, "packages"), "id", i["package_id"]) {
				for _, p := range by(by(records(t, to, "packages"), "role", "declares"), "name", r["name"]) {
					if p["ecosystem"] != r["ecosystem"] {
						continue
					}
					for _, e := range by(by(by(records(t, to, "exports"), "package_id", p["id"]), "module", i["module"]), "name", c["member"]) {
						if c["qualifier"] != nil && c["qualifier"] != e["package_name"] {
							continue
						}
						out = append(out, fmt.Sprintf("%v:%v %v %v %v", c["path"], c["line"], r["version"], e["name"], e["path"]))
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestCallsLinkToThePackageTheyRequire(t *testing.T) {
	for name, pair := range projectPairs() {
		t.Run(name, func(t *testing.T) {
			tables := []string{"imports", "unresolved_calls", "packages", "exports", "coverage", "diagnostics"}
			uses := loadRelations(t, pair.uses, tables...)
			if got := linksInto(t, uses, loadRelations(t, pair.means, tables...)); !slices.Equal(got, pair.links) {
				t.Errorf("links %v, want %v", got, pair.links)
			}
			for _, other := range pair.others {
				if got := linksInto(t, uses, loadRelations(t, other, tables...)); len(got) != 0 {
					t.Errorf("links to a package that is not meant: %v", got)
				}
			}
		})
	}
}

// Manifests alone answer for packages, and a manifest that cannot be read
// leaves the answer incomplete.
func TestPackagesComeFromManifests(t *testing.T) {
	w := workspace{"go.mod": "module example.com/shop\n\nrequire example.org/till v1.2.0\nrequire example.org/print/v2 feature/receipts\n\nreplace example.org/till => ./till\n", "main.go": "package main\n"}
	snap := loadRelations(t, w, "packages")
	rows := records(t, snap, "packages")
	if len(rows) != 3 || rows[0]["role"] != "declares" || rows[1]["local_path"] != "till" || rows[1]["version"] != "v1.2.0" || rows[1]["line"] != int64(3) ||
		rows[2]["version"] != "feature/receipts" || rows[2]["line"] != int64(4) {
		t.Errorf("packages %v", rows)
	}
	if complete, ok := pathCoverageComplete(t, snap, "", "packages"); !ok || !complete {
		t.Error("packages are not complete")
	}
	for name, invalid := range map[string]string{"go.mod": "require (\n", "go.work": "use (\n"} {
		broken := workspace{name: invalid, "main.go": w["main.go"]}
		snap = loadRelations(t, broken, "packages")
		if complete, ok := pathCoverageComplete(t, snap, name, "packages"); !ok || complete {
			t.Errorf("unread %s leaves packages complete", name)
		}
	}
}
