// Package vendorpin holds the invariants over vendored third-party trees: each
// names an immutable upstream commit and the bytes it produced, and ships
// as plain tracked files.
package vendorpin

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"
)

const (
	rulesDir     = "lycaon/config/runtime/scanners/rules"
	rulesLedger  = "lycaon/config/runtime/scanners/rules-provenance.yaml"
	secretLedger = "lycaon/config/" + string(config.SecretMintProvenance)
)

// Family is the vendor-pin rule table.
var Family = invariants.Family{Name: "vendor-pin", Invariants: []invariants.Invariant{
	{Name: "scan-rule-vendors-are-pinned", Claim: "Each vendor declares an HTTPS source, immutable commit, tree digest and included paths.", Anchors: []invariants.Anchor{provenance}, Check: scanRuleVendorsArePinned},
	{Name: "scan-rule-patches-are-pinned", Claim: "Patch and vendored digests accompany exactly patched vendors and reflect a changed tree.", Anchors: []invariants.Anchor{provenance}, Check: scanRulePatchesArePinned},
	{Name: "scan-rule-vendors-carry-rule-files", Claim: "Each vendored catalog contains rule YAML.", Anchors: []invariants.Anchor{provenance}, Check: scanRuleVendorsCarryRuleFiles},
	{Name: "scan-rule-trees-hold-only-regular-files", Claim: "Vendored rule trees contain only directories and regular files without nested Git metadata.", Anchors: []invariants.Anchor{invariants.Dir(rulesDir + "/vendor")}, Check: scanRuleTreesHoldOnlyRegularFiles},
	{Name: "scan-rule-files-are-tracked", Claim: "Git tracks every vendored rule file as an ordinary file.", Anchors: []invariants.Anchor{invariants.Dir(rulesDir + "/vendor")}, Check: scanRuleFilesAreTracked},
	{Name: "zxcvbn-passwords-are-pinned", Claim: "Password dictionary provenance names a pinned HTTPS source, tree digest and included paths.", Anchors: []invariants.Anchor{invariants.Decl("config", "SecretMintProvenance")}, Check: zxcvbnPasswordsArePinned},
	{Name: "third-party-copies-are-recorded", Claim: "Every folder and patch below third_party has one ledger entry that names its release, and every entry has its folder and patches.", Anchors: []invariants.Anchor{invariants.File(thirdPartyLedger)}, Check: thirdPartyCopiesAreRecorded},
	{Name: "third-party-copies-are-release-plus-patch", Claim: "Taking our patches back from a folder below third_party leaves exactly the recorded release files; the MLX archives and patches match their own pins.", Anchors: []invariants.Anchor{invariants.File(thirdPartyLedger)}, Check: thirdPartyCopiesAreReleasePlusPatch},
}}

var (
	provenance = invariants.Func("internal/testutil/scantest", "LoadRulesProvenance")
	commitSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	treeSHA    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type vendor struct {
	scantest.VendorRulesProvenance
	site snib.InputSite
}

// Decode the strict schema first. Read node positions separately so that
// retaining source locations never disables unknown-field checks.
func vendorSites(r *invariants.Run, file string, ledger any) []*yaml.Node {
	r.Must(config.DecodeYAML(r.Bytes(file), ledger))
	rows := invariants.YAML(r, file).Child(r, "vendors").Node
	if rows.Kind != yaml.SequenceNode {
		r.Fatalf("%s:%d vendors must be a sequence", file, rows.Line)
	}
	r.Expect(len(rows.Content), "vendors in "+file)
	return rows.Content
}

func vendors(r *invariants.Run) []vendor {
	return invariants.Part(r.Corpus, rulesLedger, func() ([]vendor, error) {
		var ledger scantest.RulesProvenanceConfig
		rows := vendorSites(r, rulesLedger, &ledger)
		var out []vendor
		for i, v := range ledger.Vendors {
			site := snib.InputSite{File: rulesLedger, Line: rows[i].Line, Key: v.ID}
			out = append(out, vendor{v, site})
		}
		return out, nil
	})
}

// pinned reports what a vendoring ledger entry lacks: an immutable commit,
// the digest of the tree it produced, an https upstream.
func pinned(r *invariants.Run, site snib.InputSite, commit, tree, upstream, script string) {
	if !commitSHA.MatchString(commit) {
		r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: commit %q is not a 40-hex SHA; a ref alone is whatever upstream pushed last", site.Key, commit)
	}
	if !treeSHA.MatchString(tree) {
		r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: tree_sha256 %q is not a 64-hex digest; run %s", site.Key, tree, script)
	}
	if !strings.HasPrefix(upstream, "https://") {
		r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: upstream %q is not https", site.Key, upstream)
	}
}

func includesPaths(r *invariants.Run, site snib.InputSite, include []string) {
	if len(include) == 0 {
		r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: no include paths", site.Key)
	}
}

func scanRuleVendorsArePinned(r *invariants.Run) {
	for _, v := range vendors(r) {
		pinned(r, v.site, v.Commit, v.TreeSHA256, v.Upstream, "scripts/vendor-scan-rules.sh --only "+v.ID)
		includesPaths(r, v.site, v.Include)
		if len(v.Paths) == 0 {
			r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation",

				// A catalog with local fixes records the patch set and what ships, so the
				// vendor check tells a hand-edited rule from a patched one offline.
				Key: v.site.Key}, "%s: no paths entries", v.ID)
		}
	}
}

