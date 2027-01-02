package toolvocab

import (
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// InlineBacktickSpan is one inline backtick span extracted outside fenced code blocks.
type InlineBacktickSpan struct {
	Span  string
	Line  int
	Start int
	End   int
}

// CommandSpan is an inline backtick span containing one or more declared command segments.
type CommandSpan struct {
	Span     string
	Segments []string
	Line     int
	Start    int
	End      int
}

var declaredCommandsOnce = sync.OnceValue(loadDeclaredCommands)

func loadDeclaredCommands() map[string]bool {
	out := map[string]bool{}
	lang, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return out
	}
	for _, td := range lang.Tools {
		for _, cf := range td.CommandForms {
			out[cf] = true
		}
	}
	for _, cmd := range lang.Commands {
		out[cmd.Name] = true
		for _, al := range cmd.Aliases {
			out[al] = true
		}
	}
	return out
}

// IsDeclaredCommand reports whether name is a declared command or alias in the
// host command language.
func IsDeclaredCommand(name string) bool {
	return declaredCommandsOnce()[name]
}

type pendingHeredoc struct {
	delim     string
	stripTabs bool
}

// parseHeredocOperator parses <<[-] [quote]DELIM[quote] starting at raw[i]
// where raw[i:i+2] == "<<". It returns the delimiter, whether leading tabs are
// stripped, the index right after the delimiter token, and ok.
func parseHeredocOperator(raw string, i int) (pendingHeredoc, int, bool) {
	if i+2 >= len(raw) || raw[i] != '<' || raw[i+1] != '<' {
		return pendingHeredoc{}, i, false
	}
	// <<< is a here-string, not a here-document.
	if raw[i+2] == '<' {
		return pendingHeredoc{}, i, false
	}
	j := i + 2
	stripTabs := false
	if j < len(raw) && raw[j] == '-' {
		stripTabs = true
		j++
	}
	for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
		j++
	}
	if j >= len(raw) || raw[j] == '\n' {
		return pendingHeredoc{}, i, false
	}
	var delim strings.Builder
	var quote byte
	for j < len(raw) {
		c := raw[j]
		if quote == 0 {
			if c == ' ' || c == '\t' || c == '\n' || c == ';' || c == '|' || c == '&' || c == '<' || c == '>' {
				break
			}
			if c == '\'' || c == '"' {
				quote = c
				j++
				continue
			}
			if c == '\\' && j+1 < len(raw) {
				j++
				delim.WriteByte(raw[j])
				j++
				continue
			}
			delim.WriteByte(c)
			j++
		} else {
			if c == quote {
				quote = 0
				j++
				continue
			}
			delim.WriteByte(c)
			j++
		}
	}
	if delim.Len() == 0 {
		return pendingHeredoc{}, i, false
	}
	return pendingHeredoc{delim: delim.String(), stripTabs: stripTabs}, j, true
}

// consumeHeredocBodies advances past all pending heredoc bodies starting right
// after a newline at raw[i]. It returns the index after the last closing
// delimiter line (or len(raw) if unterminated).
func consumeHeredocBodies(raw string, i int, docs []pendingHeredoc) int {
	for _, doc := range docs {
		for i < len(raw) {
			lineEnd := strings.IndexByte(raw[i:], '\n')
			var line string
			if lineEnd < 0 {
				line = raw[i:]
				i = len(raw)
			} else {
				line = raw[i : i+lineEnd]
				i += lineEnd + 1
			}
			trimmed := strings.TrimSuffix(line, "\r")
			if doc.stripTabs {
				trimmed = strings.TrimLeft(trimmed, "\t")
			}
			if trimmed == doc.delim {
				break
			}
		}
	}
	return i
}

// SplitCommandChain splits a shell command line on unquoted &&, ||, |, and ;,
// preserving single quotes, double quotes, backslash escapes, and here-documents.
func SplitCommandChain(raw string) []string {
	var out []string
	var quote byte
	var docs []pendingHeredoc
	start := 0
	for i := 0; i < len(raw); {
		c := raw[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(raw) {
				i += 2
				continue
			}
			if c == quote {
				quote = 0
			}
			i++
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(raw) {
				i += 2
				continue
			}
			i++
		case '\'', '"':
			quote = c
			i++
		case '<':
			if doc, next, ok := parseHeredocOperator(raw, i); ok {
				docs = append(docs, doc)
				i = next
				continue
			}
			i++
		case '\n':
			i++
			if len(docs) > 0 {
				i = consumeHeredocBodies(raw, i, docs)
				docs = nil
			}
		case ';':
			out = append(out, strings.TrimSpace(raw[start:i]))
			i++
			start = i
		case '|':
			out = append(out, strings.TrimSpace(raw[start:i]))
			if i+1 < len(raw) && raw[i+1] == '|' {
				i += 2
			} else {
				i++
			}
			start = i
		case '&':
			if i+1 < len(raw) && raw[i+1] == '&' {
				out = append(out, strings.TrimSpace(raw[start:i]))
				i += 2
				start = i
				continue
			}
			i++
		default:
			i++
		}
	}
	out = append(out, strings.TrimSpace(raw[start:]))
	return out
}

