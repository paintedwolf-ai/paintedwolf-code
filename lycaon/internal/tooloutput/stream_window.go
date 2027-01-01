package tooloutput

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// windowPositions are the facts of an output window that say which part of the
// saved stream the text beside it holds.
var windowPositions = []string{"head_end_byte", "head_end_line", "tail_start_byte", "tail_start_line", "omitted_bytes", "omitted_lines"}

// streamWindow returns the output window that describes the stream text under
// key in the same object. Its HeadEndByte is negative when it gives no
// positions.
func streamWindow(object map[string]any, key string) (api.CommandProgramOutputWindow, bool) {
	outputs, _ := object["outputs"].([]any)
	for _, output := range outputs {
		item, ok := output.(map[string]any)
		if !ok || item["stream"] != key {
			continue
		}
		raw, err := literaljson.Marshal(item)
		var window api.CommandProgramOutputWindow
		if err != nil || json.Unmarshal(raw, &window) != nil {
			return window, false
		}
		if _, placed := item["head_end_byte"]; !placed {
			window.HeadEndByte = -1
		}
		return window, true
	}
	return api.CommandProgramOutputWindow{}, false
}

// shortenStream cuts text, the delivered form of a saved stream, to its start
// and end, and returns what its window then says. A notice that counts what was
// left out goes first, because a further cut makes it untrue. One that only says
// that the saved stream is incomplete stays, after the mark.
func shortenStream(text string, window api.CommandProgramOutputWindow, maxBytes int) (string, map[string]any) {
	source, head, tail, notice, known := shownEnds(text, window)
	if !known {
		// Positions in this text say nothing about positions in the stream.
		facts := map[string]any{"truncated": true}
		for _, position := range windowPositions {
			facts[position] = nil
		}
		return runeclamp.FitBytesMiddle(text, maxBytes), facts
	}
	if len(notice) > maxBytes/2 {
		notice = ""
	}
	if window.OmittedBytes == 0 && notice == "" && len(source) <= maxBytes {
		return source, nil
	}
	mark := runeclamp.Marker + "\n" + notice
	room := max(0, maxBytes-len(mark))
	tailBytes := len(tail)
	head = runeclamp.CutBytes(head, max(room/2, room-len(tail)))
	tail = runeclamp.CutBytesTail(tail, room-len(head))
	// A tail that starts a line gets lines of its own. Otherwise its first line
	// is a fragment and shares the line of a mark without a notice.
	whole := tail
	start := len(source) - len(tail)
	startsLine := start > 0 && source[start-1] == '\n'
	if window.OmittedBytes > 0 && len(tail) == tailBytes {
		startsLine = textfile.CountLines(tail) == window.TotalLines-window.TailStartLine+1
	}
	if !startsLine {
		if notice == "" {
			mark = runeclamp.Marker
		}
		_, whole, _ = strings.Cut(tail, "\n")
	}
	if maxBytes < len(mark) {
		mark = ""
	}
	headLines, tailLines := strings.Count(head, "\n"), textfile.CountLines(whole)
	tailStart := window.TotalBytes - int64(len(tail))
	return head + mark + tail, map[string]any{
		"truncated":       true,
		"head_end_byte":   len(head),
		"head_end_line":   headLines,
		"tail_start_byte": tailStart,
		"tail_start_line": window.TotalLines - tailLines + 1,
		"omitted_bytes":   tailStart - int64(len(head)),
		"omitted_lines":   window.TotalLines - headLines - tailLines,
	}
}

// shownEnds returns the start and the end of the stream that text holds, both
// the whole of it when nothing is left out between them. source is the text
// that ends with the stream's end. notice is the line that says the saved stream
// is incomplete, which stays true however much more is cut.
func shownEnds(text string, window api.CommandProgramOutputWindow) (source, head, tail, notice string, known bool) {
	size := int64(len(text))
	// Bytes that are no text arrive replaced, at another length.
	if window.HeadEndByte < 0 || strings.ContainsRune(text, utf8.RuneError) {
		return "", "", "", "", false
	}
	if window.OmittedBytes == 0 {
		if window.TotalBytes < 0 || size < window.TotalBytes || !window.Truncated && size != window.TotalBytes {
			return "", "", "", "", false
		}
		source = text[:window.TotalBytes]
		return source, source, source, strings.TrimPrefix(text[window.TotalBytes:], "\n"), true
	}
	tailBytes := window.TotalBytes - window.TailStartByte
	if tailBytes < 0 || window.HeadEndByte+tailBytes > size {
		return "", "", "", "", false
	}
	// The statement is the last line between the ends, after the one that counts
	// what is left out or the mark of an earlier cut.
	if !window.Complete {
		between := strings.TrimPrefix(text[window.HeadEndByte:size-tailBytes], "\n")
		if _, after, ok := strings.Cut(between, "\n"); ok {
			notice = after
		}
	}
	return text, text[:window.HeadEndByte], text[size-tailBytes:], notice, true
}

// stateWindows puts what the cuts left of each stream into the windows of out.
func stateWindows(out map[string]any, cuts map[string]map[string]any) {
	outputs, _ := out["outputs"].([]any)
	for _, output := range outputs {
		item, ok := output.(map[string]any)
		if !ok {
			continue
		}
		stream, _ := item["stream"].(string)
		for fact, value := range cuts[stream] {
			if value == nil {
				delete(item, fact)
			} else {
				item[fact] = value
			}
		}
	}
}
