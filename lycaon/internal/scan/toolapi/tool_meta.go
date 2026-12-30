package toolapi

import (
	"sort"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// Host facts the scan handlers and their rejections need. Descriptions and
// argument schemas live in config/packs/painted-wolf/platform/tools/schemas/.

// ScannerIDs returns the sorted IDs of the scanners.
func ScannerIDs(scanners []scanbase.ScannerMeta) []string {
	ids := make([]string, 0, len(scanners))
	for _, m := range scanners {
		if id := strings.TrimSpace(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// PackCategories returns the sorted category names the scanners cover.
func PackCategories(scanners []scanbase.ScannerMeta) []string {
	seen := make(map[api.ScanCategory]bool)
	for _, meta := range scanners {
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

func packCategoryHintList(scanners []scanbase.ScannerMeta) string {
	cats := PackCategories(scanners)
	cats = append(cats, scanbase.CategoryAll)
	sort.Strings(cats)
	return strings.Join(cats, ", ")
}

// RegistryPackCategories returns sorted category names that have at least one host engine.
func RegistryPackCategories(reg scanbase.CodeScannerRegistry) []string {
	if reg == nil {
		return nil
	}
	scanners, err := reg.List()
	if err != nil {
		return nil
	}
	return PackCategories(scanners)
}
