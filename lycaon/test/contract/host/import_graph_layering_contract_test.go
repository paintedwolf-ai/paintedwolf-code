package contract

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type layeringRule struct {
	name           string
	fromGlob       string
	forbidden      string
	forbiddenExact bool
	allowFrom      []string
	allowImports   []string
	why            string
}

func layeringRules() []layeringRule {
	const modulePath = "github.com/lycaon/lycaon"
	return []layeringRule{
		{
			name:         "citationmd is pure grammar",
			fromGlob:     modulePath + "/internal/citationmd",
			forbidden:    modulePath + "/internal/",
			allowImports: []string{modulePath + "/internal/hostmarker"},
			why:          "the citation grammar knows syntax only; evidence types and resolution stay with its callers",
		},
		{
			name:         "toolcontract remains pure compiled facts",
			fromGlob:     modulePath + "/internal/toolcontract",
			forbidden:    modulePath + "/internal/",
			allowImports: []string{modulePath + "/internal/nativemanifest", modulePath + "/internal/policycode"},
			why:          "operation facts cannot import parser, executable bindings, live capabilities or domain hubs",
		},
		{
			name:         "commandprogram consumes pure contracts, parsed plans, and descriptors leaf only",
			fromGlob:     modulePath + "/internal/commandprogram",
			forbidden:    modulePath + "/internal/",
			allowImports: []string{modulePath + "/internal/toolcontract", modulePath + "/internal/commandsurface", modulePath + "/internal/policycode", modulePath + "/internal/descriptors"},
			why:          "evaluator ports are implemented by adapters; it consumes pure contracts, parsed plans, and the descriptors resource leaf — database, native tools, sessions, API, and composition must not enter evaluation",
		},

		{
			name:      "pkg/api is the wire surface — no internal deps",
			fromGlob:  modulePath + "/pkg/api",
			forbidden: modulePath + "/internal/",
			why:       "pkg/api ships in the public wire types; importing internal would couple consumers to internals",
		},
		{
			name:      "internal/* must not import internal/api",
			fromGlob:  modulePath + "/internal/",
			forbidden: modulePath + "/internal/api",
			allowFrom: []string{
				modulePath + "/internal/api",
				modulePath + "/internal/app",
			},
			why: "internal/api is the HTTP layer; lower packages must not reach back into the handler tree",
		},
		{
			name:      "internal/db depends only on shared storage leaves",
			fromGlob:  modulePath + "/internal/db",
			forbidden: modulePath + "/internal/",
			// DB imports only shared storage leaves. Snapshot cloning and
			// publication use the same filesystem primitives as other durable writers.
			allowImports: []string{
				modulePath + "/internal/configdir",
				modulePath + "/internal/descriptors",
				modulePath + "/internal/enginepaths",
				modulePath + "/internal/fileclone",
				modulePath + "/internal/fseffect",
				modulePath + "/internal/fspath",
				modulePath + "/internal/fssync",
				modulePath + "/internal/timelayout",
				modulePath + "/internal/workcount",
			},
			why: "db is the SQL adapter; depending on other internal/* packages would create cycles via every storage user",
		},
		{
			name:         "descriptors remains a resource leaf",
			fromGlob:     modulePath + "/internal/descriptors",
			forbidden:    modulePath + "/internal/",
			allowImports: []string{modulePath + "/internal/workcount"},
			why:          "the process-wide controller accounts for platform resources without depending on storage or domain owners",
		},
		{
			name:      "workcount remains a counter leaf",
			fromGlob:  modulePath + "/internal/workcount",
			forbidden: modulePath + "/internal/",
			why:       "storage and resource leaves count the work they start, so the counters may depend on nothing they count",
		},
		{
			name:         "fseffect stays below database and domain packages",
			fromGlob:     modulePath + "/internal/fseffect",
			forbidden:    modulePath + "/internal/",
			allowImports: []string{modulePath + "/internal/fspath", modulePath + "/internal/fssync"},
			why:          "durable replacement is shared filesystem machinery; quarantine must not create a database back-edge",
		},
		{
			name:      "fspath remains a filesystem leaf",
			fromGlob:  modulePath + "/internal/fspath",
			forbidden: modulePath + "/internal/",
			why:       "physical identity must not depend on storage or domain state",
		},
		{
			name:      "prompts must not import tools hub",
			fromGlob:  modulePath + "/internal/prompts",
			forbidden: modulePath + "/internal/tools",
			// Prompts imports shared tool-policy leaves.
			allowImports: []string{
				modulePath + "/internal/tools/readcaps",
				modulePath + "/internal/tools/surveyreceipt",
				modulePath + "/internal/toolcontract",
			},
			why: "prompts → tools hub would cycle via guidance; shared facts live in pure leaves",
		},
		{
			name:      "pkg/api must not import internal/api",
			fromGlob:  modulePath + "/pkg/api",
			forbidden: modulePath + "/internal/api",
			why:       "wire types must not depend on the HTTP handler package",
		},
		{
			name:      "extpacks must not import contribution or catalogview",
			fromGlob:  modulePath + "/internal/extpacks",
			forbidden: modulePath + "/internal/contribution",
			why:       "the resolver selects opaque winning unit bytes; contribution semantics compile after resolution",
		},
		{
			name:      "extpacks must not import catalogview",
			fromGlob:  modulePath + "/internal/extpacks",
			forbidden: modulePath + "/internal/catalogview",
			why:       "view assembly consumes the resolver, never the reverse",
		},
		{
			name:      "contribution is a pure leaf — no internal deps",
			fromGlob:  modulePath + "/internal/contribution",
			forbidden: modulePath + "/internal/",
			// Contribution compiles against shared language and theme vocabularies
			// and the declared platform set, a leaf with no internal imports.
			allowImports: []string{
				modulePath + "/internal/contributionkind",
				modulePath + "/internal/filekind",
				modulePath + "/internal/hostos",
				modulePath + "/internal/theme",
			},
			why: "contribution provides pure parsing/validation and the immutable compiled set; filesystem, resolver, and wire access live in their respective packages",
		},
		{
			name:      "contributionkind remains a vocabulary leaf",
			fromGlob:  modulePath + "/internal/contributionkind",
			forbidden: modulePath + "/internal/",
			why:       "neutral contribution kind identifiers and inventory root mappings are shared by pack resolution and contribution compilation without pulling semantics below resolution",
		},
		{
			name:      "extpacks must not import extensionstate",
			fromGlob:  modulePath + "/internal/extpacks",
			forbidden: modulePath + "/internal/extensionstate",
			why:       "the resolver and state parsers feed the subsystem owner, never the reverse",
		},
		{
			name:      "catalogview must not import extensionstate",
			fromGlob:  modulePath + "/internal/catalogview",
			forbidden: modulePath + "/internal/extensionstate",
			why:       "view assembly validates candidates for the operation; a reverse edge would cycle",
		},
		{
			name:      "catalogview must not import usernotice",
			fromGlob:  modulePath + "/internal/catalogview",
			forbidden: modulePath + "/internal/usernotice",
			why:       "notice loading is a separate consumer of the catalog; folding it into the view would put user-facing copy behind the view LRU",
		},
		{
			name:           "tools/native/command must not import tools/native",
			fromGlob:       modulePath + "/internal/tools/native/command",
			forbidden:      modulePath + "/internal/tools/native",
			forbiddenExact: true,
			why:            "native command tool family was decomposed into subpackage; it must consume toolkit or leaves, never native hub",
		},
	}
}

