package toolsecrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const unsafeScrubPlaceholder = "[redacted]"

// ReferenceEchoesInError rewrites resolved values a failing consumer echoed
// into its reject data, observation, or wrapped/joined error text while
// preserving safe classification and ensuring Unwrap never exposes an
// unscreened cause. Any composite typed value in reject.Data that cannot be
// safely traversed and scrubbed fails closed to a redaction placeholder.
func ReferenceEchoesInError(secrets *secretcap.Resolution, err error) error {
	if err == nil || secrets == nil {
		return err
	}
	_, scrubbed := scrubErrorTree(secrets, err)
	return scrubbed
}

// scrubErrorTree reports whether it replaced err. Errors are never compared:
// a joined error may hold a type that cannot be.
func scrubErrorTree(secrets *secretcap.Resolution, err error) (replaced bool, scrubbed error) {
	if err == nil {
		return false, nil
	}
	switch typed := err.(type) { //nolint:errorlint // Each node of the tree is visited by its own type.
	case *toolrejection.ToolReject:
		scrubToolReject(secrets, typed)
		return false, err
	case interface{ Unwrap() []error }:
		children := slices.Clone(typed.Unwrap())
		changed := false
		for i, child := range children {
			childReplaced, scrubbedChild := scrubErrorTree(secrets, child)
			changed = changed || childReplaced
			children[i] = scrubbedChild
		}
		if changed {
			return true, errors.Join(children...)
		}
		return scrubErrorLeaf(secrets, err)
	}
	inner := errors.Unwrap(err)
	if inner == nil {
		return scrubErrorLeaf(secrets, err)
	}
	innerReplaced, scrubbedInner := scrubErrorTree(secrets, inner)
	if text, echoed := echoedText(secrets, err); innerReplaced || echoed {
		return true, echoRewrittenError{text: text, err: scrubbedInner}
	}
	return false, err
}

// echoedText returns err's text with every resolved value replaced by its
// reference, and whether it held one.
func echoedText(secrets *secretcap.Resolution, err error) (text string, echoed bool) {
	if text = secrets.ReferenceEchoes(err.Error()); text != err.Error() {
		return text, true
	}
	return text, false
}

func scrubErrorLeaf(secrets *secretcap.Resolution, err error) (replaced bool, scrubbed error) {
	if text, echoed := echoedText(secrets, err); echoed {
		return true, scrubbedLeafError{text: text, sentinel: err}
	}
	return false, err
}

func scrubToolReject(secrets *secretcap.Resolution, reject *toolrejection.ToolReject) {
	if reject == nil {
		return
	}
	if reject.Data != nil {
		if scrubbed, ok := scrubStructuredValue(secrets, reject.Data).(map[string]any); ok {
			reject.Data = scrubbed
		} else {
			reject.Data = map[string]any{"detail": unsafeScrubPlaceholder}
		}
	}
	if reject.Observation != "" {
		reject.Observation = secrets.ReferenceEchoes(reject.Observation)
	}
}

func scrubStructuredValue(secrets *secretcap.Resolution, value any) any {
	switch v := value.(type) {
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return v
	case json.Number:
		raw := v.String()
		if rewritten := secrets.ReferenceEchoes(raw); rewritten != raw {
			return rewritten
		}
		return v
	case string:
		return secrets.ReferenceEchoes(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[secrets.ReferenceEchoes(key)] = scrubStructuredValue(secrets, child)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(v))
		for key, child := range v {
			out[secrets.ReferenceEchoes(key)] = secrets.ReferenceEchoes(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = scrubStructuredValue(secrets, child)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, child := range v {
			out[i] = secrets.ReferenceEchoes(child)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, child := range v {
			if m, ok := scrubStructuredValue(secrets, child).(map[string]any); ok {
				out[i] = m
			} else {
				out[i] = map[string]any{"detail": unsafeScrubPlaceholder}
			}
		}
		return out
	case error:
		return secrets.ReferenceEchoes(v.Error())
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return unsafeScrubPlaceholder
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err != nil {
			return unsafeScrubPlaceholder
		}
		return scrubStructuredValue(secrets, decoded)
	}
}

// echoRewrittenError keeps a scrubbed cause for classification while its text carries references.
type echoRewrittenError struct {
	text string
	err  error
}

func (e echoRewrittenError) Error() string { return e.text }

func (e echoRewrittenError) Unwrap() error { return e.err }

// scrubbedLeafError preserves sentinel classification via errors.Is without
// exposing the raw unscreened leaf error through Unwrap.
type scrubbedLeafError struct {
	text     string
	sentinel error
}

func (e scrubbedLeafError) Error() string { return e.text }

func (e scrubbedLeafError) Is(target error) bool { return errors.Is(e.sentinel, target) }
