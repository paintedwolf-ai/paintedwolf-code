package hostfactsdoc

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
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
	schemaDir := filepath.Join(filepath.Dir(moduleRoot), "schemas")
	consumers, err := oar.IndexEffectiveConsumers(eff, schemaDir, decl)
	testutil.FailErr(t, "IndexEffectiveConsumers", err)

	raw, err := Generate(context.Background(), moduleRoot, eff)
	testutil.FailErr(t, "Generate", err)

	rows := map[string][]string{}
	inHostFacts := false
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "### Host facts" {
			inHostFacts = true
			continue
		}
		if inHostFacts && strings.HasPrefix(line, "## ") {
			break
		}
		if !inHostFacts || !strings.HasPrefix(line, "| `") {
			continue
		}
		parts := strings.Split(strings.Trim(line, "|"), "|")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		if len(parts) >= 6 {
			rows[strings.Trim(parts[0], "`")] = parts
		}
	}

	var compatCount, activeExtOnlyCount int
	for _, f := range decl.HostFacts {
		if f.Observation != "" {
			continue
		}
		cells, ok := rows[f.Name]
		if !ok {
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
}