func scanRulePatchesArePinned(r *invariants.Run) {
	for _, v := range vendors(r) {
		patches, err := filepath.Glob(r.Path(rulesDir + "/patches/" + v.ID + "/*.patch"))
		r.Must(err)
		patched := len(patches) > 0
		switch {
		case !patched && (v.PatchSHA256 != "" || v.VendoredSHA256 != ""):
			r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation", Key: v.site.Key}, "%s: has no patches but pins patch_sha256 or vendored_sha256; run scripts/vendor-scan-rules.sh --only %s", v.ID, v.ID)
		case patched && !treeSHA.MatchString(v.PatchSHA256):
			r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation", Key: v.site.Key}, "%s: carries patches but patch_sha256 %q is not a 64-hex digest", v.ID, v.PatchSHA256)
		case patched && !treeSHA.MatchString(v.VendoredSHA256):
			r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation", Key: v.site.Key}, "%s: carries patches but vendored_sha256 %q is not a 64-hex digest", v.ID, v.VendoredSHA256)
		case patched && v.VendoredSHA256 == v.TreeSHA256:
			r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation", Key: v.site.Key}, "%s: vendored_sha256 equals tree_sha256; its patches change nothing", v.ID)
		}
	}
}

// A vendored catalog holds rule YAML with actual rules, or the gate runs without it.
func scanRuleVendorsCarryRuleFiles(r *invariants.Run) {
	for _, v := range vendors(r) {
		for _, relPath := range v.Paths {
			target := rulesDir + "/" + strings.TrimPrefix(filepath.ToSlash(relPath), "/")
			info, err := os.Stat(r.Path(target))
			if err != nil {
				r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation", Key: v.site.Key + ":" + relPath}, "%s: paths entry %q is missing", v.ID, relPath)
				continue
			}
			var yamlFiles []string
			if info.IsDir() {
				for _, e := range r.Entries(target) {
					if e.Mode.IsRegular() && (strings.HasSuffix(e.Rel, ".yaml") || strings.HasSuffix(e.Rel, ".yml")) {
						yamlFiles = append(yamlFiles, target+"/"+e.Rel)
					}
				}
			} else if info.Mode().IsRegular() && (strings.HasSuffix(target, ".yaml") || strings.HasSuffix(target, ".yml")) {
				yamlFiles = append(yamlFiles, target)
			}
			ruleCount := 0
			for _, f := range yamlFiles {
				var doc struct {
					Rules []any `yaml:"rules"`
				}
				if err := yaml.Unmarshal(r.Bytes(f), &doc); err == nil && len(doc.Rules) > 0 {
					ruleCount += len(doc.Rules)
				}
			}
			if ruleCount == 0 {
				r.ReportInput(v.site, invariants.ID{Call: "check", Finding: "violation", Key: v.site.Key + ":" + relPath}, "%s: paths entry %q holds no rule YAML with rules", v.ID, relPath)
			}
		}
	}
}

// A nested .git turns a catalog into a submodule pointer no clone
// materializes; a symlink points the bundler outside what the pin covers.
func scanRuleTreesHoldOnlyRegularFiles(r *invariants.Run) {
	for _, e := range r.Entries(rulesDir + "/vendor") {
		switch {
		case strings.HasSuffix(e.Rel, "/.git") || strings.Contains(e.Rel, "/.git/"):
			r.ReportInput(snib.InputSite{File: e.Rel, Key: "git"}, invariants.ID{Call: "check", Finding: "violation", Key: "git"}, "%s: a vendored tree holds .git", e.Rel)
		case e.Mode&fs.ModeSymlink != 0:
			r.ReportInput(snib.InputSite{File: e.Rel, Key: "symlink"}, invariants.ID{Call: "check", Finding: "violation", Key: "symlink"}, "%s: a vendored tree holds a symlink", e.Rel)
		case !e.Mode.IsDir() && !e.Mode.IsRegular():
			r.ReportInput(snib.InputSite{File: e.Rel, Key: "mode"}, invariants.ID{Call: "check", Finding: "violation", Key: "mode"}, "%s: a vendored tree holds a non-regular file", e.Rel)
		}
	}
}

// A vendored file a clone would miss (ignored, or behind a submodule entry)
// fails as a missing rule at scan time rather than an error.
func scanRuleFilesAreTracked(r *invariants.Run) {
	tracked := map[string]bool{}
	for _, g := range r.GitFiles(rulesDir + "/vendor") {
		if g.Mode == "160000" {
			r.ReportInput(snib.InputSite{File: g.Rel, Key: "submodule"}, invariants.ID{Call: "check", Finding: "violation", Key: "submodule"}, "%s is a submodule pointer, not vendored files", g.Rel)
			continue
		}
		tracked[g.Rel] = true
	}
	for _, e := range r.Entries(rulesDir + "/vendor") {
		if e.Mode.IsRegular() && !tracked[e.Rel] {
			r.ReportInput(snib.InputSite{File: e.Rel, Key: "untracked"}, invariants.ID{Call: "check", Finding: "violation", Key: "untracked"}, "%s is vendored on disk but not tracked; a clone would miss it", e.Rel)
		}
	}
}

type passwordVendorPin struct {
	ID         string   `yaml:"id"`
	Upstream   string   `yaml:"upstream"`
	Ref        string   `yaml:"ref"`
	Commit     string   `yaml:"commit"`
	TreeSHA256 string   `yaml:"tree_sha256"`
	License    string   `yaml:"license"`
	Include    []string `yaml:"include"`
}

func zxcvbnPasswordsArePinned(r *invariants.Run) {
	var file struct {
		Vendors []passwordVendorPin `yaml:"vendors"`
	}
	rows := vendorSites(r, secretLedger, &file)
	for i, v := range file.Vendors {
		site := snib.InputSite{File: secretLedger, Line: rows[i].Line, Key: v.ID}
		pinned(r, site, v.Commit, v.TreeSHA256, v.Upstream, "scripts/vendor-zxcvbn-passwords.sh")
		includesPaths(r, site, v.Include)
	}
}
