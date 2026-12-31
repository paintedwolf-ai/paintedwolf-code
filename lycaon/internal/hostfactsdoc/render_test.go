package hostfactsdoc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSymbolResolverResolvesCompiledDeclarationsAndRejectsMissing(t *testing.T) {
	t.Parallel()

	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		t.Fatal("module root not found")
	}
	r := NewSymbolResolver(moduleRoot)

	good := []string{
		"github.com/lycaon/lycaon/internal/oar.CounterStore",
		"github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor",
		"github.com/lycaon/lycaon/internal/workflow/review.rejectSubmitVerdict",
		"github.com/lycaon/lycaon/internal/session/readerfacts.Derive",
		"github.com/lycaon/lycaon/internal/prompts.buildReaderFacts",
	}
	for _, sym := range good {
		res, err := r.Resolve(sym)
		testutil.FailErr(t, "Resolve "+sym, err)
		if !strings.HasPrefix(res.RepoPath, "lycaon/") || !strings.HasSuffix(res.RepoPath, ".go") {
			t.Fatalf("unexpected RepoPath for %s: %q", sym, res.RepoPath)
		}
	}

	bad := []string{
		"not/our/module.Symbol",
		"github.com/lycaon/lycaon/internal/oar",
		"github.com/lycaon/lycaon/internal/oar.DoesNotExistXYZ",
		"github.com/lycaon/lycaon/internal/no_such_pkg_xyz.Symbol",
	}
	for _, sym := range bad {
		if _, err := r.Resolve(sym); err == nil {
			t.Fatalf("expected Resolve(%q) to fail", sym)
		}
	}
}

func TestSymbolResolverUsesGoBuildFileSelection(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pkgDir := filepath.Join(root, "internal", "samplepkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	testutil.FailErr(t, "write compiled.go", os.WriteFile(filepath.Join(pkgDir, "compiled.go"), []byte("package samplepkg\nfunc CompiledSymbol() {}\n"), 0o600))
	testutil.FailErr(t, "write x_darwin.go", os.WriteFile(filepath.Join(pkgDir, "x_darwin.go"), []byte("package samplepkg\nfunc PlatformSymbol() {}\n"), 0o600))
	testutil.FailErr(t, "write x_linux.go", os.WriteFile(filepath.Join(pkgDir, "x_linux.go"), []byte("package samplepkg\nfunc PlatformSymbol() {}\n"), 0o600))
	testutil.FailErr(t, "write _ignored.go", os.WriteFile(filepath.Join(pkgDir, "_ignored.go"), []byte("package samplepkg\nfunc UnderscoreSymbol() {}\n"), 0o600))
	testutil.FailErr(t, "write build_ignored.go", os.WriteFile(filepath.Join(pkgDir, "build_ignored.go"), []byte("//go:build ignore\n\npackage samplepkg\nfunc BuildIgnoredSymbol() {}\n"), 0o600))

	r := NewSymbolResolver(root)
	if res, err := r.Resolve("github.com/lycaon/lycaon/internal/samplepkg.CompiledSymbol"); err != nil || res.RepoPath != "lycaon/internal/samplepkg/compiled.go" {
		t.Fatalf("CompiledSymbol = %+v, %v", res, err)
	}
	// A symbol defined in both x_darwin.go and x_linux.go resolves deterministically regardless of host OS.
	if res, err := r.Resolve("github.com/lycaon/lycaon/internal/samplepkg.PlatformSymbol"); err != nil || res.RepoPath != "lycaon/internal/samplepkg/x_darwin.go" {
		t.Fatalf("PlatformSymbol = %+v, %v; want lycaon/internal/samplepkg/x_darwin.go", res, err)
	}
	for _, sym := range []string{
		"github.com/lycaon/lycaon/internal/samplepkg.UnderscoreSymbol",
		"github.com/lycaon/lycaon/internal/samplepkg.BuildIgnoredSymbol",
	} {
		if res, err := r.Resolve(sym); err == nil {
			t.Fatalf("uncompiled symbol %s resolved to %+v", sym, res)
		}
	}
}

func TestGenerateIsDeterministicAndRejectsUnboundObservations(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		t.Fatal("module root not found")
	}
	if _, _, _, err := formatOARBindings(nil, NewSymbolResolver(moduleRoot)); err == nil {
		t.Fatal("expected formatOARBindings to reject empty binding slice")
	}

	eff, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)

	first, err := Generate(context.Background(), moduleRoot, eff)
	testutil.FailErr(t, "Generate #1", err)
	second, err := Generate(context.Background(), moduleRoot, eff)
	testutil.FailErr(t, "Generate #2", err)

	if !bytes.Equal(first, second) {
		t.Fatal("hostfactsdoc.Generate is non-deterministic across consecutive runs")
	}
	text := string(first)
	if strings.Contains(text, "unbound (pending") {
		t.Fatal("generated reference must not contain unbound pending rows")
	}
	for _, want := range []string{
		"# Host facts reference",
		"## Open Agent Rules (OAR) facts",
		"## Open Agent Rules (OAR) observation functions",
		"## Reader family domains",
		"## Reader fact families",
		"## Reader scalar facts",
		"`paintedwolf.anchor`",
		"`fire_count_of`",
		"`profile_has_{tool}`",
		"`session_mode`",
		extensionOnlyLabel,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("generated reference missing expected section/entry %q", want)
		}
	}
}