func TestImportGraphLayering(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	moduleRoot := filepath.Join(root, "lycaon")
	const modulePath = "github.com/lycaon/lycaon"

	rules := layeringRules()

	// Loader hubs cannot compose back into catalogview.
	for _, hub := range []string{
		"hintregistry", "approvalregistry", "orchestration", "sandbox",
		"prompts", "oar", "coordinator/anchor", "toolschema", "mcp/bindings",
	} {
		rules = append(rules, layeringRule{
			name:      hub + " must not import catalogview",
			fromGlob:  modulePath + "/internal/" + hub,
			forbidden: modulePath + "/internal/catalogview",
			why:       "catalogview assembles this loader; composing back up would cycle",
		})
	}

	importsByFile := scanGoImports(t, moduleRoot)
	hits := evaluateLayeringRules(rules, importsByFile, moduleRoot, modulePath)

	if len(hits) > 0 {
		var b strings.Builder
		b.WriteString("import graph layering violations:\n")
		var lastRule string
		for _, v := range hits {
			if v.rule != lastRule {
				b.WriteString("\n[")
				b.WriteString(v.rule)
				b.WriteString("] (")
				b.WriteString(v.why)
				b.WriteString(")\n")
				lastRule = v.rule
			}
			b.WriteString("  ")
			b.WriteString(v.file)
			b.WriteString(" → ")
			b.WriteString(v.imp)
			b.WriteString("\n")
		}
		t.Fatal(b.String())
	}
}

