package evidence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// SourceDelivery is an actual delivered exact source window. Retained output and
// capture pins alone never construct this fact or advance an editor read basis.
type SourceDelivery struct {
	ResponseID      string                 `json:"response_id"`
	DeliveryID      string                 `json:"delivery_id"`
	Source          toolcontract.SourcePin `json:"source"`
	SourceStartByte int64                  `json:"source_start_byte"`
	SourceEndByte   int64                  `json:"source_end_byte"`
	StartLine       int                    `json:"start_line"`
	EndLine         int                    `json:"end_line"`
	// LineNumbered means the output printed each line's own source number, the only
	// way a reader can state a coordinate from program output without counting.
	LineNumbered bool `json:"line_numbered,omitempty"`
	// PrintedOtherNumbers means the output numbered these lines, but not with their own
	// numbers, as `cat -n` does for every file after the first. Counting from those
	// numbers lands on another line, so only a verified excerpt supports a coordinate.
	PrintedOtherNumbers bool `json:"printed_other_numbers,omitempty"`
}

// DeliveredSourceObservation is constructed only after comparing actual emitted
// bytes with the exact captured representation. It contains no unobserved body.
type DeliveredSourceObservation struct{ record Record }

func (o DeliveredSourceObservation) Record() Record { return cloneRecord(o.record) }

