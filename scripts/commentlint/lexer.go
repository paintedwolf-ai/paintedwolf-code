package main

import (
	"strings"
	"unicode/utf8"
)

type lineToken struct {
	value     string
	boundary  bool
	columnOne bool
}

type blockToken struct {
	start  string
	end    string
	nested bool
}

type quoteToken struct {
	start     string
	end       string
	escaped   bool
	multiline bool
}

type lexicalSyntax struct {
	supported bool
	// markup grammars parse <!-- --> comments as ordinary text nodes.
	markup bool
	lines  []lineToken
	blocks []blockToken
	quotes []quoteToken
}

func lexicalComments(language string, src []byte) ([]comment, bool) {
	syntax := lexicalSyntaxFor(language)
	if !syntax.supported {
		return nil, false
	}
	if len(syntax.lines) == 0 && len(syntax.blocks) == 0 {
		return nil, true
	}
	text := string(src)
	// C translation phase 2 can join delimiters and continue line comments.
	// These inputs require syntax validation until the lexer maps logical lines.
	if language == "c" && cLogicalLineSyntax(text) {
		return nil, false
	}
	lastSlashMarker := -1
	if language == "rust" || isTemplateLanguage(language) {
		lastSlashMarker = lastSlashCommentMarker(text)
	}
	var comments []comment
	for offset, row, column := 0, 1, 1; offset < len(text); {
		if isTemplateLanguage(language) && text[offset] == '`' {
			next, closed := quotedEnd(text, offset, quoteToken{start: "`", end: "`", escaped: true, multiline: true})
			span := text[offset+1 : next]
			if closed {
				span = text[offset+1 : next-1]
			}
			if (!closed || templateSpanNeedsSyntaxValidation(span)) && lastSlashMarker >= offset {
				return nil, false
			}
			advancePosition(text[offset:next], &row, &column)
			offset = next
			continue
		}
		if quote, ok := matchingQuote(text, offset, syntax.quotes); ok {
			next, closed := quotedEnd(text, offset, quote)
			if language == "c" && (!closed || strings.ContainsAny(text[offset:next], "\r\n") || text[offset] == '\'' && offset > 0 && text[offset-1] >= '0' && text[offset-1] <= '9') {
				return nil, false
			}
			if quoteNeedsSyntaxValidation(language, text, offset, next, closed, lastSlashMarker) {
				return nil, false
			}
			advancePosition(text[offset:next], &row, &column)
			offset = next
			continue
		}
		if block, ok := matchingBlock(text, offset, syntax.blocks); ok {
			end, closed := blockEnd(text, offset, block)
			if !closed && (language == "c" || language == "rust" || isTemplateLanguage(language)) {
				return nil, false
			}
			comments = append(comments, comment{
				Language: language, Kind: "block_comment", StartRow: row, StartCol: column, Text: text[offset:end],
			})
			advancePosition(text[offset:end], &row, &column)
			offset = end
			continue
		}
		if matchingLine(text, offset, column, syntax.lines) {
			end := strings.IndexByte(text[offset:], '\n')
			if end < 0 {
				end = len(text)
			} else {
				end += offset
			}
			comments = append(comments, comment{
				Language: language, Kind: "line_comment", StartRow: row, StartCol: column, Text: text[offset:end],
			})
			advancePosition(text[offset:end], &row, &column)
			offset = end
			continue
		}
		advancePosition(text[offset:offset+1], &row, &column)
		offset++
	}
	return comments, true
}

func blockEnd(text string, offset int, token blockToken) (int, bool) {
	position := offset + len(token.start)
	depth := 1
	for position < len(text) {
		if token.nested && strings.HasPrefix(text[position:], token.start) {
			depth++
			position += len(token.start)
			continue
		}
		if strings.HasPrefix(text[position:], token.end) {
			depth--
			position += len(token.end)
			if depth == 0 {
				return position, true
			}
			continue
		}
		position++
	}
	return len(text), false
}

func matchingQuote(text string, offset int, tokens []quoteToken) (quoteToken, bool) {
	for _, token := range tokens {
		if strings.HasPrefix(text[offset:], token.start) {
			return token, true
		}
	}
	return quoteToken{}, false
}

func matchingBlock(text string, offset int, tokens []blockToken) (blockToken, bool) {
	for _, token := range tokens {
		if strings.HasPrefix(text[offset:], token.start) {
			return token, true
		}
	}
	return blockToken{}, false
}

func matchingLine(text string, offset, column int, tokens []lineToken) bool {
	for _, token := range tokens {
		if !strings.HasPrefix(text[offset:], token.value) {
			continue
		}
		if token.columnOne && column != 1 {
			continue
		}
		if !token.boundary || column == 1 || offset > 0 && (text[offset-1] == ' ' || text[offset-1] == '\t') {
			return true
		}
	}
	return false
}

func quotedEnd(text string, offset int, token quoteToken) (int, bool) {
	position := offset + len(token.start)
	for position < len(text) {
		if token.escaped && text[position] == '\\' {
			position += 2
			if position > len(text) {
				return len(text), false
			}
			continue
		}
		if strings.HasPrefix(text[position:], token.end) {
			return position + len(token.end), true
		}
		if !token.multiline && text[position] == '\n' {
			return position, false
		}
		position++
	}
	return len(text), false
}

