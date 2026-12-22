package catalogload

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const scanSchemaDir = "lycaon/config/packs/painted-wolf/platform/tools/schemas"

// catalogOwnedScanTools take their description and argument schema from
// the catalog.
var catalogOwnedScanTools = []string{"scan_pack", "scan_list", "scan_summary", "scan_query", "scan_compare"}

func scanSchemaEntry(r *invariants.Run, tool string) toolschema.Entry {
	var entry toolschema.Entry
	r.Must(yaml.Unmarshal(r.Bytes(scanSchemaDir+"/"+tool+".yaml"), &entry))
	return entry
}

var scanning = []invariants.Invariant{{
	// The catalog defines each scan tool's description and schema.
	Name:    "scan-tools-are-catalog-owned",
	Claim:   "Every scan tool requires a catalog description and schema.",
	Anchors: goFileAnchors(scanSchemaDir, catalogOwnedScanTools),
	Check: func(r *invariants.Run) {
		for _, name := range catalogOwnedScanTools {
			entry := scanSchemaEntry(r, name)
			if strings.TrimSpace(entry.Description) == "" || entry.Schema == nil {
				r.ReportInput(snib.InputSite{File: scanSchemaDir + "/" + name + ".yaml", Line: 1, Key: name}, "%s.yaml needs a description and a schema", name)
			}
		}
	},
}, {
	// Scan tool enums equal the wire vocabularies.
	Name:    "scan-tool-catalog-enums-match-the-wire",
	Claim:   "Scanning schema categories and levels must match the wire enums.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllScanCategoryValues"), invariants.Func("pkg/api", "AllFindingLevelValues")},
	Check: func(r *invariants.Run) {
		categories := []string{"all"}
		for _, c := range api.AllScanCategoryValues() {
			categories = append(categories, string(c))
		}
		r.Agree(
			snib.Side{Name: "AllScanCategoryValues", Items: invariants.ValuesAt(r.FuncDecl("pkg/api", "AllScanCategoryValues").Pos(), categories)},
			snib.Side{Name: "scan_pack categories", Items: invariants.YAML(r, scanSchemaDir+"/scan_pack.yaml").Child(r, "schema", "properties", "categories", "items", "enum").Items(r)},
		)
		var levels []string
		for _, l := range api.AllFindingLevelValues() {
			levels = append(levels, string(l))
		}
		r.Agree(
			snib.Side{Name: "AllFindingLevelValues", Items: invariants.ValuesAt(r.FuncDecl("pkg/api", "AllFindingLevelValues").Pos(), levels)},
			snib.Side{Name: "scan_query level", Items: invariants.YAML(r, scanSchemaDir+"/scan_query.yaml").Child(r, "schema", "properties", "level", "enum").Items(r)},
		)
	},
}, {
	// Bundled workflows complete on implemented conditions, never a
	// deferred scan stub.
	Name:    "bundled-workflows-avoid-deferred-scan-stubs",
	Claim:   "Workflow completion expressions must exclude deferred scanner predicates.",
	Anchors: []invariants.Anchor{invariants.Func("internal/vocabulary", "IsCatalogOnly")},
	Check: func(r *invariants.Run) {
		reg, err := workflowdef.RegistryFromDirs("")
		r.Must(err)
		phases := 0
		for key, m := range reg.All() {
			for _, def := range m.PhaseDefs {
				phases++
				leaves, err := workflowdef.CompletionLeaves(def.CompleteWhen)
				if err != nil {
					r.Report("%s phase %s completion expression: %v", key, def.ID, err)
					continue
				}
				for _, leaf := range leaves {
					if vocabulary.IsCatalogOnly(leaf) {
						r.Report("%s phase %s completes on the deferred scan predicate %s", key, def.ID, leaf)
					}
				}
			}
		}
		r.Expect(phases, "bundled workflow phases")
	},
}, {
	// Every scanner names its categories and driver, and an internal driver
	// its implementation.
	Name:    "scanner-config-loads",
	Claim:   "Scanner declarations must contain the required registry fields.",
	Anchors: []invariants.Anchor{invariants.Func("internal/scan/catalog", "LoadScannerConfig")},
	Check: func(r *invariants.Run) {
		const file = "lycaon/config/" + string(config.ScannersList)
		var cfg scancatalog.ScannerConfig
		r.Must(config.DecodeYAML(r.Bytes(file), &cfg))
		rows := invariants.YAML(r, file).Child(r, "scanners")
		r.Expect(len(cfg.Scanners), "scanners")
		for i, s := range cfg.Scanners {
			if s.ID == "" || len(s.Categories) == 0 || s.Driver == "" || s.Driver != scancatalog.DriverExternal && s.Impl == "" {
				r.ReportInput(snib.InputSite{File: file, Line: rows.Node.Content[i].Line, Key: "scanner:" + s.ID}, "invalid scanner entry %+v", s)
			}
		}
	},
}, {
	// Every bundled binary is attributed once with a license and exactly one
	// source; a release-derived artifact carries nothing but its name.
	Name:    "bundled-binaries-are-attributed",
	Claim:   "Each bundled binary requires a unique attribution and a valid source.",
	Anchors: []invariants.Anchor{invariants.File("licensing/bundled-binaries.yaml")},
	Check: func(r *invariants.Run) {
		var catalog struct {
			Binaries []struct {
				Name            string `yaml:"name"`
				Version         string `yaml:"version"`
				License         string `yaml:"license"`
				SourceURL       string `yaml:"source_url"`
				SourcePath      string `yaml:"source_path"`
				LicenseTextFile string `yaml:"license_text_file"`
				Artifact        string `yaml:"artifact"`
			} `yaml:"binaries"`
		}
		r.Must(yaml.Unmarshal(r.Bytes("licensing/bundled-binaries.yaml"), &catalog))
		seen := map[string]bool{}
		const file = "licensing/bundled-binaries.yaml"
		rows := invariants.YAML(r, file).Child(r, "binaries")
		for i, b := range catalog.Binaries {
			site := snib.InputSite{File: file, Line: rows.Node.Content[i].Line, Key: "binary:" + b.Name}
			if b.Name == "" || seen[b.Name] {
				r.ReportInput(site, "binary %q is unnamed or attributed twice", b.Name)
				continue
			}
			seen[b.Name] = true
			if b.Name == "opengrep" || b.Artifact != "" {
				if b.Name != "opengrep" || b.Artifact != "opengrep" || b.Version+b.License+b.SourcePath+b.SourceURL+b.LicenseTextFile != "" {
					r.ReportInput(site, "artifact attribution %s must derive from the selected release", b.Name)
				}
				continue
			}
			if b.Version == "" || b.License == "" || (b.SourceURL == "") == (b.SourcePath == "") {
				r.ReportInput(site, "binary %s needs a version, a license and exactly one source", b.Name)
			}
			if b.SourcePath != "" && (!filepath.IsLocal(b.SourcePath) || filepath.ToSlash(filepath.Clean(b.SourcePath)) != b.SourcePath) {
				r.ReportInput(site, "binary %s source path %q escapes the application resources", b.Name, b.SourcePath)
			}
			if b.LicenseTextFile != "" {
				r.Bytes("licensing/" + b.LicenseTextFile)
			}
		}
		for _, name := range []string{"opengrep", "chrome-headless-shell"} {
			if !seen[name] {
				r.ReportInput(snib.InputSite{File: file, Line: rows.Node.Line, Key: name}, "no attribution for %s", name)
			}
		}
	},
}}

func goFileAnchors(dir string, names []string) []invariants.Anchor {
	out := make([]invariants.Anchor, 0, len(names))
	for _, name := range names {
		out = append(out, invariants.File(path.Join(dir, name+".yaml")))
	}
	return out
}
