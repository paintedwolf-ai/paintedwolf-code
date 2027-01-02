package reviewdetails

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/workflow/review/internal/reviewmint"
)

// ProducerSymbol is the sole authoritative producer symbol for review refusal details.
const ProducerSymbol = "github.com/lycaon/lycaon/internal/workflow/review.refuseVerdict"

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
		if !wantType.AcceptsGoValue(v) {
			return nil, fmt.Errorf("reviewdetails: fact %q has type %T, want %s", k, v, wantType)
		}
		copied[k] = deepCopyReviewValue(v)
	}
	return &Details{
		values:        copied,
		authenticated: true,
	}, nil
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

// MarshalJSON encodes authenticated review details for durable host storage.
func (d *Details) MarshalJSON() ([]byte, error) {
	if !d.Authenticated() {
		return nil, fmt.Errorf("reviewdetails: cannot marshal unauthenticated details")
	}
	if d.values == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(d.values)
}

// UnmarshalJSON restores stored review details, validating every fact against
// the declared review detail catalog and its Go type.
func (d *Details) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		*d = Details{}
		return nil
	}
	var decoded map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return fmt.Errorf("reviewdetails: decode stored details: %w", err)
	}
	if decoded == nil {
		*d = Details{authenticated: true}
		return nil
	}
	validated := make(map[string]any, len(decoded))
	names := make([]string, 0, len(decoded))
	for k := range decoded {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		wantType, ok := declaredFactTypes[k]
		if !ok {
			return fmt.Errorf("reviewdetails: fact %q is not a declared review detail", k)
		}
		v, err := coerceDeclaredValue(k, decoded[k], wantType)
		if err != nil {
			return err
		}
		if !wantType.AcceptsGoValue(v) {
			return fmt.Errorf("reviewdetails: fact %q has type %T, want %s", k, v, wantType)
		}
		validated[k] = deepCopyReviewValue(v)
	}
	d.values = validated
	d.authenticated = true
	return nil
}

func coerceDeclaredValue(name string, raw any, wantType oarcore.FactType) (any, error) {
	switch wantType {
	case oarcore.TypeInt:
		n, ok := raw.(json.Number)
		if !ok {
			return nil, fmt.Errorf("reviewdetails: fact %q has type %T, want %s", name, raw, wantType)
		}
		i64, err := n.Int64()
		if err != nil || i64 < math.MinInt || i64 > math.MaxInt {
			return nil, fmt.Errorf("reviewdetails: fact %q integer %q out of range", name, n)
		}
		return int(i64), nil
	case oarcore.TypeListString:
		if raw == nil {
			return []string(nil), nil
		}
		items, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("reviewdetails: fact %q has type %T, want %s", name, raw, wantType)
		}
		out := make([]string, len(items))
		for i, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("reviewdetails: fact %q[%d] has type %T, want string", name, i, item)
			}
			out[i] = s
		}
		return out, nil
	default:
		return raw, nil
	}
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
