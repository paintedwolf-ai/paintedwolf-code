package runeclamp

import "unicode/utf8"

// TruncatedSuffix is recognized by tool-output debug capture.
const TruncatedSuffix = "\n" + Marker + "[truncated]"

type fitMode uint8

const (
	fitHead fitMode = iota
	fitTail
	fitMiddle
)

// CutBytes returns the longest UTF-8 prefix within maxBytes, without a marker.
func CutBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// CutBytesTail returns the longest UTF-8 suffix within maxBytes, without a marker.
func CutBytesTail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// fitBytes is the single implementation for byte-budget clamping with a marker:
// the result (marker included) is never longer than maxBytes, is valid UTF-8
// for valid UTF-8 input and marker, carries marker whenever text is dropped
// and len(marker) <= maxBytes, and omits marker when len(marker) > maxBytes.
func fitBytes(s string, maxBytes int, marker string, mode fitMode) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if len(marker) > maxBytes {
		if mode == fitTail {
			return CutBytesTail(s, maxBytes)
		}
		return CutBytes(s, maxBytes)
	}
	budget := maxBytes - len(marker)
	switch mode {
	case fitTail:
		return marker + CutBytesTail(s, budget)
	case fitMiddle:
		head := budget / 2
		return CutBytes(s, head) + marker + CutBytesTail(s, budget-head)
	default:
		return CutBytes(s, budget) + marker
	}
}

// FitBytes returns a UTF-8 prefix of s with Marker counted within maxBytes.
func FitBytes(s string, maxBytes int) string {
	return fitBytes(s, maxBytes, Marker, fitHead)
}

// FitBytesTail returns a UTF-8 suffix of s with Marker counted within maxBytes.
func FitBytesTail(s string, maxBytes int) string {
	return fitBytes(s, maxBytes, Marker, fitTail)
}

// FitBytesMiddle keeps both ends of s with Marker counted within maxBytes.
func FitBytesMiddle(s string, maxBytes int) string {
	return fitBytes(s, maxBytes, Marker, fitMiddle)
}

// FitBytesWithMarker returns a UTF-8 prefix of s with marker counted within maxBytes.
func FitBytesWithMarker(s string, maxBytes int, marker string) string {
	return fitBytes(s, maxBytes, marker, fitHead)
}

// FitBytesTailWithMarker returns a UTF-8 suffix of s with marker counted within maxBytes.
func FitBytesTailWithMarker(s string, maxBytes int, marker string) string {
	return fitBytes(s, maxBytes, marker, fitTail)
}

// FitBytesMiddleWithMarker keeps both ends of s with marker counted within maxBytes.
func FitBytesMiddleWithMarker(s string, maxBytes int, marker string) string {
	return fitBytes(s, maxBytes, marker, fitMiddle)
}

// ClampBytes keeps at most maxBytes plus Marker when truncated.
// Kept while remaining callers transition to FitBytes.
func ClampBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := CutBytes(s, maxBytes)
	if cut == "" {
		return ""
	}
	return cut + Marker
}

// ClampBytesTail keeps the end of s, marking what was dropped from the front.
// Kept while remaining callers transition to FitBytesTail.
func ClampBytesTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := CutBytesTail(s, maxBytes)
	if cut == "" {
		return ""
	}
	return Marker + cut
}

// ClampBytesMiddle keeps both ends and counts Marker within the byte budget.
func ClampBytesMiddle(s string, maxBytes int) string {
	return FitBytesMiddle(s, maxBytes)
}
