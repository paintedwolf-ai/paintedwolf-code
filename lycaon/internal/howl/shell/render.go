package shell

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/rivo/uniseg"
)

const maxOutput = 16 << 20
const maxRows = 10_000

type output struct {
	bytes.Buffer
	rows      int
	truncated bool
}

// text writes a value as the sqlite3 command does: the recorded output in
// testdata/stock.json ends text at a zero byte and names infinities Inf.
func text(v any, null string) string {
	switch v.(type) {
	case []byte, string:
		return visible(raw(v, null))
	}
	return raw(v, null)
}

// raw is text with its control characters as they are, which csv quotes.
func raw(v any, null string) string {
	switch value := v.(type) {
	case nil:
		return null
	case []byte:
		return string(value)
	case string:
		v, _, _ := strings.Cut(value, "\x00")
		return v
	case float64:
		if value == 0 {
			return "0.0"
		}
		if math.IsInf(value, 1) {
			return "Inf"
		}
		if math.IsInf(value, -1) {
			return "-Inf"
		}
		format := byte('f')
		if x := math.Abs(value); x < 1e-4 || x >= 1e17 {
			format = 'e'
		}
		mant, exp, ok := strings.Cut(strconv.FormatFloat(value, format, -1, 64), "e")
		if !strings.Contains(mant, ".") {
			mant += ".0"
		}
		if ok {
			return mant + "e" + exp
		}
		return mant
	default:
		return fmt.Sprint(v)
	}
}
func visible(s string) string {
	var out strings.Builder
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 32 || c == '\t' || c == '\n' || c == '\r' && i+1 < len(s) && s[i+1] == '\n' {
			continue
		}
		out.WriteString(s[start:i])
		out.WriteByte('^')
		out.WriteByte(c + 64)
		start = i + 1
	}
	if start == 0 {
		return s
	}
	out.WriteString(s[start:])
	return out.String()
}

func encodeJSON(value any) ([]byte, error) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(data.Bytes(), []byte("\n")), nil
}

func csvCell(s, sep string) string {
	if s == "" || strings.Contains(s, sep) || strings.IndexFunc(s, func(r rune) bool { return r <= 32 || r >= 127 || r == '"' || r == '\'' }) >= 0 {
		return "\"" + strings.ReplaceAll(s, "\"", "\"\"") + "\""
	}
	return s
}

// csvText quotes a value where it has to be, and always an empty text, so that
// it differs from NULL. An empty blob has no quotes.
func csvText(v any, f format) string {
	s := raw(v, f.null)
	if blob, ok := v.([]byte); v == nil || ok && len(blob) == 0 {
		return s
	}
	return csvCell(s, f.sep)
}

