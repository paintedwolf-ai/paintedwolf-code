package oarcopy

import "strings"

// ReviewDetails is a sealed carrier for authoritative review refusal observations
// produced by internal/workflow/review, kept separate from untrusted diagnostic metadata.
type ReviewDetails struct {
	sourceSymbol  string
	values        map[string]any
	authenticated bool
}

// NewReviewDetails mints an authenticated ReviewDetails carrier for the review refusal domain.
// Mutable slices and maps are deep-copied on capture so later caller mutations cannot alter
// the observation. Provenance is enforced by forbidden-calls/review-details-minted-only-in-review-domain.
func NewReviewDetails(sourceSymbol string, values map[string]any) *ReviewDetails {
	return &ReviewDetails{
		sourceSymbol:  strings.TrimSpace(sourceSymbol),
		values:        deepCopyReviewMap(values),
		authenticated: true,
	}
}

// Authenticated reports whether d was minted through NewReviewDetails rather than a zero literal.
func (d *ReviewDetails) Authenticated() bool {
	return d != nil && d.authenticated
}

// SourceSymbol returns the bound producer symbol for d.
func (d *ReviewDetails) SourceSymbol() string {
	if d == nil {
		return ""
	}
	return d.sourceSymbol
}

// Value returns a deep-copied projected review fact by its published OAR name.
func (d *ReviewDetails) Value(name string) (any, bool) {
	if d == nil || d.values == nil {
		return nil, false
	}
	v, ok := d.values[name]
	if !ok {
		return nil, false
	}
	return deepCopyReviewValue(v), true
}

// CloneValues returns a deep copy of the projected review fact map.
func (d *ReviewDetails) CloneValues() map[string]any {
	if d == nil {
		return nil
	}
	return deepCopyReviewMap(d.values)
}

func deepCopyReviewMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = deepCopyReviewValue(v)
	}
	return out
}

func deepCopyReviewValue(v any) any {
	switch x := v.(type) {
	case []string:
		if x == nil {
			return []string(nil)
		}
		out := make([]string, len(x))
		copy(out, x)
		return out
	case map[string]any:
		return deepCopyReviewMap(x)
	case []map[string]any:
		if x == nil {
			return []map[string]any(nil)
		}
		out := make([]map[string]any, len(x))
		for i, item := range x {
			out[i] = deepCopyReviewMap(item)
		}
		return out
	case []any:
		if x == nil {
			return []any(nil)
		}
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCopyReviewValue(item)
		}
		return out
	default:
		return v
	}
}
