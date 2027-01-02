package integration

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveScanCategoriesAll(t *testing.T) {
	cfg, err := scancatalog.LoadScannerConfig()
	if err != nil {
		t.Fatalf("load scanner catalog: %v", err)
	}
	want := make(map[api.ScanCategory]bool)
	for _, entry := range cfg.Scanners {
		slot := api.ScanCategory(scancatalog.PrimaryCategory(entry.Categories))
		tags := scanoutput.SecurityCategories(slot)
		if !slices.Equal(tags, entry.CategoriesAPI()) {
			t.Errorf("scanner %s publishes %v but is registered for %v", entry.ID, tags, entry.Categories)
		}
		for _, tag := range entry.CategoriesAPI() {
			want[tag] = true
		}
	}
	for _, nonSlot := range append(api.AllScanCategoryValues(), "", "unknown-new-category") {
		if !nonSlot.IsSlot() && len(scanoutput.SecurityCategories(nonSlot)) != 0 {
			t.Errorf("non-slot %q published a scanner classification", nonSlot)
		}
	}
	for _, input := range [][]api.ScanCategory{{"all"}, {"all", "all"}, {"", "all", api.ScanCategorySecurity}} {
		got, err := scan.ResolveScanCategories(input)
		if err != nil {
			t.Fatalf("resolve category request %v: %v", input, err)
		}
		if len(want) == 0 || len(got) != len(want) {
			t.Fatalf("request %v resolved to %v, expected bundled categories %v", input, got, want)
		}
		seen := make(map[api.ScanCategory]bool)
		for _, category := range got {
			if !want[category] || seen[category] {
				t.Fatalf("unexpected or repeated category %q in %v", category, got)
			}
			seen[category] = true
		}
	}
}

func TestResolveScanCategoriesInvalid(t *testing.T) {
	_, err := scan.ResolveScanCategories([]api.ScanCategory{"nope"})
	if err == nil {
		t.Fatal("expected error for invalid category")
	}
}

func TestResolveScanCategoriesDefaultEmpty(t *testing.T) {
	got, err := scan.ResolveScanCategories(nil)
	if err != nil {
		t.Fatalf("ResolveScanCategories: %v", err)
	}
	if len(got) != 2 || got[0] != api.ScanCategorySecurity || got[1] != api.ScanCategorySecret {
		t.Fatalf("default = %v", got)
	}
}