func (f format) line(cols []string, values []any, body *bodySpans, offset int) (string, error) {
	var b strings.Builder
	width := 0
	if f.mode == "line" {
		for _, c := range cols {
			width = max(width, uniseg.StringWidth(c))
		}
	}
	if f.mode == "json" {
		b.WriteByte('{')
	}
	for i, k := range cols {
		v := values[i]
		s := text(v, f.null)
		var start int
		switch f.mode {
		case "json":
			if i != 0 {
				b.WriteByte(',')
			}
			label, _ := encodeJSON(k)
			b.Write(label)
			b.WriteByte(':')
			start = b.Len()
			switch val := v.(type) {
			case float64:
				if math.IsInf(val, 0) {
					// JSON has no word for infinity. Readers take this number as one.
					s = strings.Replace(s, "Inf", "9.0e+999", 1)
				}
				b.WriteString(s)
			case []byte:
				if len(val) > (maxOutput-b.Len())/6 {
					return "", errors.New("row exceeds output quota")
				}
				b.WriteByte('"')
				for _, x := range val {
					fmt.Fprintf(&b, "\\u%04x", x)
				}
				b.WriteByte('"')
			default:
				if vString, ok := v.(string); ok {
					v, _, _ = strings.Cut(vString, "\x00")
				}
				data, err := encodeJSON(v)
				if err != nil {
					return "", err
				}
				b.Write(data)
			}
		case "line":
			b.WriteString(strings.Repeat(" ", width-uniseg.StringWidth(k)))
			b.WriteString(k + ": ")
			start = b.Len()
			s = strings.TrimSuffix(s, "\n")
			for {
				part, rest, more := strings.Cut(s, "\n")
				b.WriteString(part)
				if !more {
					body.add(i, offset+start, offset+b.Len())
				}
				b.WriteByte('\n')
				if !more {
					break
				}
				if b.Len()+width+2 > maxOutput {
					return "", errors.New("row exceeds output quota")
				}
				body.add(i, offset+start, offset+b.Len())
				b.WriteString(strings.Repeat(" ", width+2))
				start = b.Len()
				s = rest
			}
		default:
			if i != 0 {
				b.WriteString(f.sep)
			}
			start = b.Len()
			if f.mode == "csv" {
				s = csvText(v, f)
			}
			b.WriteString(s)
		}
		if f.mode != "line" {
			body.add(i, offset+start, offset+b.Len())
		}
		if b.Len() > maxOutput {
			return "", errors.New("row exceeds output quota")
		}
	}
	switch f.mode {
	case "json":
		b.WriteByte('}')
	case "csv":
		b.WriteString("\r\n")
	case "line":
	default:
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func (f format) render(ctx context.Context, rows *sql.Rows, left, remaining int, delivery *rowDelivery, plans *rowPlans) (*output, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := &output{}
	if len(cols) == 0 {
		return out, rows.Err()
	}
	if f.mode == "column" {
		out, mappings, err := f.columns(ctx, rows, cols, left, remaining, plans)
		if err != nil {
			return nil, err
		}
		var pos int64
		for line := range bytes.Lines(out.Bytes()) {
			lineEnd := pos + int64(len(line))
			var lineMappings []toolcontract.StreamSourceMapping
			for _, m := range mappings {
				if m.OutputEndByte <= pos || m.OutputStartByte >= lineEnd {
					continue
				}
				overlapStart := max(m.OutputStartByte, pos)
				overlapEnd := min(m.OutputEndByte, lineEnd)
				if overlapStart >= overlapEnd {
					continue
				}
				lineMappings = append(lineMappings, toolcontract.StreamSourceMapping{
					Source:          m.Source,
					SourceStartByte: m.SourceStartByte + (overlapStart - m.OutputStartByte),
					SourceEndByte:   m.SourceStartByte + (overlapEnd - m.OutputStartByte),
					OutputStartByte: overlapStart - pos,
					OutputEndByte:   overlapEnd - pos,
				})
			}
			if err := delivery.row(line, lineMappings...); err != nil {
				return nil, err
			}
			pos = lineEnd
		}
		return out, nil
	}
	names := ""
	if f.header() && (f.mode == "list" || f.mode == "csv") {
		labels := make([]any, len(cols))
		for i, k := range cols {
			labels[i] = k
		}
		if names, err = f.line(cols, labels, nil, 0); err != nil {
			return nil, err
		}
	}
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range ptrs {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if out.rows >= remaining {
			out.truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		prefix := ""
		if out.rows == 0 {
			prefix = names
			if f.mode == "json" {
				prefix = "["
			}
		} else if f.mode == "json" {
			prefix = ",\n"
		} else if f.mode == "line" {
			prefix = "\n"
		}
		body := plans.body()
		row, err := f.line(cols, values, body, len(prefix))
		if err != nil {
			return nil, err
		}
		reserve := 0
		if f.mode == "json" {
			reserve = 2
		}
		if len(prefix)+len(row)+reserve > left {
			out.truncated = true
			break
		}
		chunk := []byte(prefix + row)
		mappings := plans.mappings(f.mode, values, chunk, len(prefix), body)
		if err := delivery.row(chunk, mappings...); err != nil {
			return nil, err
		}
		left -= len(chunk)
		out.rows++
		plans.tallyRow(values)
	}
	if out.rows == 0 && !out.truncated && f.headerAlone() && rows.Err() == nil {
		if out.truncated = len(names) > left; !out.truncated {
			if err := delivery.row([]byte(names)); err != nil {
				return nil, err
			}
		}
	}
	if out.rows != 0 && f.mode == "json" {
		if err := delivery.row([]byte("]\n")); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

func (f format) columns(ctx context.Context, rows *sql.Rows, cols []string, left, remaining int, plans *rowPlans) (*output, []toolcontract.StreamSourceMapping, error) {
	out := &output{}
	widths := make([]int, len(cols))
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i, k := range cols {
		ptrs[i] = &values[i]
		if f.header() {
			widths[i] = uniseg.StringWidth(k)
		}
	}
	var cells [][]string
	var align [][]bool
	var rawRows [][]any
	charge := 0
	multiline := false
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(cells) >= remaining {
			out.truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		if plans.active() {
			cloned := make([]any, len(values))
			copy(cloned, values)
			rawRows = append(rawRows, cloned)
		}
		row := make([]string, len(cols))
		numeric := make([]bool, len(cols))
		for i, v := range values {
			row[i] = text(v, f.null)
			switch v.(type) {
			case int64, float64:
				numeric[i] = true
			}
			row[i] = strings.TrimSuffix(strings.ReplaceAll(row[i], "\r\n", "\n"), "\n")
			if strings.Contains(row[i], "\t") {
				var ok bool
				row[i], ok = expandTabs(row[i], maxOutput-charge)
				if !ok {
					out.truncated = true
					break
				}
			}
			if strings.Contains(row[i], "\n") {
				multiline = true
			}
			for part := range strings.SplitSeq(row[i], "\n") {
				widths[i] = max(widths[i], uniseg.StringWidth(part))
			}
			charge += len(row[i]) + 16
		}
		if out.truncated || charge > maxOutput {
			out.truncated = true
			break
		}
		cells = append(cells, row)
		align = append(align, numeric)
	}
	if len(cells) == 0 && (out.truncated || !f.headerAlone() || rows.Err() != nil) {
		return out, nil, rows.Err()
	}
	var body *bodySpans
	render := func(row []string, numeric []bool) bool {
		start := out.Len()
		for i, s := range row {
			if i > 0 {
				_, _ = out.WriteString("  ")
			}
			gap := widths[i] - uniseg.StringWidth(s)
			leading := 0
			if numeric == nil {
				leading = gap / 2
			} else if numeric[i] {
				leading = gap
			}
			_, _ = out.WriteString(strings.Repeat(" ", leading))
			body.add(i, out.Len(), out.Len()+len(s))
			_, _ = out.WriteString(s)
			_, _ = out.WriteString(strings.Repeat(" ", gap-leading))
			if out.Len()+1 > left {
				out.Truncate(start)
				out.truncated = true
				return false
			}
		}
		out.Truncate(start + len(bytes.TrimRight(out.Bytes()[start:], " ")))
		_ = out.WriteByte('\n')
		return true
	}
	if f.header() {
		under := make([]string, len(cols))
		for i, w := range widths {
			under[i] = strings.Repeat("-", w)
		}
		if !render(cols, nil) || !render(under, nil) {
			out.Reset()
			return out, nil, rows.Err()
		}
	}
	var mappings []toolcontract.StreamSourceMapping
	parts := make([]string, len(cols))
	for i, row := range cells {
		start := out.Len()
		if i > 0 && multiline {
			_ = out.WriteByte('\n')
		}
		rowStart := out.Len()
		body = plans.body()
		for {
			more := false
			bodyContinues := false
			for j, s := range row {
				var ok bool
				parts[j], row[j], ok = strings.Cut(s, "\n")
				more = more || ok
				if ok && body != nil && j == body.column {
					bodyContinues = true
				}
			}
			if !render(parts, align[i]) {
				out.Truncate(start)
				return out, mappings, rows.Err()
			}
			if bodyContinues {
				body.add(body.column, out.Len()-1, out.Len())
			}
			if !more {
				break
			}
		}
		if i < len(rawRows) {
			plans.tallyRow(rawRows[i])
			mappings = append(mappings, plans.mappings(f.mode, rawRows[i], out.Bytes(), rowStart, body)...)
		}
		out.rows++
	}
	return out, mappings, rows.Err()
}
func expandTabs(s string, limit int) (string, bool) {
	var b strings.Builder
	col := 0
	for _, c := range s {
		if b.Len() > limit {
			return "", false
		}
		switch c {
		case '\t':
			gap := 8 - col%8
			b.WriteString(strings.Repeat(" ", gap))
			col += gap
		case '\n':
			b.WriteRune(c)
			col = 0
		default:
			b.WriteRune(c)
			col += uniseg.StringWidth(string(c))
		}
	}
	return b.String(), b.Len() <= limit
}
