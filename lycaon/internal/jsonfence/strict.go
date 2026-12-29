package jsonfence

// ParseStrict decodes envelope-only assistant content. Hybrid bodies with prose
// or multiple blocks outside a single JSON payload are rejected before decode runs.
func ParseStrict[T any](content string, tryDecode func(string) (T, bool)) (T, bool) {
	var zero T
	if tryDecode == nil {
		return zero, false
	}
	payload, ok := singleEnvelopePayload(content)
	if !ok {
		return zero, false
	}
	return tryDecode(payload)
}
