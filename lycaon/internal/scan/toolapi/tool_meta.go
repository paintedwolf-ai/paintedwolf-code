package toolapi

import (
	"sort"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// Host facts the scan handlers and their rejections need. Descriptions and
// argument schemas live in config/packs/painted-wolf/platform/tools/schemas/.

// scannerIDs returns the sorted IDs of the scanners.
func scannerIDs(metas []scanbase.ScannerMeta) []string {
	ids := make([]string, 0, len(metas))
	for _, m := range metas {
		if id := strings.TrimSpace(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// PackCategories returns the sorted names of the categories the scanners cover.
func PackCategories(metas []scanbase.ScannerMeta) []string {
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
