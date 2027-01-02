// Package outputwindow cuts a retained output stream to what one result shows the model.
package outputwindow

import (
	"bytes"
	"context"
	"io"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// headPart is the start of the stream in at most capBytes. It ends with a whole
// line, unless that leaves most of the room empty: then the next line is long,
// and the part ends within it.
func headPart(data []byte, capBytes int) Part {
	end := bytes.LastIndexByte(data[:capBytes], '\n') + 1
	if leavesRoomEmpty(capBytes-end, capBytes) {
		if text := runeclamp.CutBytes(string(data), capBytes); len(text) > end {
			return Part{Data: []byte(text), cutEnd: len(text) - end}
		}
	}
	return Part{Data: data[:end]}
}

// tailPart is the end of the stream in at most capBytes. It begins with a whole
// line under the same rule as headPart.
func tailPart(data []byte, capBytes int) Part {
	room := data[len(data)-capBytes:]
	lines := room
	if before := len(data) - capBytes - 1; before < 0 || data[before] != '\n' {
		_, lines, _ = bytes.Cut(room, []byte{'\n'})
	}
	if leavesRoomEmpty(capBytes-len(lines), capBytes) {
		if text := runeclamp.CutBytesTail(string(data), capBytes); len(text) > len(lines) {
			return Part{Data: []byte(text), cutStart: len(text) - len(lines)}
		}
	}
	return Part{Data: lines}
}

func leavesRoomEmpty(unused, room int) bool { return unused > room/2 }

// Sample keeps only the model's window while counting the entire screened
// stream. The retained body, never this preview, supplies subsequent shell reads.
type Sample struct {
	head, tail []byte
	budget     int
	total      int64
	lines      int
	last       byte
}

// Part is one delivered range of the stream.
type Part struct {
	Start int64
	Data  []byte
	// cutStart and cutEnd are the bytes of a line that the part shows without
	// its beginning or without its end.
	cutStart, cutEnd int
}

// WholeLines is the range of the lines that the part shows whole.
func (p Part) WholeLines() Part {
	return Part{Start: p.Start + int64(p.cutStart), Data: p.Data[p.cutStart : len(p.Data)-p.cutEnd]}
}

// Stream names the retained output a window is cut from.
type Stream struct {
	Name, Ref, Path string
	// Complete is false when the capture ended before the stream did.
	Complete bool
	// Cut is true when the program wrote more than the capture holds.
	Cut bool
	// Unchecked is true when the stream went on past what its screening reached.
	Unchecked bool
	// ReadCommand reads a message the window cuts; empty when it cuts none.
	ReadCommand string
}

// Read samples a whole stream for windows of at most budget bytes.
func Read(reader io.Reader, budget int) (Sample, error) {
	sample := Sample{budget: budget}
	var lines textfile.LineCounter
	buffer := make([]byte, 64<<10)
	tailLimit := budget - budget/2 + 1
	for {
		n, err := reader.Read(buffer)
		if n > 0 {
			data := buffer[:n]
			sample.total += int64(n)
			lines.Add(data)
			sample.last = data[n-1]
			keep := min(n, max(0, budget-len(sample.head)))
			sample.head = append(sample.head, data[:keep]...)
			if n >= tailLimit {
				sample.tail = append(sample.tail[:0], data[n-tailLimit:]...)
			} else {
				drop := max(0, len(sample.tail)+n-tailLimit)
				copy(sample.tail, sample.tail[drop:])
				sample.tail = append(sample.tail[:len(sample.tail)-drop], data...)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return sample, err
		}
	}
	sample.lines = int(lines.Lines())
	return sample, nil
}

// Shrink derives a tighter in-memory sample for budget (clamped to >= 1) from
// an already-retained sample without rereading the underlying stream spill.
func (s Sample) Shrink(budget int) Sample {
	if budget < 1 {
		budget = 1
	}
	if budget >= s.budget {
		return s
	}
	head := s.head
	if len(head) > budget {
		head = head[:budget]
	}
	tailLimit := budget - budget/2 + 1
	tail := s.tail
	if len(tail) > tailLimit {
		tail = tail[len(tail)-tailLimit:]
	}
	return Sample{
		head:   head,
		tail:   tail,
		budget: budget,
		total:  s.total,
		lines:  s.lines,
		last:   s.last,
	}
}

// Parts are the ranges a window shows: the whole stream, or its head and tail.
func (s Sample) Parts() []Part {
	if s.total <= int64(s.budget) {
		return []Part{{Data: s.head}}
	}
	head, tail := headPart(s.head, s.budget/2), tailPart(s.tail, s.budget-s.budget/2)
	tail.Start = s.total - int64(len(tail.Data))
	return []Part{head, tail}
}

// Window renders the parts, with a notice for what they leave out. Its line
// facts count the lines shown whole.
func (s Sample) Window(ctx context.Context, reach toolreach.Request, stream Stream) (string, api.CommandProgramOutputWindow, []Part, error) {
	window := api.CommandProgramOutputWindow{Stream: stream.Name, Ref: stream.Ref, OutputPath: stream.Path, TotalBytes: s.total, TotalLines: s.lines, Complete: stream.Complete, InlineBudgetBytes: s.budget}
	parts := s.Parts()
	if len(parts) == 1 {
		if stream.Complete {
			return string(s.head), window, parts, nil
		}
		// The capture ended before the stream did: deliver the prefix with the
		// incomplete notice instead of presenting it as the full stream.
		notice, err := guidance.RenderCommandOutputOmitted(ctx, reach, guidance.CommandOutputOmission{
			OutputPath: stream.Path, Unchecked: stream.Unchecked, Cut: stream.Cut, TotalLines: s.lines, TotalBytes: s.total,
		})
		if err != nil {
			return "", window, nil, err
		}
		window.Truncated = true
		if s.total > 0 && s.last != '\n' {
			notice = "\n" + notice
		}
		return string(s.head) + notice + "\n", window, parts, nil
	}
	head, tail := parts[0], parts[1]
	headEnd, omitted := int64(len(head.Data)), tail.Start-int64(len(head.Data))
	headLines, tailLines := textfile.CountLines(head.WholeLines().Data), textfile.CountLines(tail.WholeLines().Data)
	notWhole := s.lines - headLines - tailLines
	omission := guidance.CommandOutputOmission{
		Bytes: omitted, OutputPath: stream.Path, Complete: stream.Complete, Unchecked: stream.Unchecked, Cut: stream.Cut, TotalLines: s.lines, TotalBytes: s.total,
		NextLine: headLines + 1, NextByte: headEnd + 1, ReadBytes: min(omitted, int64(s.budget)), ReadCommand: stream.ReadCommand,
	}
	if head.cutEnd > 0 {
		omission.CutLines = append(omission.CutLines, headLines+1)
		omission.NextLine++
	}
	if last := headLines + notWhole; tail.cutStart > 0 && (head.cutEnd == 0 || notWhole > 1) {
		omission.CutLines = append(omission.CutLines, last)
	}
	omission.Lines = notWhole - len(omission.CutLines)
	omission.EndLine = omission.NextLine + min(omission.Lines, 150) - 1
	notice, err := guidance.RenderCommandOutputOmitted(ctx, reach, omission)
	if err != nil {
		return "", window, nil, err
	}
	if head.cutEnd > 0 {
		notice = "\n" + notice
	}
	window.Truncated = true
	window.HeadEndByte, window.HeadEndLine = headEnd, headLines
	window.TailStartByte, window.TailStartLine = tail.Start, s.lines-tailLines+1
	window.OmittedBytes, window.OmittedLines = omitted, notWhole
	return string(head.Data) + notice + "\n" + string(tail.Data), window, parts, nil
}