type layeringViolation struct {
	rule string
	file string
	imp  string
	why  string
}

func evaluateLayeringRules(rules []layeringRule, importsByFile map[string][]string, moduleRoot, modulePath string) []layeringViolation {
	var hits []layeringViolation

	for path, imports := range importsByFile {
		rel, err := filepath.Rel(moduleRoot, path)
		if err != nil {
			continue
		}
		pkgRel := filepath.ToSlash(filepath.Dir(rel))
		pkgPath := modulePath + "/" + pkgRel

		for _, rule := range rules {
			if !packagePathMatches(pkgPath, rule.fromGlob) {
				continue
			}
			if packageAllowlisted(pkgPath, rule.allowFrom) {
				continue
			}
			for _, imp := range imports {
				if imp == pkgPath {
					continue
				}
				// Skip intra-subtree imports only when rule.fromGlob is not an ancestor
				// of rule.forbidden (otherwise internal/* -> internal/api would be skipped).
				if !importMatchesForbidden(imp, rule.forbidden, rule.forbiddenExact) {
					continue
				}
				if packagePathMatches(imp, rule.fromGlob) && !packagePathMatches(rule.forbidden, rule.fromGlob) {
					continue
				}
				if importAllowlisted(imp, rule.allowImports) {
					continue
				}
				hits = append(hits, layeringViolation{
					rule: rule.name,
					file: filepath.ToSlash(rel),
					imp:  imp,
					why:  rule.why,
				})
			}
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].rule != hits[j].rule {
			return hits[i].rule < hits[j].rule
		}
		if hits[i].file != hits[j].file {
			return hits[i].file < hits[j].file
		}
		return hits[i].imp < hits[j].imp
	})
	return hits
}

