package scratchexport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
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

// PartialContinuation describes an advancing continuation position for a
// partial JSON envelope export, resuming at the first omitted item.
type PartialContinuation struct {
	NextOffset int    `json:"next_offset,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"`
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
// nextOffset is StartOffset + len(included), pointing at the first omitted item.
// When exportTruncated is true, the builder must embed explicit advancing
// continuation metadata in the returned JSON and return a non-nil continuation.
type EnvelopeBuilder func(included []json.RawMessage, exportTruncated bool, nextOffset int) (encoded json.RawMessage, continuation any, err error)

// RowsEnvelopeOptions configures bounded partial-envelope JSON framing.
type RowsEnvelopeOptions struct {
	// StartOffset is the starting offset of rows[0] within the pinned selection
	// (e.g. from an explicit page offset or cursor). Continuation advances from
	// StartOffset + includedCount so resumption begins at the first omitted item.
	StartOffset int
	// ExplicitLimit, when > 0, caps the selection to the caller's explicit page
	// or evidence window without ever widening it.
	ExplicitLimit int
	// MinRows is the minimum number of rows required for a valid export.
	MinRows int
	// ProducerTruncated reports whether the producer itself truncated the result.
	ProducerTruncated bool
	// OriginalTotal is the known total row count, or nil when unknown.
	OriginalTotal *int64
}

// FrameJSONRowsEnvelope emits a valid JSON envelope containing the maximum
// number of whole rows (at least opts.MinRows) that fit within limit.
// It bounds the candidate prefix by byte budget BEFORE invoking build so an
// arbitrarily large pinned selection is never materialized into a huge envelope,
// requires a valid advancing continuation whenever partial export occurs, and
// refuses atomically with ErrRecordTooLarge if the minimum envelope cannot fit.
func FrameJSONRowsEnvelope(
	rows []json.RawMessage,
	limit int64,
	opts RowsEnvelopeOptions,
	build EnvelopeBuilder,
) (FramedPayload, error) {
	if limit < 0 {
		return FramedPayload{}, fmt.Errorf("%w: negative byte ceiling", ErrQuotaExceeded)
	}
	if build == nil {
		return FramedPayload{}, fmt.Errorf("%w: envelope builder is required", ErrInvalidFormat)
	}
	if opts.StartOffset < 0 {
		return FramedPayload{}, fmt.Errorf("%w: negative start offset", ErrInvalidFormat)
	}

	// Never widen an explicit page or evidence window.
	selected := rows
	if opts.ExplicitLimit > 0 && len(selected) > opts.ExplicitLimit {
		selected = selected[:opts.ExplicitLimit]
	}

	minRows := opts.MinRows
	if minRows < 0 {
		minRows = 0
	}
	if minRows > len(selected) {
		minRows = len(selected)
	}

	// Pre-bound the maximum candidate row count before invoking build so we
	// never materialize an arbitrarily large full body under a small ceiling.
	maxFit := boundRowPrefixByBytes(selected, limit)
	if maxFit < minRows {
		return FramedPayload{}, fmt.Errorf("%w: minimum JSON envelope (%d rows) exceeds %d-byte ceiling", ErrRecordTooLarge, minRows, limit)
	}

	// Only attempt the non-truncated full build when every selected row's raw
	// bytes can fit under limit.
	if maxFit == len(selected) {
		fullBytes, fullCont, err := build(selected, false, opts.StartOffset+len(selected))
		if err != nil {
			return FramedPayload{}, err
		}
		fullTrimmed := bytes.TrimSpace(fullBytes)
		if len(fullTrimmed) == 0 || !json.Valid(fullTrimmed) {
			return FramedPayload{}, fmt.Errorf("%w: envelope builder produced invalid JSON", ErrInvalidFormat)
		}
		if int64(len(fullTrimmed)) <= limit {
			count := int64(len(selected))
			return FramedPayload{
				Format:            FormatJSON,
				Bytes:             append([]byte(nil), fullTrimmed...),
				Complete:          !opts.ProducerTruncated,
				ProducerTruncated: opts.ProducerTruncated,
				ExportTruncated:   false,
				Rows:              &count,
				OriginalTotal:     cloneInt64Ptr(opts.OriginalTotal),
				Continuation:      fullCont,
			}, nil
		}
		// Full envelope overhead pushed it over limit; partial search starts below len(selected).
		maxFit = len(selected) - 1
	}

	if len(selected) == 0 || maxFit < minRows {
		return FramedPayload{}, fmt.Errorf("%w: minimum JSON envelope (%d rows) exceeds %d-byte ceiling", ErrRecordTooLarge, minRows, limit)
	}

	// Binary search for the largest k in [minRows, maxFit] that fits with a valid
	// advancing continuation resuming at StartOffset + k.
	lo := minRows
	hi := maxFit
	bestCount := -1
	var bestBytes []byte
	var bestCont any

	for lo <= hi {
		mid := lo + (hi-lo)/2
		nextOffset := opts.StartOffset + mid
		candidate, cont, buildErr := build(selected[:mid], true, nextOffset)
		if buildErr != nil {
			return FramedPayload{}, buildErr
		}
		trimmed := bytes.TrimSpace(candidate)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return FramedPayload{}, fmt.Errorf("%w: partial envelope builder produced invalid JSON", ErrInvalidFormat)
		}
		if err := validatePartialContinuation(cont, opts.StartOffset, nextOffset, mid); err != nil {
			return FramedPayload{}, err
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
		ProducerTruncated: opts.ProducerTruncated,
		ExportTruncated:   true,
		Rows:              &count,
		OriginalTotal:     cloneInt64Ptr(opts.OriginalTotal),
		Continuation:      bestCont,
	}, nil
}

// boundRowPrefixByBytes returns the largest prefix count k <= len(rows) whose
// raw byte lengths (plus minimum comma separators) do not exceed limit.
func boundRowPrefixByBytes(rows []json.RawMessage, limit int64) int {
	var sum int64
	for i, row := range rows {
		n := int64(len(bytes.TrimSpace(row)))
		if i > 0 {
			n++ // ',' separator in JSON array
		}
		if sum+n > limit {
			return i
		}
		sum += n
	}
	return len(rows)
}

func validatePartialContinuation(cont any, startOffset, expectedNextOffset, included int) error {
	if cont == nil {
		return fmt.Errorf("%w: partial JSON envelope requires an explicit continuation", ErrInvalidFormat)
	}
	switch c := cont.(type) {
	case PartialContinuation:
		return validatePartialContinuationStruct(c, startOffset, expectedNextOffset, included)
	case *PartialContinuation:
		if c == nil {
			return fmt.Errorf("%w: partial JSON envelope requires an explicit continuation", ErrInvalidFormat)
		}
		return validatePartialContinuationStruct(*c, startOffset, expectedNextOffset, included)
	case string:
		if strings.TrimSpace(c) == "" {
			return fmt.Errorf("%w: partial JSON envelope continuation cursor is empty", ErrInvalidFormat)
		}
		return nil
	case map[string]any:
		if len(c) == 0 {
			return fmt.Errorf("%w: partial JSON envelope continuation is empty", ErrInvalidFormat)
		}
		if rawNext, ok := c["next_offset"]; ok {
			got, okNum := asInt(rawNext)
			if !okNum || got != expectedNextOffset || (included > 0 && got <= startOffset) {
				return fmt.Errorf("%w: partial continuation next_offset=%v does not resume at %d", ErrInvalidFormat, rawNext, expectedNextOffset)
			}
		} else if rawCur, ok := c["next_cursor"]; ok {
			s, okStr := rawCur.(string)
			if !okStr || strings.TrimSpace(s) == "" {
				return fmt.Errorf("%w: partial continuation next_cursor is empty", ErrInvalidFormat)
			}
		}
		return nil
	default:
		return nil
	}
}

func validatePartialContinuationStruct(c PartialContinuation, startOffset, expectedNextOffset, included int) error {
	hasCursor := strings.TrimSpace(c.NextCursor) != ""
	if !hasCursor && c.NextOffset != expectedNextOffset {
		return fmt.Errorf("%w: partial continuation next_offset=%d does not resume at %d", ErrInvalidFormat, c.NextOffset, expectedNextOffset)
	}
	if !hasCursor && included > 0 && c.NextOffset <= startOffset {
		return fmt.Errorf("%w: partial continuation next_offset=%d did not advance past %d", ErrInvalidFormat, c.NextOffset, startOffset)
	}
	if hasCursor && c.NextOffset != 0 && c.NextOffset != expectedNextOffset {
		return fmt.Errorf("%w: partial continuation next_offset=%d does not resume at %d", ErrInvalidFormat, c.NextOffset, expectedNextOffset)
	}
	return nil
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), float64(int(n)) == n
	default:
		return 0, false
	}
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
