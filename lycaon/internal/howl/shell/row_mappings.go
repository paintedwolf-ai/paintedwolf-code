package shell

import "github.com/lycaon/lycaon/internal/toolcontract"

// bodySpans tracks the rendered value of the message, independently of
// identity, labels, padding, and any other columns in the same row.
type bodySpans struct {
	column int
	parts  [][2]int
}

func (r *rowPlans) body() *bodySpans {
	if r == nil || !r.reads.active() || len(r.reads.contentCols) != 1 {
		return nil
	}
	return &bodySpans{column: r.reads.contentCols[0]}
}

func (b *bodySpans) add(column, start, end int) {
	if b != nil && column == b.column && start < end {
		b.parts = append(b.parts, [2]int{start, end})
	}
}

// mappings retains whole-row evidence and pins just the rendered body for
// a message. A multiline column has one source pin across several fragments.
func (r *rowPlans) mappings(mode string, values []any, output []byte, start int, body *bodySpans) []toolcontract.StreamSourceMapping {
	if r == nil {
		return nil
	}
	var out []toolcontract.StreamSourceMapping
	if pin, ok := r.credit.rowPin(mode, values, output[start:]); ok {
		out = append(out, toolcontract.StreamSourceMapping{Source: pin, SourceEndByte: pin.EndByte, OutputStartByte: int64(start), OutputEndByte: int64(len(output))})
	}
	if body == nil || body.column >= len(values) || values[body.column] == nil {
		return out
	}
	var data []byte
	for _, span := range body.parts {
		if span[1] > len(output) {
			return out
		}
		data = append(data, output[span[0]:span[1]]...)
	}
	if mode == "column" {
		// Right alignment strips terminal spaces from the final cell.
		if original, ok := values[body.column].(string); !ok || string(data) != original {
			return out
		}
	}
	pin, ok := r.reads.rowPin(mode, values, data)
	if !ok {
		return out
	}
	var source int64
	for _, span := range body.parts {
		end := source + int64(span[1]-span[0])
		out = append(out, toolcontract.StreamSourceMapping{Source: pin, SourceStartByte: source, SourceEndByte: end, OutputStartByte: int64(span[0]), OutputEndByte: int64(span[1])})
		source = end
	}
	return out
}
