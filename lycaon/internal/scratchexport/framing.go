package scratchexport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// Format identifies the serialized representation written to session scratch.
type Format string

const (
	FormatText  Format = "text"
	FormatJSONL Format = "jsonl"
	FormatJSON  Format = "json"
)

// Valid reports whether f is a supported scratch export format.
func (f Format) Valid() bool {
	return f == FormatText || f == FormatJSONL || f == FormatJSON
}

// FramedPayload is a boundary-safe, ceiling-bounded export body ready to stage.
type FramedPayload struct {
	Format            Format
	Bytes             []byte
	Complete          bool
	ProducerTruncated bool
	ExportTruncated   bool
	Lines             *int64
	Rows              *int64
	OriginalTotal     *int64
	Continuation      any
	// Origin, when non-nil, overrides PublishRequest.Origin so producers can
	// bind provenance strictly to the records included after framing.
	Origin *OriginInput
}

// FrameText bounds UTF-8 text to limit without splitting a multi-byte UTF-8
// rune. If non-empty input cannot fit even one complete rune within limit, it
// refuses atomically with ErrRecordTooLarge.
func FrameText(input []byte, limit int64, producerTruncated bool, originalTotal *int64) (FramedPayload, error) {
	if limit < 0 {
		return FramedPayload{}, fmt.Errorf("%w: negative byte ceiling", ErrQuotaExceeded)
	}
	out := input
	exportTruncated := false
	if int64(len(input)) > limit {
		if limit == 0 {
			return FramedPayload{}, fmt.Errorf("%w: text export cannot fit in 0 bytes", ErrRecordTooLarge)
		}
		cut := trimToUTF8Boundary(input, int(limit))
		if cut == 0 {
			return FramedPayload{}, fmt.Errorf("%w: first UTF-8 rune exceeds %d-byte ceiling", ErrRecordTooLarge, limit)
		}
		out = input[:cut]
		exportTruncated = true
	}
	lines := countTextLines(out)
	return FramedPayload{
		Format:            FormatText,
		Bytes:             out,
		Complete:          !producerTruncated && !exportTruncated,
		ProducerTruncated: producerTruncated,
		ExportTruncated:   exportTruncated,
		Lines:             &lines,
		OriginalTotal:     cloneInt64Ptr(originalTotal),
	}, nil
}

// FrameJSONEnvelope validates a single indivisible JSON envelope and refuses
// atomically with ErrRecordTooLarge if it exceeds limit.
func FrameJSONEnvelope(raw json.RawMessage, limit int64, producerTruncated bool, originalTotal *int64, rows *int64, continuation any) (FramedPayload, error) {
	if limit < 0 {
		return FramedPayload{}, fmt.Errorf("%w: negative byte ceiling", ErrQuotaExceeded)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return FramedPayload{}, fmt.Errorf("%w: payload is not valid JSON", ErrInvalidFormat)
	}
	if int64(len(trimmed)) > limit {
		return FramedPayload{}, fmt.Errorf("%w: JSON envelope (%d bytes) exceeds %d-byte ceiling", ErrRecordTooLarge, len(trimmed), limit)
	}
	return FramedPayload{
		Format:            FormatJSON,
		Bytes:             append([]byte(nil), trimmed...),
		Complete:          !producerTruncated,
		ProducerTruncated: producerTruncated,
		ExportTruncated:   false,
		Rows:              cloneInt64Ptr(rows),
		OriginalTotal:     cloneInt64Ptr(originalTotal),
		Continuation:      continuation,
	}, nil
}

func trimToUTF8Boundary(b []byte, limit int) int {
	if limit >= len(b) {
		return len(b)
	}
	if limit <= 0 {
		return 0
	}
	// Walk back past any trailing UTF-8 continuation bytes (10xxxxxx) to the
	// start of the final rune, then include that rune only if it is complete
	// within b[:limit].
	i := limit
	for i > 0 && !utf8.RuneStart(b[i-1]) {
		i--
	}
	if i == 0 {
		return 0
	}
	start := i - 1
	r, size := utf8.DecodeRune(b[start:limit])
	if r == utf8.RuneError && size == 1 {
		// Incomplete multi-byte sequence at the cut boundary: exclude it.
		if start+utf8.UTFMax > limit && !utf8.FullRune(b[start:limit]) {
			return start
		}
	}
	if start+size <= limit {
		return start + size
	}
	return start
}

func countTextLines(b []byte) int64 {
	if len(b) == 0 {
		return 0
	}
	lines := int64(bytes.Count(b, []byte{'\n'}))
	if b[len(b)-1] != '\n' {
		lines++
	}
	return lines
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
