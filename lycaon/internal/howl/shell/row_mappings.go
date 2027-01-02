package shell

import (
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// bodySpans tracks the rendered value of the message, independently of
// identity, labels, padding, and any other columns in the same row.
type bodySpans struct {
	column int
	parts  [][2]int
}

func (r *rowPlans) body() *bodySpans {
	if r == nil {
		return nil
	}
	if r.reads.active() && len(r.reads.contentCols) == 1 {
		return &bodySpans{column: r.reads.contentCols[0]}
	}
	if r.codeText.active {
		return &bodySpans{column: r.codeText.column}
	}
	return nil
}

func (b *bodySpans) add(column, start, end int) {
	if b != nil && column == b.column && start <= end {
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
	if r.codeText.active && body.column == r.codeText.column && !r.reads.active() {
		return append(out, r.codeTextMappings(mode, values, output, body)...)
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
		if span[1] <= span[0] {
			continue
		}
		end := source + int64(span[1]-span[0])
		out = append(out, toolcontract.StreamSourceMapping{Source: pin, SourceStartByte: source, SourceEndByte: end, OutputStartByte: int64(span[0]), OutputEndByte: int64(span[1])})
		source = end
	}
	return out
}

func (r *rowPlans) codeTextMappings(mode string, values []any, output []byte, body *bodySpans) []toolcontract.StreamSourceMapping {
	original, ok := values[body.column].(string)
	if !ok {
		return nil
	}
	key := r.codeText.rowKey(values)
	span, ok := r.codeText.lookup(r.codeText.db, r.codeText.table, key, original)
	if !ok || span.Source.SourceID == "" || original != span.Text {
		return nil
	}
	var data []byte
	for _, part := range body.parts {
		if part[1] > len(output) {
			return nil
		}
		data = append(data, output[part[0]:part[1]]...)
	}
	if string(data) != original {
		return nil
	}
	pin := toolcontract.SourcePin{
		SourceID:       span.Source.SourceID,
		Revision:       span.Source.Revision,
		SHA256:         span.Source.SHA256,
		Representation: toolcontract.SourceRepresentation(span.Source.Representation),
		StartByte:      span.Source.StartByte,
		EndByte:        span.Source.EndByte,
	}
	if len(body.parts) == 1 {
		outStart, outEnd := int64(body.parts[0][0]), int64(body.parts[0][1])
		srcStart, srcEnd := span.StartByte, span.EndByte
		if mode == "list" && span.HasLF && outEnd < int64(len(output)) && output[outEnd] == '\n' {
			outEnd++
			srcEnd++
		}
		if outEnd <= outStart || outEnd-outStart != srcEnd-srcStart {
			return nil
		}
		return []toolcontract.StreamSourceMapping{{
			Source:          pin,
			SourceStartByte: srcStart,
			SourceEndByte:   srcEnd,
			OutputStartByte: outStart,
			OutputEndByte:   outEnd,
			PrintedLine:     span.Line,
		}}
	}
	var out []toolcontract.StreamSourceMapping
	src := span.StartByte
	for _, part := range body.parts {
		end := src + int64(part[1]-part[0])
		if end > span.EndByte {
			return nil
		}
		out = append(out, toolcontract.StreamSourceMapping{
			Source:          pin,
			SourceStartByte: src,
			SourceEndByte:   end,
			OutputStartByte: int64(part[0]),
			OutputEndByte:   int64(part[1]),
		})
		src = end
	}
	return out
}

func (p codeTextPlan) rowKey(values []any) graphsql.TextRowKey {
	var key graphsql.TextRowKey
	strAt := func(idx int) (string, bool) {
		if idx < 0 || idx >= len(values) {
			return "", false
		}
		s, ok := values[idx].(string)
		return s, ok
	}
	intAt := func(idx int) (int64, bool) {
		if idx < 0 || idx >= len(values) {
			return 0, false
		}
		switch x := values[idx].(type) {
		case int64:
			return x, true
		case int32:
			return int64(x), true
		case int:
			return int64(x), true
		default:
			return 0, false
		}
	}
	if v, ok := strAt(p.pathCol); ok {
		key.Path, key.HasPath = v, true
	}
	if v, ok := intAt(p.lineCol); ok {
		key.Line, key.HasLine = v, true
	}
	if v, ok := strAt(p.idCol); ok {
		key.ID, key.HasID = v, true
	}
	if v, ok := intAt(p.colCol); ok {
		key.Col, key.HasCol = v, true
	}
	if v, ok := strAt(p.nameCol); ok {
		key.Name, key.HasName = v, true
	}
	if v, ok := strAt(p.qualifiedCol); ok {
		key.QualifiedName, key.HasQualified = v, true
	}
	if v, ok := strAt(p.kindCol); ok {
		key.Kind, key.HasKind = v, true
	}
	if v, ok := strAt(p.versionCol); ok {
		key.FileVersion, key.HasVersion = v, true
	}
	return key
}
