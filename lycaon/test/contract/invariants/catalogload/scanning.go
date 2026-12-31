package catalogload

import (
	"go/ast"
	"go/constant"
	"go/types"
	"path/filepath"
	"strings"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const toolSchemaDir = "lycaon/config/packs/painted-wolf/platform/tools/schemas"

var scanning = []invariants.Invariant{{
	Name:    "tool-schemas-describe-their-tool",
	Claim:   "Every tool schema file has a description and a schema.",
	Anchors: []invariants.Anchor{invariants.Dir(toolSchemaDir)},
	Check: func(r *invariants.Run) {
		for _, f := range r.Tree(toolSchemaDir, ".yaml") {
			var entry toolschema.Entry
			r.Must(yaml.Unmarshal(f.Bytes(), &entry))
			if strings.TrimSpace(entry.Description) == "" || entry.Schema == nil {
				r.ReportInput(snib.InputSite{File: toolSchemaDir + "/" + f.Rel, Line: 1, Key: strings.TrimSuffix(f.Rel, ".yaml")}, invariants.ID{Call: "check", Finding: "violation", Key: strings.TrimSuffix(f.Rel, ".yaml")}, "%s needs a description and a schema", f.Rel)
			}
		}
	},
}, {
	Name:    "scan-tool-catalog-enums-match-the-wire",
	Claim:   "Scanning schema categories and levels must match the wire enums.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllScanCategoryValues"), invariants.Func("pkg/api", "AllFindingLevelValues"), invariants.Decl("internal/scan", "CategoryAll")},
	Check: func(r *invariants.Run) {
		apiPkg := r.TypedPackage("pkg/api")
		scanPkg := r.TypedPackage("internal/scan")
		var categories []string
		if all, ok := corpusStringConst(scanPkg, "CategoryAll"); ok {
			categories = append(categories, all)
		}
		categories = append(categories, corpusEnumFuncValues(apiPkg, "AllScanCategoryValues")...)
		r.ExactCoverage("agree_1", snib.Side{Name: "AllScanCategoryValues", Items: invariants.ValuesAt(r.FuncDecl("pkg/api", "AllScanCategoryValues").Pos(), categories)},
			snib.Side{Name: "scan_pack categories", Items: invariants.YAML(r, toolSchemaDir+"/scan_pack.yaml").Child(r, "schema", "properties", "categories", "items", "enum").Items(r)},
		)
		levels := corpusEnumFuncValues(apiPkg, "AllFindingLevelValues")
		r.ExactCoverage("agree_2", snib.Side{Name: "AllFindingLevelValues", Items: invariants.ValuesAt(r.FuncDecl("pkg/api", "AllFindingLevelValues").Pos(), levels)},
			snib.Side{Name: "scan_query level", Items: invariants.YAML(r, toolSchemaDir+"/scan_query.yaml").Child(r, "schema", "properties", "level", "enum").Items(r)},
		)
	},
}, {
	Name:    "bundled-workflows-avoid-deferred-scan-stubs",
	Claim:   "Workflow completion expressions must exclude deferred scanner predicates.",
	Anchors: []invariants.Anchor{invariants.Func("internal/vocabulary", "IsCatalogOnly")},
	Check: func(r *invariants.Run) {
		eachPhase(r, func(site snib.InputSite, def workflowdef.PhaseDef) {
			leaves, err := workflowdef.CompletionLeaves(def.CompleteWhen)
			if err != nil {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "phase %s completion expression: %v", def.ID, err)
				return
			}
			for _, leaf := range leaves {
				if vocabulary.IsCatalogOnly(leaf) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "phase %s completes on the deferred scan predicate %s", def.ID, leaf)
				}
			}
		})
	},
}, {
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
				r.ReportInput(snib.InputSite{File: file, Line: rows.Node.Content[i].Line, Key: "scanner:" + s.ID}, invariants.ID{Call: "check", Finding: "violation", Key: "scanner:" + s.ID}, "invalid scanner entry %+v", s)
			}
		}
	},
}, {
	Name:    "bundled-binaries-are-attributed",
	Claim:   "Each bundled binary requires a unique attribution and a valid source.",
	Anchors: []invariants.Anchor{invariants.File("licensing/bundled-binaries.yaml")},
	Check: func(r *invariants.Run) {
		var catalog struct {
			Binaries []struct {
				Name string `yaml:"name"`
				Pin  *struct {
					File  string `yaml:"file"`
					Entry string `yaml:"entry"`
				} `yaml:"pin"`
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
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "binary %q is unnamed or attributed twice", b.Name)
				continue
			}
			seen[b.Name] = true
			if b.Name == "opengrep" || b.Artifact != "" {
				if b.Name != "opengrep" || b.Artifact != "opengrep" || b.Pin != nil || b.Version+b.License+b.SourcePath+b.SourceURL+b.LicenseTextFile != "" {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "artifact attribution %s must derive from the selected release", b.Name)
				}
				continue
			}
			if b.Pin != nil {
				if b.Pin.File == "" || b.Pin.Entry == "" {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "binary %s pin needs file and entry", b.Name)
				} else {
					r.Bytes(b.Pin.File)
				}
				if b.Version != "" || b.SourceURL != "" || b.SourcePath != "" {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "binary %s must not duplicate version or source alongside pin", b.Name)
				}
				if b.License == "" {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "binary %s needs a license", b.Name)
				}
			} else {
				if b.Version == "" || b.License == "" || (b.SourceURL == "") == (b.SourcePath == "") {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "binary %s needs a version, a license and exactly one source", b.Name)
				}
				if b.SourcePath != "" && (!filepath.IsLocal(b.SourcePath) || filepath.ToSlash(filepath.Clean(b.SourcePath)) != b.SourcePath) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "binary %s source path %q escapes the application resources", b.Name, b.SourcePath)
				}
			}
			if b.LicenseTextFile != "" {
				r.Bytes("licensing/" + b.LicenseTextFile)
			}
		}
		for _, name := range []string{"opengrep", "chrome-headless-shell"} {
			if !seen[name] {
				r.ReportInput(snib.InputSite{File: file, Line: rows.Node.Line, Key: name}, invariants.ID{Call: "check", Finding: "violation", Key: name}, "no attribution for %s", name)
			}
		}
	},
}}

