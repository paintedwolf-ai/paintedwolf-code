package hostfactsdoc

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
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
