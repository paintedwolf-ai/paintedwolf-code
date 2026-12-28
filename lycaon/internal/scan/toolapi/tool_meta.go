package toolapi

import (
	"sort"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// Host facts the scan handlers and their rejections need. Descriptions and
// argument schemas live in config/packs/painted-wolf/platform/tools/schemas/.

type visibleScannerLister interface {
	ListVisible(categories ...api.ScanCategory) ([]scanbase.ScannerMeta, error)
}

func listVisibleScanners(reg scanbase.CodeScannerRegistry) ([]scanbase.ScannerMeta, error) {
	if reg == nil {
		return nil, nil
	}
	if lister, ok := reg.(visibleScannerLister); ok {
		return lister.ListVisible()
	}
	return reg.List(), nil
}

func filterMetasByCategories(metas []scanbase.ScannerMeta, categories []api.ScanCategory) []scanbase.ScannerMeta {
	if len(categories) == 0 {
		return metas
	}
	want := make(map[api.ScanCategory]bool, len(categories))
	for _, c := range categories {
		want[c] = true
	}
	var out []scanbase.ScannerMeta
	for _, m := range metas {
		for _, c := range m.Categories {
			if want[c] {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

func scannerIDsFromMetas(metas []scanbase.ScannerMeta) []string {
	ids := make([]string, 0, len(metas))
	for _, m := range metas {
		if id := strings.TrimSpace(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func packCategoriesFromMetas(metas []scanbase.ScannerMeta) []string {
	seen := make(map[api.ScanCategory]bool)
	for _, meta := range metas {
		for _, c := range meta.Categories {
			seen[c] = true
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, string(c))
	}
	sort.Strings(out)
	return out
}

func packCategoryHintListFromMetas(metas []scanbase.ScannerMeta) string {
	cats := packCategoriesFromMetas(metas)
	cats = append(cats, scanbase.CategoryAll)
	sort.Strings(cats)
	return strings.Join(cats, ", ")
}

// RegistryScannerIDs returns sorted scanner IDs from the registry (empty filter = all).
func RegistryScannerIDs(reg scanbase.CodeScannerRegistry) []string {
	if reg == nil {
		return nil
	}
	return scannerIDsFromMetas(reg.List())
}

// RegistryPackCategories returns sorted category names that have at least one host engine.
func RegistryPackCategories(reg scanbase.CodeScannerRegistry) []string {
	if reg == nil {
		return nil
	}
	return packCategoriesFromMetas(reg.List())
}