func corpusStringConst(pkg *invariants.TypedPackage, name string) (string, bool) {
	if pkg == nil || pkg.Types == nil {
		return "", false
	}
	obj, ok := pkg.Types.Scope().Lookup(name).(*types.Const)
	if !ok || obj.Val() == nil || obj.Val().Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(obj.Val()), true
}

func corpusEnumFuncValues(pkg *invariants.TypedPackage, funcName string) []string {
	if pkg == nil {
		return nil
	}
	var fn *ast.FuncDecl
	var varSlices = map[types.Object]*ast.CompositeLit{}
	for _, f := range pkg.Syntax() {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name != nil && d.Name.Name == funcName {
					fn = d
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							if lit, ok := ast.Unparen(vs.Values[i]).(*ast.CompositeLit); ok {
								if obj := pkg.Info.Defs[name]; obj != nil {
									varSlices[obj] = lit
								}
							}
						}
					}
				}
			}
		}
	}
	if fn == nil || fn.Body == nil {
		return nil
	}
	extractLit := func(lit *ast.CompositeLit) []string {
		var out []string
		for _, elt := range lit.Elts {
			tv, ok := pkg.Info.Types[elt]
			if ok && tv.Value != nil && tv.Value.Kind() == constant.String {
				out = append(out, constant.StringVal(tv.Value))
			}
		}
		return out
	}
	var out []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if len(out) > 0 {
			return false
		}
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			return true
		}
		res := ast.Unparen(ret.Results[0])
		if lit, ok := res.(*ast.CompositeLit); ok {
			out = extractLit(lit)
			return false
		}
		if call, ok := res.(*ast.CallExpr); ok && len(call.Args) == 2 {
			if id, ok := ast.Unparen(call.Args[1]).(*ast.Ident); ok {
				if lit := varSlices[pkg.Info.Uses[id]]; lit != nil {
					out = extractLit(lit)
					return false
				}
			}
		}
		if id, ok := res.(*ast.Ident); ok {
			if lit := varSlices[pkg.Info.Uses[id]]; lit != nil {
				out = extractLit(lit)
				return false
			}
		}
		return true
	})
	return out
}