func TestImportGraphLayeringMatcherAndBuildTagDiscovery(t *testing.T) {
	t.Parallel()
	const modulePath = "github.com/lycaon/lycaon"
	rules := layeringRules()

	tmp := t.TempDir()
	writeGo := func(rel, content string) {
		t.Helper()
		full := filepath.Join(tmp, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o700))
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(full, []byte(content), 0o600))
	}

	// Violating edges that MUST be caught:
	// 1. Lower internal package importing internal/api and internal/api/sub.
	writeGo("internal/domain/bad.go", "package domain\nimport _ \"github.com/lycaon/lycaon/internal/api\"\nimport _ \"github.com/lycaon/lycaon/internal/api/sub\"\n")
	// 2. Prefix collision: internal/approvals must NOT be exempted by internal/app.
	writeGo("internal/approvals/bad.go", "package approvals\nimport _ \"github.com/lycaon/lycaon/internal/api\"\n")
	// 3. tools/native/command importing exact parent hub tools/native.
	writeGo("internal/tools/native/command/bad.go", "package command\nimport _ \"github.com/lycaon/lycaon/internal/tools/native\"\n")
	// 4. Build-tagged files outside host OS/arch must still be discovered by scanGoImports.
	writeGo("internal/tagged/only_windows.go", "//go:build windows\n\npackage tagged\nimport _ \"github.com/lycaon/lycaon/internal/api/admin\"\n")
	writeGo("internal/tagged/only_linux.go", "//go:build linux\n\npackage tagged\nimport _ \"github.com/lycaon/lycaon/internal/api/admin\"\n")
	// 4b. commandprogram must reject child of descriptors (no subtree allowance), sibling db, and composition root app.
	writeGo("internal/commandprogram/bad_child.go", "package commandprogram\nimport _ \"github.com/lycaon/lycaon/internal/descriptors/child\"\n")
	writeGo("internal/commandprogram/bad_sibling.go", "package commandprogram\nimport _ \"github.com/lycaon/lycaon/internal/db\"\nimport _ \"github.com/lycaon/lycaon/internal/app\"\n")

	// Permitted edges that MUST NOT trigger violations:
	// 5. Exact composition root internal/app and internal/app/wire.
	writeGo("internal/app/ok.go", "package app\nimport _ \"github.com/lycaon/lycaon/internal/api\"\n")
	writeGo("internal/app/wire/ok.go", "package wire\nimport _ \"github.com/lycaon/lycaon/internal/api/sub\"\n")
	// 6. API subtree internal/api/a -> internal/api/b.
	writeGo("internal/api/a/ok.go", "package a\nimport _ \"github.com/lycaon/lycaon/internal/api/b\"\n")
	// 7. tools/native/command importing sibling subpackages (toolkit, terminal, other sibling).
	writeGo("internal/tools/native/command/ok.go", "package command\nimport _ \"github.com/lycaon/lycaon/internal/tools/native/toolkit\"\nimport _ \"github.com/lycaon/lycaon/internal/tools/native/sibling\"\n")
	// 8. commandprogram importing exact internal/descriptors resource leaf.
	writeGo("internal/commandprogram/ok.go", "package commandprogram\nimport _ \"github.com/lycaon/lycaon/internal/descriptors\"\n")

	importsByFile := scanGoImports(t, tmp)
	hits := evaluateLayeringRules(rules, importsByFile, tmp, modulePath)

	got := map[string]bool{}
	for _, h := range hits {
		got[h.file+" -> "+h.imp] = true
	}
	want := []string{
		"internal/domain/bad.go -> github.com/lycaon/lycaon/internal/api",
		"internal/domain/bad.go -> github.com/lycaon/lycaon/internal/api/sub",
		"internal/approvals/bad.go -> github.com/lycaon/lycaon/internal/api",
		"internal/tools/native/command/bad.go -> github.com/lycaon/lycaon/internal/tools/native",
		"internal/tagged/only_windows.go -> github.com/lycaon/lycaon/internal/api/admin",
		"internal/tagged/only_linux.go -> github.com/lycaon/lycaon/internal/api/admin",
		"internal/commandprogram/bad_child.go -> github.com/lycaon/lycaon/internal/descriptors/child",
		"internal/commandprogram/bad_sibling.go -> github.com/lycaon/lycaon/internal/db",
		"internal/commandprogram/bad_sibling.go -> github.com/lycaon/lycaon/internal/app",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing expected layering violation %q (got: %+v)", w, hits)
		}
	}
	if len(hits) != len(want) {
		t.Fatalf("unexpected violation count: got %d (%+v), want %d", len(hits), hits, len(want))
	}
}

func scanGoImports(t *testing.T, root string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	fset := token.NewFileSet()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			name := info.Name()
			if name == "vendor" || name == ".git" || name == "node_modules" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		var imps []string
		for _, imp := range file.Imports {
			value, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			imps = append(imps, value)
		}
		out[path] = imps
		return nil
	})
	contractcheck.FailErr(t, "operation failed", err)
	return out
}

// packagePathMatches reports whether pkgPath is within the prefix described
// by glob. A glob ending in "/" matches any sub-path; otherwise exact match.
func packagePathMatches(pkgPath, glob string) bool {
	if strings.HasSuffix(glob, "/") {
		return strings.HasPrefix(pkgPath, glob)
	}
	return pkgPath == glob || strings.HasPrefix(pkgPath, glob+"/")
}

func packageAllowlisted(pkgPath string, allow []string) bool {
	for _, a := range allow {
		if packagePathMatches(pkgPath, a) {
			return true
		}
	}
	return false
}

func importAllowlisted(imp string, allow []string) bool {
	for _, a := range allow {
		if imp == a {
			return true
		}
	}
	return false
}

// importMatchesForbidden matches exact packages and, unless exact is true, descendants.
func importMatchesForbidden(imp, forbidden string, exact bool) bool {
	if exact {
		return imp == forbidden
	}
	if strings.HasSuffix(forbidden, "/") {
		return strings.HasPrefix(imp, forbidden)
	}
	return imp == forbidden || strings.HasPrefix(imp, forbidden+"/")
}
