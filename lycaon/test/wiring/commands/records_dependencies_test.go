package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/testfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// dependenciesFinding is a finding as the dependency scanner gives it: a
// package in a file, without a line.
func dependenciesFinding(id, path, system, name, version string) wire.SecurityFinding {
	return scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
		DriverID: "osv", ToolName: "osv", RuleID: id, Level: wire.FindingLevelHigh, Message: "vulnerable " + name, Kind: wire.FindingKindSCA,
		Locations: []wire.SecurityFindingLocation{{URI: path}},
		Advisory:  testfixture.AdvisoryWithPackage(id, name, version, system),
	})
}

// dependenciesCaller requires a Go module whose package is not named like its
// path, a second one with a written name, and an npm package that brings in
// another.
var dependenciesCaller = map[string]string{
	"go.mod": "module example.org/shop\n\ngo 1.25.0\n\nrequire (\n\texample.org/cards/v3 v3.0.1\n\texample.org/lib v1.2.3\n)\n",
	"shop.go": `package shop

import (
	"example.org/cards/v3"
	price "example.org/lib"
)

func Total() { price.Sum(); deck.Deal() }

func Checkout() { Total() }

type rate struct{}

func (rate) Sum() {}

func Local(price rate) { price.Sum() }
`,
	"web/package.json":      `{"name": "web", "version": "1.0.0", "dependencies": {"@shop/price": "^1.0.0"}}`,
	"web/package-lock.json": `{"lockfileVersion": 3, "packages": {"": {"dependencies": {"@shop/price": "^1.0.0"}}, "node_modules/@shop/price": {"version": "1.4.0", "dependencies": {"deep": "^2.0.0"}}, "node_modules/deep": {"version": "2.0.0"}}}`,
	"web/cart.js":           "import { sum } from '@shop/price';\n\nfunction total() { return sum(); }\n",
	"web/other.js":          "import { sum } from 'elsewhere';\n\nfunction other() { return sum(); }\n",
}

// A finding leads to the code that uses its package or the requirement that
// brings it in, in its own root and only while its file has the scanned bytes.
func TestDependencyFindingsReachTheCodeThatUsesThem(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	joinsWrite(t, run.dir, dependenciesCaller)
	joinsWrite(t, run.dir, map[string]string{
		"alias/package.json": `{"dependencies":{"short":"npm:long@1.0.0"}}`,
		"alias/package-lock.json": `{"lockfileVersion":3,"packages":{
 "":{"dependencies":{"short":"npm:long@1.0.0"}},
 "node_modules/short":{"name":"long","version":"1.0.0","dependencies":{"leaf":"1.0.0"}},
 "node_modules/leaf":{"version":"1.0.0"}}}`,
		"alias/use.js":    "import { call } from 'short';\nfunction run() { call(); }\n",
		"pn/package.json": `{"dependencies":{"other":"npm:long@1.0.0"}}`,
		"pn/pnpm-lock.yaml": `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      other: { version: long@1.0.0 }
snapshots:
  long@1.0.0:
    dependencies: { leaf: 1.0.0 }
  leaf@1.0.0: {}`,
		"pn/use.js": "import { call } from 'other';\nfunction run() { call(); }\n",
	})
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{"go.mod": dependenciesCaller["go.mod"], "beta.go": "package shop\n\nimport price \"example.org/lib\"\n\nfunc Beta() { price.Sum() }\n"})
	joinsLabels(t, run.h, sess.ProjectID, run.h.AttachProjectRoot(t, sess.ProjectID, beta))
	alphaDir, err := scan.CanonicalPath(run.dir)
	testutil.FailErr(t, "canonical folder", err)
	pass := startScanPass(t, run.h, sess.ProjectID)
	var scanID string
	for range 2 {
		alpha := false
		settled := run.h.SettleNextScan(t, pass, func(dir string) []wire.SecurityFinding {
			if alpha = dir == alphaDir; !alpha {
				return nil
			}
			return []wire.SecurityFinding{
				dependenciesFinding("ALIAS-NPM", "alias/package-lock.json", "npm", "long", "1.0.0"),
				dependenciesFinding("ALIAS-NPM-LEAF", "alias/package-lock.json", "npm", "leaf", "1.0.0"),
				dependenciesFinding("ALIAS-PN", "pn/pnpm-lock.yaml", "npm", "long", "1.0.0"),
				dependenciesFinding("ALIAS-PN-LEAF", "pn/pnpm-lock.yaml", "npm", "leaf", "1.0.0"),
				dependenciesFinding("OSV-CARDS", "go.mod", "go", "example.org/cards/v3", "3.0.1"),
				dependenciesFinding("OSV-DEEP", "web/package-lock.json", "npm", "deep", "2.0.0"),
				dependenciesFinding("OSV-LIB", "go.mod", "go", "example.org/lib", "1.2.3"),
			}
		})
		if alpha {
			scanID = settled.ID
		}
	}
	taught := joinsTaught(t, run, "triage-security-findings", "references/dependency-reach.md", 2)
	reach := strings.ReplaceAll(taught[0], "<scan_id>", scanID)
	steps := strings.ReplaceAll(taught[1], "<scan_id>", scanID)

	const (
		aliasNPM = "ALIAS-NPM|long|1.0.0|alias/package-lock.json|alias/package.json|short|alias/use.js|1|short|2|call||alias.use.run|"
		leafNPM  = "ALIAS-NPM-LEAF|leaf|1.0.0|alias/package-lock.json|alias/package.json|short|alias/use.js|1|short|2|call||alias.use.run|"
		aliasPN  = "ALIAS-PN|long|1.0.0|pn/pnpm-lock.yaml|pn/package.json|other|pn/use.js|1|other|2|call||pn.use.run|"
		leafPN   = "ALIAS-PN-LEAF|leaf|1.0.0|pn/pnpm-lock.yaml|pn/package.json|other|pn/use.js|1|other|2|call||pn.use.run|"
		cards    = "OSV-CARDS|example.org/cards/v3|3.0.1|go.mod|go.mod|example.org/cards/v3|shop.go|4|example.org/cards/v3|8|deck.Deal|deck|Total|Checkout"
		deep     = "OSV-DEEP|deep|2.0.0|web/package-lock.json|web/package.json|@shop/price|web/cart.js|1|@shop/price|3|sum||web.cart.total|"
		lib      = "OSV-LIB|example.org/lib|1.2.3|go.mod|go.mod|example.org/lib|shop.go|5|example.org/lib|8|price.Sum||Total|Checkout"
	)
	joinsWant(t, "reach", joinsRead(t, run, reach, 3), aliasNPM, leafNPM, aliasPN, leafPN, cards, deep, lib)
	joinsWant(t, "control: joined to the packages of another root",
		joinsRead(t, run, strings.NewReplacer("main.packages", "db1.packages", "main.imports", "db1.imports", "main.unresolved_calls", "db1.unresolved_calls", "main.definitions", "db1.definitions", "main.calls", "db1.calls").Replace(reach), 3),
		"OSV-LIB|example.org/lib|1.2.3|go.mod|go.mod|example.org/lib|beta.go|3|example.org/lib|5|price.Sum||Beta|")
	joinsWant(t, "control: without the requirement that brings a package in",
		joinsRead(t, run, strings.Replace(reach, "coalesce(q.requirement, f.package_name)", "f.package_name", 1), 3), cards, lib)

	// The manifest now requires a fixed version. The lock file is unchanged.
	joinsWrite(t, run.dir, map[string]string{"go.mod": strings.Replace(dependenciesCaller["go.mod"], "v1.2.3", "v1.2.4", 1)})
	joinsWant(t, "reach after the manifest changed", joinsRead(t, run, reach, 3), aliasNPM, leafNPM, aliasPN, leafPN, deep)
	joinsWant(t, "control: findings of other bytes", joinsRead(t, run, joinsWithout(t, reach, " AND f.artifact_current = 1"), 3), aliasNPM, leafNPM, aliasPN, leafPN, cards, deep, lib)
	joinsWant(t, "where the way ended", joinsRead(t, run, steps+" ORDER BY 1", 0),
		"ALIAS-NPM|alias/package-lock.json|long|1|short", "ALIAS-NPM-LEAF|alias/package-lock.json|leaf|1|short",
		"ALIAS-PN|pn/pnpm-lock.yaml|long|1|other", "ALIAS-PN-LEAF|pn/pnpm-lock.yaml|leaf|1|other",
		"OSV-CARDS|go.mod|example.org/cards/v3|0|", "OSV-DEEP|web/package-lock.json|deep|1|@shop/price", "OSV-LIB|go.mod|example.org/lib|0|")
}

