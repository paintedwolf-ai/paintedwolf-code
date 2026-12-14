package tools

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestProjectCommandPythonMetaIsolationAndIdempotency(t *testing.T) {
	t.Parallel()

	baseParts := make([]string, 1, 4)
	baseParts[0] = "base"
	canonical := ToolMeta{
		Name:             "command",
		Description:      "Noninteractive Bash.",
		DescriptionParts: baseParts,
		DescriptionEffects: map[string]string{
			"python_resolves_secrets": "Secret references resolve.",
		},
	}

	offerA := toolcontract.CommandPythonOfferView{
		BundledAvailable: true,
		ResolvesSecrets:  true,
		PublicImports:    []string{"fpdf", "google.protobuf"},
	}
	offerB := toolcontract.CommandPythonOfferView{
		BundledAvailable: true,
		ResolvesSecrets:  false,
		PublicImports:    []string{"yaml"},
	}
	offerEmpty := toolcontract.CommandPythonOfferView{
		BundledAvailable: true,
		PublicImports:    []string{},
	}
	offerAbsent := toolcontract.CommandPythonOfferView{
		BundledAvailable: false,
	}

	// Concurrent projections onto the same canonical ToolMeta must not race or
	// corrupt each other's DescriptionParts backing arrays.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			got := ProjectCommandPythonMeta(canonical, offerA)
			if !slices.Contains(got.DescriptionParts, "bundled_python_public_imports") || !slices.Contains(got.DescriptionParts, "python_resolves_secrets") {
				t.Errorf("offerA parts = %v", got.DescriptionParts)
			}
			// Repeated projection is idempotent (no duplicate clauses).
			again := ProjectCommandPythonMeta(got, offerA)
			if again.Description != got.Description || !slices.Equal(again.DescriptionParts, got.DescriptionParts) {
				t.Errorf("repeated projection mutated result: %q vs %q", again.Description, got.Description)
			}
		}()
		go func() {
			defer wg.Done()
			got := ProjectCommandPythonMeta(canonical, offerB)
			if slices.Contains(got.DescriptionParts, "python_resolves_secrets") {
				t.Errorf("offerB unexpectedly included python_resolves_secrets: %v", got.DescriptionParts)
			}
			if !strings.Contains(got.Description, "yaml") || strings.Contains(got.Description, "fpdf") {
				t.Errorf("offerB description leaked unrelated imports: %q", got.Description)
			}
		}()
	}
	wg.Wait()

	// Canonical backing slice must remain untouched.
	if len(canonical.DescriptionParts) != 1 || canonical.DescriptionParts[0] != "base" {
		t.Fatalf("canonical DescriptionParts mutated: %v", canonical.DescriptionParts)
	}

	// Empty available manifest vs unavailable/absent.
	gotEmpty := ProjectCommandPythonMeta(canonical, offerEmpty)
	if !slices.Contains(gotEmpty.DescriptionParts, "bundled_python_public_imports") {
		t.Fatalf("empty manifest should still publish bundled_python_public_imports part: %v", gotEmpty.DescriptionParts)
	}
	gotAbsent := ProjectCommandPythonMeta(canonical, offerAbsent)
	if gotAbsent.Description != canonical.Description || slices.Contains(gotAbsent.DescriptionParts, "bundled_python_public_imports") {
		t.Fatalf("absent offer must leave canonical metadata unchanged: %+v", gotAbsent)
	}
}
