package catalogload

import (
	"go/constant"
	"go/types"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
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

// schemaEnum walks a decoded schema to a string enum.
func schemaEnum(r *invariants.Run, schema map[string]any, keys ...string) []string {
	cur := any(schema)
	for _, key := range keys {
		node, ok := cur.(map[string]any)
		if !ok {
			r.Fatalf("schema path %s does not lead to a mapping", strings.Join(keys, "."))
		}
		cur = node[key]
	}
	raw, ok := cur.([]any)
	if !ok {
		r.Fatalf("schema path %s is not a list", strings.Join(keys, "."))
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			r.Fatalf("schema path %s holds the non-string %v", strings.Join(keys, "."), v)
		}
		out = append(out, s)
	}
	return out
}

var scanning = []invariants.Invariant{{
	// The catalog defines each scan tool's description and schema.
	Name:    "scan-tools-are-catalog-owned",
	Claim:   "The catalog defines each scan tool's description and schema.",
	Anchors: goFileAnchors(scanSchemaDir, catalogOwnedScanTools),
	Check: func(r *invariants.Run) {
		for _, name := range catalogOwnedScanTools {
			entry := scanSchemaEntry(r, name)
			if strings.TrimSpace(entry.Description) == "" || entry.Schema == nil {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s.yaml needs a description and a schema", name)
			}
		}
	},
}, {
	// Scan tool enums equal the wire vocabularies.
	Name:    "scan-tool-catalog-enums-match-the-wire",
	Claim:   "Scan tool enums equal the wire vocabularies.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllScanCategoryValues"), invariants.Func("pkg/api", "AllFindingLevelValues"), invariants.Decl("internal/scan", "CategoryAll")},
	Check: func(r *invariants.Run) {
		inputItems := func(file string, keys []string) []invariants.Item {
			out := make([]invariants.Item, 0, len(keys))
			for _, k := range keys {
				out = append(out, invariants.InputItem(invariants.InputSite{File: file, Key: k}))
			}
			return out
		}
		allConst, ok := r.TypedPackage("internal/scan").Types.Scope().Lookup("CategoryAll").(*types.Const)
		if !ok || allConst.Val().Kind() != constant.String {
			r.Fatalf("internal/scan.CategoryAll is not a string constant")
		}
		categories := append([]invariants.Item{invariants.GoItem(constant.StringVal(allConst.Val()), allConst.Pos())}, r.StringConstants("pkg/api", "ScanCategory", invariants.Value)...)
		r.ExactCoverage("scan_pack_categories",
			invariants.Side{Name: "wire ScanCategory", Items: categories},
			invariants.Side{Name: "scan_pack schema enum", Items: inputItems(scanSchemaDir+"/scan_pack.yaml", schemaEnum(r, scanSchemaEntry(r, "scan_pack").Schema, "properties", "categories", "items", "enum"))},
		)
		r.ExactCoverage("scan_query_level",
			invariants.Side{Name: "wire FindingLevel", Items: r.StringConstants("pkg/api", "FindingLevel", invariants.Value)},
			invariants.Side{Name: "scan_query schema enum", Items: inputItems(scanSchemaDir+"/scan_query.yaml", schemaEnum(r, scanSchemaEntry(r, "scan_query").Schema, "properties", "level", "enum"))},
		)
	},
}, {
	// Bundled workflows complete on implemented conditions, never a
	// deferred scan stub.
	Name:    "bundled-workflows-avoid-deferred-scan-stubs",
	Claim:   "Bundled workflows complete on implemented conditions, never a deferred scan stub.",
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
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s phase %s completion expression: %v", key, def.ID, err)
					continue
				}
				for _, leaf := range leaves {
					if vocabulary.IsCatalogOnly(leaf) {
						r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s phase %s completes on the deferred scan predicate %s", key, def.ID, leaf)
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
	Claim:   "Every scanner names its categories and driver, and an internal driver its implementation.",
	Anchors: []invariants.Anchor{invariants.Func("internal/scan/catalog", "LoadScannerConfig")},
	Check: func(r *invariants.Run) {
		cfg, err := scancatalog.LoadScannerConfig()
		r.Must(err)
		r.Expect(len(cfg.Scanners), "scanners")
		for _, s := range cfg.Scanners {
			if s.ID == "" || len(s.Categories) == 0 || s.Driver == "" || s.Driver != scancatalog.DriverExternal && s.Impl == "" {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "invalid scanner entry %+v", s)
			}
		}
	},
}, {
	// Every bundled binary is attributed once with a license and exactly one
	// source; a release-derived artifact carries nothing but its name.
	Name:    "bundled-binaries-are-attributed",
	Claim:   "Every bundled binary is attributed once with a license and exactly one source; a release-derived artifact carries nothing but its name.",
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
		for _, b := range catalog.Binaries {
			if b.Name == "" || seen[b.Name] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "binary %q is unnamed or attributed twice", b.Name)
				continue
			}
			seen[b.Name] = true
			if b.Name == "opengrep" || b.Artifact != "" {
				if b.Name != "opengrep" || b.Artifact != "opengrep" || b.Version+b.License+b.SourcePath+b.SourceURL+b.LicenseTextFile != "" {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "artifact attribution %s must derive from the selected release", b.Name)
				}
				continue
			}
			if b.Version == "" || b.License == "" || (b.SourceURL == "") == (b.SourcePath == "") {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "binary %s needs a version, a license and exactly one source", b.Name)
			}
			if b.SourcePath != "" && (!filepath.IsLocal(b.SourcePath) || filepath.ToSlash(filepath.Clean(b.SourcePath)) != b.SourcePath) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "binary %s source path %q escapes the application resources", b.Name, b.SourcePath)
			}
			if b.LicenseTextFile != "" {
				r.Bytes("licensing/" + b.LicenseTextFile)
			}
		}
		for _, name := range []string{"opengrep", "chrome-headless-shell"} {
			if !seen[name] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "no attribution for %s", name)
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