// A call in one project meets the export of another only through the package
// that the caller requires and the other declares.
func TestCallsReachTheExportsOfAnotherProject(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	joinsWrite(t, run.dir, dependenciesCaller)
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{
		"cards/go.mod": "module example.org/cards/v3\n\ngo 1.25.0\n", "cards/deck.go": "package deck\n\nfunc Deal() {}\n",
		// Same members in packages that the caller does not require.
		"near/go.mod": "module example.org/near\n\ngo 1.25.0\n", "near/deck.go": "package deck\n\nfunc Deal() {}\n\nfunc Sum() {}\n",
		"price/package.json": `{"name": "@shop/price", "version": "1.5.0", "type": "module", "exports": "./index.js"}`,
		"price/index.js":     "export function sum() { return 1; }\n",
		"tally/package.json": `{"name": "tally", "version": "1.5.0", "type": "module", "exports": "./index.js"}`,
		"tally/index.js":     "export function sum() { return 2; }\n",
	})
	joinsLabels(t, run.h, sess.ProjectID, run.h.AttachProjectRoot(t, sess.ProjectID, beta))
	link := strings.ReplaceAll(joinsTaught(t, run, "upgrade-dependencies", "references/links_between_projects.md", 1)[0], "peer.", "db1.") + " ORDER BY 1, 2, 7, 8"

	const (
		deal = "shop.go|8|v3.0.1|||Deal|cards/deck.go|3"
		sum  = "web/cart.js|3|^1.0.0||1.5.0|sum|price/index.js|1"
	)
	joinsWant(t, "links", joinsRead(t, run, link, 3), deal, sum)
	joinsWant(t, "control: any package with that name in its clause",
		joinsRead(t, run, joinsWithout(t, joinsWithout(t, joinsWithout(t, link, " AND p.name = r.name"), " AND e.module = i.module"), " AND p.ecosystem = r.ecosystem"), 3),
		deal, "shop.go|8|v3.0.1|||Deal|near/deck.go|3", "shop.go|8|v1.2.3|||Sum|near/deck.go|5", sum, "web/cart.js|3|^1.0.0||1.5.0|sum|tally/index.js|1")

	// The exporter's package clause decides, not the module's path.
	testutil.FailErr(t, "rename the package", os.WriteFile(filepath.Join(beta, "cards/deck.go"), []byte("package cards\n\nfunc Deal() {}\n"), 0o600))
	joinsWant(t, "links after the exporter's package took another name", joinsRead(t, run, link, 3), sum)
}