func isTemplateLanguage(language string) bool {
	return language == "javascript" || language == "typescript" || language == "tsx"
}

func hasSlashCommentMarker(text string) bool {
	return strings.Contains(text, "//") || strings.Contains(text, "/*")
}

func lastSlashCommentMarker(text string) int {
	return max(strings.LastIndex(text, "//"), strings.LastIndex(text, "/*"))
}

func templateSpanNeedsSyntaxValidation(span string) bool {
	return strings.ContainsAny(span, "'\"") ||
		strings.Contains(span, "${") ||
		hasSlashCommentMarker(span)
}

func isSimpleRustCharLiteral(span string) bool {
	if len(span) < 3 || span[0] != '\'' || span[len(span)-1] != '\'' {
		return false
	}
	inner := span[1 : len(span)-1]
	if inner[0] == '\\' {
		return len(inner) == 2
	}
	r, size := utf8.DecodeRuneInString(inner)
	return r != utf8.RuneError && size == len(inner) && r != '\'' && r != '\\' && r != '\n' && r != '\r'
}

func lineHasSlashBefore(text string, offset int) bool {
	lineStart := strings.LastIndexByte(text[:offset], '\n') + 1
	return strings.IndexByte(text[lineStart:offset], '/') >= 0
}

func quoteNeedsSyntaxValidation(language, text string, offset, next int, closed bool, lastSlashMarker int) bool {
	if lastSlashMarker < offset {
		return false
	}
	if language == "rust" {
		if !closed {
			return true
		}
		if text[offset] == '\'' && !isSimpleRustCharLiteral(text[offset:next]) {
			return true
		}
		return false
	}
	if isTemplateLanguage(language) {
		if !closed {
			return true
		}
		if lineHasSlashBefore(text, offset) {
			return true
		}
		if language == "tsx" && text[offset] == '\'' && hasSlashCommentMarker(text[offset:next]) {
			return true
		}
	}
	return false
}

func cLogicalLineSyntax(text string) bool {
	if strings.Contains(text, "\\"+"\n") || strings.Contains(text, "\\"+"\r") {
		return true
	}
	for _, trigraph := range []string{"??=", "??/", "??'", "??(", "??)", "??!", "??<", "??>", "??-"} {
		if strings.Contains(text, trigraph) {
			return true
		}
	}
	return false
}

func advancePosition(text string, row, column *int) {
	for index := range len(text) {
		if text[index] == '\n' {
			*row++
			*column = 1
		} else {
			*column++
		}
	}
}

func lexicalSyntaxFor(language string) lexicalSyntax {
	single := []quoteToken{
		{start: `"`, end: `"`, escaped: true},
		{start: `'`, end: `'`, escaped: true},
	}
	slash := lexicalSyntax{
		supported: true,
		lines:     []lineToken{{value: "//"}},
		blocks:    []blockToken{{start: "/*", end: "*/"}},
		quotes:    single,
	}
	hash := lexicalSyntax{supported: true, lines: []lineToken{{value: "#"}}, quotes: single}
	switch language {
	case "diff":
		return lexicalSyntax{supported: true, lines: []lineToken{{value: "#", columnOne: true}}}
	case "bash", "elixir", "julia", "perl", "r", "ruby", "toml":
		return hash
	case "dockerfile", "yaml":
		return lexicalSyntax{supported: true, lines: []lineToken{{value: "#", boundary: true}}, quotes: single}
	case "python":
		return lexicalSyntax{
			supported: true,
			lines:     []lineToken{{value: "#"}},
			quotes: []quoteToken{
				{start: `"""`, end: `"""`, escaped: true, multiline: true},
				{start: `'''`, end: `'''`, escaped: true, multiline: true},
				{start: `"`, end: `"`, escaped: true},
				{start: `'`, end: `'`, escaped: true},
			},
		}
	case "c", "css", "dart", "groovy", "java", "javascript", "solidity", "swift", "tsx", "typescript":
		return slash
	case "go", "gomod":
		slash.quotes = append([]quoteToken{{start: "`", end: "`", multiline: true}}, slash.quotes...)
		return slash
	case "rust":
		slash.blocks[0].nested = true
		return slash
	case "hcl":
		return lexicalSyntax{
			supported: true,
			lines:     []lineToken{{value: "//"}, {value: "#", boundary: true}},
			blocks:    slash.blocks,
			quotes:    single,
		}
	case "html", "markdown", "xml":
		return lexicalSyntax{supported: true, markup: true, blocks: []blockToken{{start: "<!--", end: "-->"}}}
	case "lua":
		return lexicalSyntax{
			supported: true,
			lines:     []lineToken{{value: "--"}},
			blocks:    []blockToken{{start: "--[[", end: "]]"}},
			quotes:    single,
		}
	case "powershell":
		return lexicalSyntax{
			supported: true,
			lines:     []lineToken{{value: "#"}},
			blocks:    []blockToken{{start: "<#", end: "#>"}},
			quotes:    single,
		}
	case "sql":
		return lexicalSyntax{
			supported: true,
			lines:     []lineToken{{value: "--"}},
			blocks:    slash.blocks,
			quotes:    single,
		}
	case "vimdoc":
		return lexicalSyntax{supported: true, lines: []lineToken{{value: `"`}}}
	case "json":
		return lexicalSyntax{supported: true}
	default:
		return lexicalSyntax{}
	}
}