// SplitHeredoc separates a single command segment that carries a here-document
// into its command header (without the <<DELIM redirection) and the heredoc body.
func SplitHeredoc(seg string) (header string, body string, ok bool) {
	nl := strings.IndexByte(seg, '\n')
	if nl < 0 {
		return seg, "", false
	}
	firstLine := seg[:nl]
	var quote byte
	opStart, opEnd := -1, -1
	var doc pendingHeredoc
	for i := 0; i < len(firstLine); {
		c := firstLine[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(firstLine) {
				i += 2
				continue
			}
			if c == quote {
				quote = 0
			}
			i++
			continue
		}
		if c == '\\' && i+1 < len(firstLine) {
			i += 2
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			i++
			continue
		}
		if c == '<' {
			if d, next, parsed := parseHeredocOperator(firstLine, i); parsed {
				doc = d
				opStart, opEnd = i, next
				break
			}
		}
		i++
	}
	if opStart < 0 {
		return seg, "", false
	}
	header = strings.TrimSpace(firstLine[:opStart] + firstLine[opEnd:])
	rest := seg[nl+1:]
	var bodyLines []string
	for len(rest) > 0 {
		lineEnd := strings.IndexByte(rest, '\n')
		var line string
		if lineEnd < 0 {
			line = rest
			rest = ""
		} else {
			line = rest[:lineEnd]
			rest = rest[lineEnd+1:]
		}
		trimmed := strings.TrimSuffix(line, "\r")
		if doc.stripTabs {
			trimmed = strings.TrimLeft(trimmed, "\t")
		}
		if trimmed == doc.delim {
			break
		}
		bodyLines = append(bodyLines, trimmed)
	}
	return header, strings.Join(bodyLines, "\n"), true
}

// FirstCommandWord returns the leading word of a command segment, or empty if none.
func FirstCommandWord(seg string) string {
	words := commandmode.Words(strings.TrimSpace(seg))
	if len(words) == 0 {
		return ""
	}
	return words[0]
}

// ExtractInlineBackticks extracts inline backtick spans outside fenced code blocks.
func ExtractInlineBackticks(prose string) []InlineBacktickSpan {
	var out []InlineBacktickSpan
	inFence := ""
	lineOffset := 0
	for idx, lineText := range strings.Split(prose, "\n") {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(lineText)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[:3]
			switch inFence {
			case "":
				inFence = marker
			case marker:
				inFence = ""
			}
			lineOffset += len(lineText) + 1
			continue
		}
		if inFence == "" {
			out = append(out, scanLineBackticks(lineText, lineNum, lineOffset)...)
		}
		lineOffset += len(lineText) + 1
	}
	return out
}

func scanLineBackticks(line string, lineNum int, baseOffset int) []InlineBacktickSpan {
	var out []InlineBacktickSpan
	i := 0
	for i < len(line) {
		if line[i] != '`' {
			i++
			continue
		}
		ticks := 1
		for i+ticks < len(line) && line[i+ticks] == '`' {
			ticks++
		}
		start := i + ticks
		closing := strings.Repeat("`", ticks)
		relEnd := strings.Index(line[start:], closing)
		if relEnd < 0 {
			break
		}
		rawEnd := start + relEnd + ticks
		span := strings.TrimSpace(line[start : start+relEnd])
		if span != "" {
			out = append(out, InlineBacktickSpan{
				Span:  span,
				Line:  lineNum,
				Start: baseOffset + i,
				End:   baseOffset + rawEnd,
			})
		}
		i = rawEnd
	}
	return out
}

// CommandSegmentsInSpan returns the declared command segments inside one inline
// backtick span. Spans containing '(' or lacking a space are not command forms.
func CommandSegmentsInSpan(span string) []string {
	raw := strings.TrimSpace(span)
	if strings.Contains(raw, "(") || !strings.Contains(raw, " ") {
		return nil
	}
	var segs []string
	for _, seg := range SplitCommandChain(raw) {
		if first := FirstCommandWord(seg); first != "" && IsDeclaredCommand(first) {
			segs = append(segs, seg)
		}
	}
	return segs
}

// UnloadedCommandSpans lists inline command spans in text that are not preceded
// in their block by an exact request_tools(need="command") call.
func UnloadedCommandSpans(c *Catalog, text string) []CommandSpan {
	var out []CommandSpan
	for _, b := range Blocks(text) {
		calls := Calls(c, b.Text)
		for _, bs := range ExtractInlineBackticks(b.Text) {
			segs := CommandSegmentsInSpan(bs.Span)
			if len(segs) == 0 {
				continue
			}
			if !LoadedBefore(c, calls, toolreach.ProgramTool, bs.Start) {
				out = append(out, CommandSpan{
					Span:     bs.Span,
					Segments: segs,
					Line:     b.Line + strings.Count(b.Text[:max(bs.Start, 0)], "\n"),
					Start:    bs.Start,
					End:      bs.End,
				})
			}
		}
	}
	return out
}
