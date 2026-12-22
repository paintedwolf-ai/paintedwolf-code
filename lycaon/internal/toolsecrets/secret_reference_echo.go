package toolsecrets

import (
	"bytes"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const unsafeScrubPlaceholder = "[redacted]"

// ReferenceEchoesInError rewrites resolved values a failing consumer echoed
// into its reject data, observation, or wrapped error text while preserving
// safe classification. Any composite typed value in reject.Data that cannot be
// safely traversed and scrubbed fails closed to a redaction placeholder.
func ReferenceEchoesInError(secrets *secretcap.Resolution, err error) error {
	if err == nil || secrets == nil {
		return err
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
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
	if text := secrets.ReferenceEchoes(err.Error()); text != err.Error() {
		return echoRewrittenError{text: text, err: err}
	}
	return err
}

func scrubStructuredValue(secrets *secretcap.Resolution, value any) any {
	switch v := value.(type) {
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return v
	case json.Number:
		return json.Number(secrets.ReferenceEchoes(v.String()))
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

// echoRewrittenError keeps the cause for classification while its text carries references.
type echoRewrittenError struct {
	text string
	err  error
}

func (e echoRewrittenError) Error() string { return e.text }

func (e echoRewrittenError) Unwrap() error { return e.err }