// ConfirmDeliveredSource is called by the delivering host with actual response
// and delivery identities, an exact clipped mapping and its native capture. A
// transformed string or an external printed path cannot pass byte comparison.
// Input buffers and decoder/snapshot memory remain admitted by the caller.
func ConfirmDeliveredSource(path string, pin toolcontract.SourcePin, captured, delivered []byte, mapping toolcontract.StreamSourceMapping, responseID, deliveryID string) (DeliveredSourceObservation, error) {
	var out DeliveredSourceObservation
	if path == "" || responseID == "" || deliveryID == "" || len(delivered) == 0 || len(delivered) > EvidenceCaptureBodyCapBytes || pin.StartByte != 0 || pin.EndByte != int64(len(captured)) || mapping.Source != pin {
		return out, fmt.Errorf("delivered source requires exact native capture and response identity")
	}
	switch pin.Representation {
	case toolcontract.UTF8SourceBytes, toolcontract.LogicalUTF8LF, toolcontract.OriginalEncodedBytes:
	default:
		return out, fmt.Errorf("unknown captured source representation")
	}
	if !utf8.Valid(captured) || !utf8.Valid(delivered) {
		return out, fmt.Errorf("source window is not exact UTF-8 text")
	}
	digest := sha256.Sum256(captured)
	if pin.SHA256 != hex.EncodeToString(digest[:]) || pin.Revision == "" || pin.SourceID == "" {
		return out, fmt.Errorf("captured source identity mismatch")
	}
	start, end := mapping.SourceStartByte, mapping.SourceEndByte
	if start < 0 || end < start || end > int64(len(captured)) || mapping.OutputStartByte != 0 || mapping.OutputEndByte != int64(len(delivered)) || end-start != int64(len(delivered)) {
		return out, fmt.Errorf("invalid delivered source window")
	}
	if !bytes.Equal(captured[start:end], delivered) || !utf8.Valid(captured[:start]) {
		return out, fmt.Errorf("delivered bytes are transformed or split a source character")
	}
	lines := strings.Split(string(delivered), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	first := 1 + bytes.Count(captured[:start], []byte{'\n'})
	last := first + len(lines) - 1
	fact := SourceDelivery{ResponseID: responseID, DeliveryID: deliveryID, Source: pin, SourceStartByte: start, SourceEndByte: end, StartLine: first, EndLine: last,
		LineNumbered: first == last && mapping.PrintedLine == int64(first)}
	out.record = Record{Kind: SourceDeliveryKind, Shape: ShapeFileRegion, Fidelity: FidelityStructured, SourceTool: "command", Path: path, LineRanges: []LineRange{{Start: first, End: last}}, Body: lines, SourceDelivery: &fact}
	return out, nil
}

// DeliveredLine is one line program output printed beside its own source number.
type DeliveredLine struct {
	Mapping toolcontract.StreamSourceMapping
	Bytes   []byte
}

// GroupDeliveries joins consecutive numbered lines of one source. Every other
// mapping stands alone.
func GroupDeliveries(mappings []toolcontract.StreamSourceMapping) [][]toolcontract.StreamSourceMapping {
	var groups [][]toolcontract.StreamSourceMapping
	for _, m := range mappings {
		if n := len(groups); n > 0 {
			last := groups[n-1][len(groups[n-1])-1]
			if m.PrintedLine != 0 && last.PrintedLine+1 == m.PrintedLine && last.Source == m.Source && last.SourceEndByte == m.SourceStartByte {
				groups[n-1] = append(groups[n-1], m)
				continue
			}
			if m.PrintedLine == 0 && last.PrintedLine == 0 && strings.HasPrefix(m.Source.SourceID, "record:") && last.Source == m.Source && last.SourceEndByte == m.SourceStartByte && last.OutputEndByte == m.OutputStartByte {
				groups[n-1] = append(groups[n-1], m)
				continue
			}
		}
		groups = append(groups, []toolcontract.StreamSourceMapping{m})
	}
	return groups
}

// JoinRecordFragments joins the consecutive fragments of one delivered row.
func JoinRecordFragments(lines []DeliveredLine) (toolcontract.StreamSourceMapping, []byte, bool) {
	merged := lines[0].Mapping
	merged.OutputStartByte = 0
	var delivered []byte
	for i, line := range lines {
		if line.Mapping.PrintedLine != 0 || line.Mapping.Source != merged.Source {
			return merged, nil, false
		}
		if i > 0 && (line.Mapping.SourceStartByte != merged.SourceEndByte || line.Mapping.OutputStartByte != lines[i-1].Mapping.OutputEndByte) {
			return merged, nil, false
		}
		delivered = append(delivered, line.Bytes...)
		merged.SourceEndByte = line.Mapping.SourceEndByte
	}
	merged.OutputEndByte = int64(len(delivered))
	return merged, delivered, true
}

// ConfirmDeliveredLines confirms consecutive numbered lines of one capture as one
// observation, so numbered output makes one record however it was printed.
func ConfirmDeliveredLines(path string, pin toolcontract.SourcePin, captured []byte, lines []DeliveredLine, responseID, deliveryID string) (DeliveredSourceObservation, error) {
	var out DeliveredSourceObservation
	if len(lines) == 0 {
		return out, fmt.Errorf("numbered delivery has no lines")
	}
	var delivered []byte
	merged := lines[0].Mapping
	merged.OutputStartByte = 0
	for i, line := range lines {
		if bytes.Count(bytes.TrimSuffix(line.Bytes, []byte{'\n'}), []byte{'\n'}) != 0 || line.Mapping.PrintedLine != lines[0].Mapping.PrintedLine+int64(i) {
			return out, fmt.Errorf("numbered delivery is not one printed line at a time")
		}
		if i > 0 && line.Mapping.SourceStartByte != merged.SourceEndByte {
			return out, fmt.Errorf("numbered delivery is not contiguous source")
		}
		delivered = append(delivered, line.Bytes...)
		merged.SourceEndByte = line.Mapping.SourceEndByte
	}
	merged.OutputEndByte = int64(len(delivered))
	out, err := ConfirmDeliveredSource(path, pin, captured, delivered, merged, responseID, deliveryID)
	if err != nil {
		return DeliveredSourceObservation{}, err
	}
	fact := out.record.SourceDelivery
	fact.LineNumbered = int64(fact.StartLine) == lines[0].Mapping.PrintedLine && fact.EndLine-fact.StartLine+1 == len(lines)
	fact.PrintedOtherNumbers = !fact.LineNumbered
	return out, nil
}

// ConfirmNumberedWindow records a source window a host operation returned as its own
// numbered rows, from that operation's result. The caller confirms the rows reached the
// delivered output unchanged. A row out of sequence confirms nothing.
func ConfirmNumberedWindow(path, numbered, responseID, deliveryID string) (DeliveredSourceObservation, error) {
	var out DeliveredSourceObservation
	if path == "" || responseID == "" || deliveryID == "" {
		return out, fmt.Errorf("numbered window requires a path and its delivery identity")
	}
	rows := strings.Split(numbered, "\n")
	lines := make([]string, 0, len(rows))
	first := 0
	for i, row := range rows {
		number, text, ok := hostmarker.ParseNumberedLine(row)
		if !ok || (i > 0 && number != first+i) {
			return out, fmt.Errorf("numbered window has an unnumbered or out of sequence row")
		}
		if i == 0 {
			first = number
		}
		lines = append(lines, text)
	}
	if first < 1 {
		return out, fmt.Errorf("numbered window starts before the first line")
	}
	text := strings.Join(lines, "\n")
	digest := sha256.Sum256([]byte(text))
	size := int64(len(text))
	pin := toolcontract.SourcePin{SourceID: "window:" + path, Revision: hex.EncodeToString(digest[:]), SHA256: hex.EncodeToString(digest[:]), Representation: toolcontract.LogicalUTF8LF, EndByte: size}
	last := first + len(lines) - 1
	fact := SourceDelivery{ResponseID: responseID, DeliveryID: deliveryID, Source: pin, SourceEndByte: size, StartLine: first, EndLine: last, LineNumbered: true}
	out.record = Record{Kind: SourceDeliveryKind, Shape: ShapeFileRegion, Fidelity: FidelityStructured, SourceTool: "command", Path: path, LineRanges: []LineRange{{Start: first, End: last}}, Body: lines, SourceDelivery: &fact}
	return out, nil
}

// ParseRecordSourcePin parses a "record:<relation>/<identity>" source pin ID.
func ParseRecordSourcePin(sourceID string) (relation, identity string, ok bool) {
	if !strings.HasPrefix(sourceID, "record:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(sourceID, "record:")
	relation, identity, ok = strings.Cut(rest, "/")
	if !ok || relation == "" || identity == "" {
		return "", "", false
	}
	return relation, identity, true
}

// ConfirmRecordRow checks that delivered is one record row, whole and unchanged.
func ConfirmRecordRow(pin toolcontract.SourcePin, delivered []byte, mapping toolcontract.StreamSourceMapping) error {
	if pin.StartByte != 0 || pin.EndByte != int64(len(delivered)) || mapping.Source != pin {
		return fmt.Errorf("delivered record pin mismatch")
	}
	if pin.Representation != toolcontract.UTF8SourceBytes || !utf8.Valid(delivered) {
		return fmt.Errorf("delivered record is not exact UTF-8 text")
	}
	if mapping.SourceStartByte != 0 || mapping.SourceEndByte != pin.EndByte || mapping.OutputStartByte != 0 || mapping.OutputEndByte != int64(len(delivered)) {
		return fmt.Errorf("delivered record row was cut before delivery")
	}
	digest := sha256.Sum256(delivered)
	if pin.SHA256 != hex.EncodeToString(digest[:]) || pin.Revision == "" {
		return fmt.Errorf("delivered record bytes were modified or screened")
	}
	return nil
}

// ConfirmDeliveredRecord confirms an exact delivered record row against its
// provenance pin. Any cut, screening, or byte modification fails digest or
// span validation and earns no credit.
func ConfirmDeliveredRecord(relation, identity, kind string, pin toolcontract.SourcePin, delivered []byte, mapping toolcontract.StreamSourceMapping, responseID, deliveryID string) (DeliveredSourceObservation, error) {
	var out DeliveredSourceObservation
	if relation == "" || identity == "" || kind == "" || responseID == "" || deliveryID == "" {
		return out, fmt.Errorf("delivered record requires relation, identity, kind, and delivery identity")
	}
	if len(delivered) == 0 || len(delivered) > EvidenceCaptureBodyCapBytes {
		return out, fmt.Errorf("delivered record bytes out of bounds")
	}
	if pin.SourceID != "record:"+relation+"/"+identity {
		return out, fmt.Errorf("delivered record pin mismatch")
	}
	if err := ConfirmRecordRow(pin, delivered, mapping); err != nil {
		return out, err
	}
	binding := ActiveBinding()
	shape := binding.KindShape(kind)
	if shape == "" {
		return out, fmt.Errorf("unknown record evidence kind %q", kind)
	}
	lines := strings.Split(string(delivered), "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	fact := SourceDelivery{
		ResponseID:      responseID,
		DeliveryID:      deliveryID,
		Source:          pin,
		SourceStartByte: 0,
		SourceEndByte:   pin.EndByte,
		StartLine:       1,
		EndLine:         len(lines),
	}
	out.record = Record{
		Kind:           kind,
		Shape:          shape,
		Survey:         binding.IsSurveyKind(kind),
		Fidelity:       FidelityStructured,
		SourceTool:     "command",
		Body:           lines,
		SourceDelivery: &fact,
	}
	return out, nil
}

// RecordStateBytes measures the detached observation copy without allocating it.
// Delivery consumers reserve this before Record; input capture and the original
// opaque observation remain independently retained by their producing owner.
func (o DeliveredSourceObservation) RecordStateBytes() (int64, error) {
	total := int64(4096)
	add := func(n int) error {
		if int64(n) > (int64(^uint64(0)>>1)-total-256)/8 {
			return fmt.Errorf("source delivery metadata bound overflow")
		}
		total += int64(n)*8 + 256
		return nil
	}
	for _, text := range []string{o.record.Path, o.record.Kind, o.record.SourceTool, o.record.Handle} {
		if err := add(len(text)); err != nil {
			return 0, err
		}
	}
	for _, line := range o.record.Body {
		if err := add(len(line)); err != nil {
			return 0, err
		}
	}
	if fact := o.record.SourceDelivery; fact != nil {
		for _, text := range []string{fact.ResponseID, fact.DeliveryID, fact.Source.SourceID, fact.Source.Revision, fact.Source.SHA256, string(fact.Source.Representation)} {
			if err := add(len(text)); err != nil {
				return 0, err
			}
		}
	}
	return total, nil
}
