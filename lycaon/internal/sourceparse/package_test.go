package sourceparse

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

func TestPackageEvidence(t *testing.T) {
	const manifest = `{"name":"@shop/cart","type":"module","version":"1.0.0",
 "dependencies":{"@shop/lib":"1.2.3"}}`
	const spec = `{"name":"@shop/lib","type":"module",
 "version":"1.2.3","exports":"./index.js"}`
	const imp = "import { price } from '@shop/lib';\nprice();\n"
	const exp = "export function price() { return 1; }\n"
	main := workspace{"package.json": manifest, "cart.js": imp}
	other := workspace{"package.json": spec, "index.js": exp}
	c := managedRoots(t, main, other)
	const query = `ATTACH DATABASE '/db/Peer''s.db' AS peer;
 CREATE TEMP VIEW links AS SELECT i.ecosystem,i.package_name,i.version,i.member,
 i.path AS src,i.line AS line,i.start_byte AS pos,i.manifest_line AS dep,
 e.path AS dst,e.line AS def,e.start_byte AS decl,e.manifest_line AS release
 FROM main.package_evidence i JOIN peer.package_evidence e USING(ecosystem,package_name,version,member)
 WHERE i.role='import' AND e.role='export' AND i.manifest_digest<>e.manifest_digest
 AND i.source_digest<>e.source_digest;
 SELECT * FROM links; DROP VIEW links; DETACH DATABASE peer;`
	const hit = "npm|@shop/lib|1.2.3|price|cart.js|1|9|2|index.js|1|16|2\n"
	check := func(want string) {
		t.Helper()
		if got := c.query(t, query, 3); got != want {
			t.Fatalf("package join got %q want %q", got, want)
		}
	}
	check(hit)
	for _, step := range []struct {
		src         workspace
		path, value string
	}{
		{main, "cart.js", "price();"},
		{main, "cart.js", "import { price as sell } from '@shop/lib';"},
		{main, "package.json", strings.Replace(manifest, "1.2.3", "^1.2.3", 1)},
		{other, "package.json", strings.Replace(spec, "1.2.3", "1.2.4", 1)},
		{other, "package.json", strings.Replace(spec, "@shop/lib", "@shop/tool", 1)},
		{other, "package.json", strings.Replace(spec, `"version"`, `"vers\u0069on":"1.2.4","version"`, 1)},
		{other, "package.json", strings.Replace(spec, "index.js", "else.js", 1)},
		{other, "package.json", ""},
		{other, "index.js", exp + exp},
		{other, "index.js", "function price(){}"},
		{other, "index.js", "export default function price(){}"},
		{other, "index.js", "export function other(){}"},
	} {
		prior := step.src[step.path]
		step.src[step.path] = step.value
		check("")
		step.src[step.path] = prior
	}
	other["index.js"] = exp + "function broken(\n"
	check("")
	other["index.js"] = exp
	main["cart.js"] = strings.Replace(imp, "@shop/lib", "lib", 1)
	main["package.json"] = strings.Replace(manifest, "@shop/lib", "lib", 1)
	other["package.json"] = strings.Replace(spec, "@shop/lib", "lib", 1)
	check("")
	main["cart.js"], main["package.json"], other["package.json"] = imp, manifest, spec
	other["secondary/package.json"] = spec
	check("")
	delete(other, "secondary/package.json")
	check(hit)
}

func TestPackageProviderGaps(t *testing.T) {
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			c := managed(t, workspace{s.Path: s.Text})
			if got := c.query(t, "SELECT * FROM package_evidence", 3); got != "" {
				t.Errorf("package identified without manifest %q", got)
			}
		})
	}
}