func TestGenerateDistinguishesCompatibilityOnlyFactsFromActiveFacts(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		t.Fatal("module root not found")
	}
	eff, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)

	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed engine declaration is nil")
	}
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)
	schemaDir := filepath.Join(filepath.Dir(moduleRoot), "schemas")
	consumers, err := oar.IndexEffectiveConsumers(eff, schemaDir, decl)
	testutil.FailErr(t, "IndexEffectiveConsumers", err)

	raw, err := Generate(context.Background(), moduleRoot, eff)
	testutil.FailErr(t, "Generate", err)

	factRows := map[string][]string{}
	fnRows := map[string][]string{}
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			section = line
			continue
		}
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		parts := strings.Split(strings.Trim(line, "|"), "|")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		if len(parts) < 6 {
			continue
		}
		name := strings.Trim(parts[0], "`")
		switch section {
		case "### Host facts":
			factRows[name] = parts
		case "## Open Agent Rules (OAR) observation functions":
			fnRows[name] = parts
		}
	}

	var compatCount, activeExtOnlyCount, extensionFunctions int
	for _, f := range decl.HostFacts {
		if _, isFn := env.Functions[f.Name]; isFn {
			cells, ok := fnRows[f.Name]
			if !ok || len(cells) != 7 {
				t.Fatalf("missing generated observation-function row for %s", f.Name)
			}
			if f.CompatibilityOnly || cells[3] == compatibilityOnlySourceNote {
				t.Errorf("active function %s marked compatibility-only", f.Name)
			}
			if len(consumers.ConsumersForFunction(f.Name)) == 0 {
				extensionFunctions++
				if cells[6] != extensionOnlyLabel {
					t.Errorf("function %s without shipped consumers has status %q", f.Name, cells[6])
				}
			}
			if _, inFacts := factRows[f.Name]; inFacts {
				t.Fatalf("observation function %s unexpectedly rendered under Host facts", f.Name)
			}
			continue
		}
		if _, isFact := env.Facts[f.Name]; !isFact {
			t.Fatalf("declared host entry %s missing from both env.Facts and env.Functions", f.Name)
		}
		if _, inFunctions := fnRows[f.Name]; inFunctions {
			t.Errorf("fact %s unexpectedly rendered as an observation function", f.Name)
		}
		cells, ok := factRows[f.Name]
		if !ok || len(cells) != 6 {
			t.Fatalf("missing generated reference row for host fact %s", f.Name)
		}
		typeCell, sourceCell, captureCell, consumerCell := cells[1], cells[2], cells[4], cells[5]
		if f.CompatibilityOnly {
			compatCount++
			if typeCell != "`"+f.Type+"`" {
				t.Fatalf("%s type = %s, want `%s`", f.Name, typeCell, f.Type)
			}
			if !strings.Contains(captureCell, "`zero_default`") || !strings.Contains(captureCell, "`diagnostic`") {
				t.Fatalf("%s capture/absence = %s, want zero_default and diagnostic preserved", f.Name, captureCell)
			}
			if sourceCell != compatibilityOnlySourceNote || strings.Contains(sourceCell, "FactsFromData") {
				t.Fatalf("%s source = %q, want compatibility-only status without generic FactsFromData producer", f.Name, sourceCell)
			}
			if consumerCell != compatibilityOnlyLabel || consumerCell == extensionOnlyLabel {
				t.Fatalf("%s consumers = %q, want compatibility-only consumer status distinct from extension-only", f.Name, consumerCell)
			}
			continue
		}
		if len(consumers.ConsumersForFact(f.Name)) == 0 {
			activeExtOnlyCount++
			if sourceCell == compatibilityOnlySourceNote {
				t.Fatalf("active fact %s must not be marked compatibility-only", f.Name)
			}
			if consumerCell != extensionOnlyLabel {
				t.Fatalf("active extension-only fact %s consumers = %q, want %q", f.Name, consumerCell, extensionOnlyLabel)
			}
		}
	}
	if compatCount == 0 {
		t.Fatal("expected at least one compatibility_only host fact in installed declaration")
	}
	if activeExtOnlyCount == 0 {
		t.Fatal("expected at least one active extension-only host fact with zero shipped consumers")
	}
	if extensionFunctions == 0 {
		t.Fatal("no installed observation function exercised extension-only publication")
	}
}

func TestBuildReaderDomainsDescribesReceiptToolsNeutrally(t *testing.T) {
	t.Parallel()

	domains := buildReaderDomains(prompts.ReaderFactVocabulary{
		Tools:        map[string]bool{"command": true},
		ReceiptTools: map[string]bool{"command": true, "git_commit": true},
	})
	var receiptDom *readerDomainEntry
	for i := range domains {
		if domains[i].Key == "receipt_tools" {
			receiptDom = &domains[i]
			break
		}
	}
	if receiptDom == nil {
		t.Fatal("missing receipt_tools domain")
	}
	if strings.Contains(receiptDom.Title, "subset") {
		t.Fatalf("receipt_tools title %q inaccurately claims subset of tools", receiptDom.Title)
	}
	if receiptDom.Title != "Receipt-kind keys (`receipt_tools`)" {
		t.Fatalf("receipt_tools title = %q, want %q", receiptDom.Title, "Receipt-kind keys (`receipt_tools`)")
	}
	wantMembers := []string{"command", "git_commit"}
	if len(receiptDom.Members) != len(wantMembers) || receiptDom.Members[0] != "command" || receiptDom.Members[1] != "git_commit" {
		t.Fatalf("receipt_tools members = %v, want %v", receiptDom.Members, wantMembers)
	}
}
