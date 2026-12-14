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

// FrameJSONL emits one compacted JSON object per line, newline-terminated,
// stopping at a complete record boundary within limit. Zero rows produces an
// empty JSONL file. If the first mandatory row cannot fit within limit, it
// refuses atomically with ErrRecordTooLarge.
func FrameJSONL(rows []json.RawMessage, limit int64, producerTruncated bool, originalTotal *int64) (FramedPayload, error) {
	if limit < 0 {
		return FramedPayload{}, fmt.Errorf("%w: negative byte ceiling", ErrQuotaExceeded)
	}
	var buf bytes.Buffer
	var included int64
	exportTruncated := false

	for i, row := range rows {
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, row); err != nil {
			return FramedPayload{}, fmt.Errorf("%w: invalid JSONL row %d: %v", ErrInvalidFormat, i, err)
		}
		recordLen := int64(compacted.Len() + 1) // + '\n'
		if int64(buf.Len())+recordLen > limit {
			if included == 0 {
				return FramedPayload{}, fmt.Errorf("%w: first JSONL record (%d bytes) exceeds %d-byte ceiling", ErrRecordTooLarge, recordLen, limit)
			}
			exportTruncated = true
			break
		}
		buf.Write(compacted.Bytes())
		buf.WriteByte('\n')
		included++
	}

	return FramedPayload{
		Format:            FormatJSONL,
		Bytes:             buf.Bytes(),
		Complete:          !producerTruncated && !exportTruncated,
		ProducerTruncated: producerTruncated,
		ExportTruncated:   exportTruncated,
		Rows:              &included,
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

// EnvelopeBuilder builds a valid JSON envelope for the included prefix of rows.
// When exportTruncated is true, the builder must embed explicit continuation
// metadata inside the returned JSON and return the continuation token/value.
type EnvelopeBuilder func(included []json.RawMessage, exportTruncated bool, nextOffset int) (encoded json.RawMessage, continuation any, err error)

// FrameJSONRowsEnvelope emits a valid JSON envelope containing the maximum
// number of whole rows (at least minRows) that fit within limit, with explicit
// continuation when partial export occurs. If even minRows cannot fit, it
// refuses atomically with ErrRecordTooLarge.
func FrameJSONRowsEnvelope(
	rows []json.RawMessage,
	limit int64,
	producerTruncated bool,
	originalTotal *int64,
	minRows int,
	build EnvelopeBuilder,
) (FramedPayload, error) {
	if limit < 0 {
		return FramedPayload{}, fmt.Errorf("%w: negative byte ceiling", ErrQuotaExceeded)
	}
	if build == nil {
		return FramedPayload{}, fmt.Errorf("%w: envelope builder is required", ErrInvalidFormat)
	}
	if minRows < 0 {
		minRows = 0
	}
	if minRows > len(rows) {
		minRows = len(rows)
	}

	// Fast path: try full export first.
	fullBytes, fullCont, err := build(rows, false, len(rows))
	if err != nil {
		return FramedPayload{}, err
	}
	fullTrimmed := bytes.TrimSpace(fullBytes)
	if len(fullTrimmed) == 0 || !json.Valid(fullTrimmed) {
		return FramedPayload{}, fmt.Errorf("%w: envelope builder produced invalid JSON", ErrInvalidFormat)
	}
	if int64(len(fullTrimmed)) <= limit {
		count := int64(len(rows))
		return FramedPayload{
			Format:            FormatJSON,
			Bytes:             append([]byte(nil), fullTrimmed...),
			Complete:          !producerTruncated,
			ProducerTruncated: producerTruncated,
			ExportTruncated:   false,
			Rows:              &count,
			OriginalTotal:     cloneInt64Ptr(originalTotal),
			Continuation:      fullCont,
		}, nil
	}

	// Binary search for the largest k in [minRows, len(rows)-1] that fits.
	lo := minRows
	hi := len(rows) - 1
	bestCount := -1
	var bestBytes []byte
	var bestCont any

	for lo <= hi {
		mid := lo + (hi-lo)/2
		candidate, cont, buildErr := build(rows[:mid], true, mid)
		if buildErr != nil {
			return FramedPayload{}, buildErr
		}
		trimmed := bytes.TrimSpace(candidate)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return FramedPayload{}, fmt.Errorf("%w: partial envelope builder produced invalid JSON", ErrInvalidFormat)
		}
		if int64(len(trimmed)) <= limit {
			bestCount = mid
			bestBytes = append([]byte(nil), trimmed...)
			bestCont = cont
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	if bestCount < 0 {
		return FramedPayload{}, fmt.Errorf("%w: minimum JSON envelope (%d rows) exceeds %d-byte ceiling", ErrRecordTooLarge, minRows, limit)
	}
	count := int64(bestCount)
	return FramedPayload{
		Format:            FormatJSON,
		Bytes:             bestBytes,
		Complete:          false,
		ProducerTruncated: producerTruncated,
		ExportTruncated:   true,
		Rows:              &count,
		OriginalTotal:     cloneInt64Ptr(originalTotal),
		Continuation:      bestCont,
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
