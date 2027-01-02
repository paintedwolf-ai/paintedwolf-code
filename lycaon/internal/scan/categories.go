package scan

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

const CategoryAll = "all"

var ErrInvalidScanCategory = errors.New("invalid scan category")

// PackScanCategories are the broad host-scan categories used when agents request "all".
func PackScanCategories() []api.ScanCategory {
	return append([]api.ScanCategory{api.ScanCategorySecurity}, api.ScanCategorySlotValues()...)
}

// ResolveScanCategories normalizes agent/API category requests.
// Empty input defaults to security+secret. "all" expands to PackScanCategories.
func ResolveScanCategories(in []api.ScanCategory) ([]api.ScanCategory, error) {
	if len(in) == 0 {
		return api.ScanCategoryRequestDefaultValues(), nil
	}
	wantAll := false
	out := make([]api.ScanCategory, 0, len(in))
	for _, c := range in {
		s := strings.TrimSpace(string(c))
		if s == "" {
			continue
		}
		if s == CategoryAll {
			wantAll = true
			continue
		}
		cat := api.ScanCategory(s)
		if !api.IsKnownScanCategory(cat) {
			return nil, fmt.Errorf("%w %q (valid: %s, or all)", ErrInvalidScanCategory, s, api.ScanCategoryList())
		}
		out = append(out, cat)
	}
	if wantAll {
		return NormalizeCategories(PackScanCategories()), nil
	}
	if len(out) == 0 {
		return api.ScanCategoryRequestDefaultValues(), nil
	}
	return NormalizeCategories(out), nil
}

// SameCategories compares category sets as multisets, ignoring order.
func SameCategories(left, right []api.ScanCategory) bool {
	if len(left) != len(right) {
		return false
	}
	seen := make(map[api.ScanCategory]int, len(left))
	for _, category := range left {
		seen[category]++
	}
	for _, category := range right {
		seen[category]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}
