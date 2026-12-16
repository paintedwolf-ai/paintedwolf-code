package reviewdetails

import (
	"fmt"
	"sort"

	"github.com/lycaon/lycaon/internal/workflow/review/internal/reviewmint"
)

// ProducerSymbol is the sole authoritative producer symbol for review refusal details.
const ProducerSymbol = "github.com/lycaon/lycaon/internal/workflow/review.rejectSubmitVerdict"

// Details is the single concrete sealed carrier for authoritative review refusal
// observations produced exclusively by internal/workflow/review, kept separate from
// untrusted diagnostic metadata.
type Details struct {
	values        map[string]any
	authenticated bool
}

// Mint validates and seals an authenticated Details carrier for the review refusal domain.
// It requires a valid non-zero reviewmint.Permit (importable only under internal/workflow/review),
// rejects zero/unauthenticated permits, accepts only facts declared with review_detail in
// oar-profile.yaml matching their declared Go types, and deep-copies mutable slices and maps.
func Mint(permit reviewmint.Permit, values map[string]any) (*Details, error) {
	if !permit.Valid() {
		return nil, fmt.Errorf("reviewdetails: unauthenticated mint permit")
	}
	if len(values) == 0 {
		if values == nil {
			return &Details{authenticated: true}, nil
		}
		return &Details{values: map[string]any{}, authenticated: true}, nil
	}
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	sort.Strings(names)
	copied := make(map[string]any, len(values))
	for _, k := range names {
		wantType, ok := declaredFactTypes[k]
		if !ok {
			return nil, fmt.Errorf("reviewdetails: fact %q is not a declared review detail", k)
		}
		v := values[k]
		if !matchesDeclaredType(wantType, v) {
			return nil, fmt.Errorf("reviewdetails: fact %q has type %T, want %s", k, v, wantType)
		}
		copied[k] = deepCopyReviewValue(v)
	}
	return &Details{
		values:        copied,
		authenticated: true,
	}, nil
}

func matchesDeclaredType(wantType string, v any) bool {
	switch wantType {
	case "string":
		_, ok := v.(string)
		return ok
	case "int":
		switch v.(type) {
		case int, int64:
			return true
		default:
			return false
		}
	case "list<string>":
		_, ok := v.([]string)
		return ok
	default:
		return false
	}
}

// Authenticated reports whether d was minted through Mint rather than a zero literal.
func (d *Details) Authenticated() bool {
	return d != nil && d.authenticated
}

// SourceSymbol returns the fixed review producer symbol when d is authenticated, or "".
func (d *Details) SourceSymbol() string {
	if !d.Authenticated() {
		return ""
	}
	return ProducerSymbol
}

// Value returns a deep-copied projected review fact by its published OAR name.
func (d *Details) Value(name string) (any, bool) {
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
func (d *Details) CloneValues() map[string]any {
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
