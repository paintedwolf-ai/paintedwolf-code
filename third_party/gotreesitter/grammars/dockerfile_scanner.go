//go:build !grammar_subset || grammar_subset_dockerfile

package grammars

import (
	"unicode"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

// External token indexes for the dockerfile grammar.
const (
	dockerfileTokMarker        = 0 // "heredoc_marker"
	dockerfileTokLine          = 1 // "heredoc_line"
	dockerfileTokEnd           = 2 // "heredoc_end"
	dockerfileTokNL            = 3 // "_heredoc_nl"
	dockerfileTokErrorSentinel = 4 // "error_sentinel"
)

// Concrete symbol IDs from the generated dockerfile grammar ExternalSymbols.
const (
	dockerfileSymMarker        gotreesitter.Symbol = 82
	dockerfileSymLine          gotreesitter.Symbol = 83
	dockerfileSymEnd           gotreesitter.Symbol = 84
	dockerfileSymNL            gotreesitter.Symbol = 85
	dockerfileSymErrorSentinel gotreesitter.Symbol = 86
)

const (
	dockerfileMaxHeredocs = 10
	// A longer delimiter is read but not kept, so that the state fits its buffer.
	dockerfileMaxDelimiter = 510
)

// dockerfileHeredoc is one opened heredoc whose end is not read yet.
type dockerfileHeredoc struct {
	delimiter string
	stripping bool // <<- drops leading blanks of each line
}

// dockerfileScannerState holds the open heredocs in the order of their bodies.
type dockerfileScannerState struct {
	inHeredoc bool
	heredocs  []dockerfileHeredoc
}

// DockerfileExternalScanner implements gotreesitter.ExternalScanner for tree-sitter-dockerfile.
//
// This is a Go port of the C external scanner from camdencheek/tree-sitter-dockerfile.
// The scanner reads Dockerfile heredocs (<<MARKER / <<-MARKER), up to 10 open at
// once, whose bodies follow in the order of their markers:
//   - heredoc_marker: the <<[-]DELIM opening
//   - heredoc_line: content lines within a heredoc
//   - heredoc_end: the closing delimiter line
//   - _heredoc_nl: newlines within heredoc context
//   - error_sentinel: error recovery bail-out
type DockerfileExternalScanner struct{}

func (DockerfileExternalScanner) Create() any {
	return &dockerfileScannerState{}
}

func (DockerfileExternalScanner) Destroy(payload any) {}

func (DockerfileExternalScanner) Serialize(payload any, buf []byte) int {
	s := payload.(*dockerfileScannerState)
	if len(buf) < 2 {
		return 0
	}
	buf[0] = 0
	if s.inHeredoc {
		buf[0] = 1
	}
	pos := 1
	// Each heredoc is its kind, its delimiter and a zero byte. Those that do not
	// fit are dropped, and one more zero byte ends the list.
	for _, heredoc := range s.heredocs {
		if pos+len(heredoc.delimiter)+3 > len(buf) {
			break
		}
		buf[pos] = ' '
		if heredoc.stripping {
			buf[pos] = '-'
		}
		pos++
		pos += copy(buf[pos:], heredoc.delimiter)
		buf[pos] = 0
		pos++
	}
	buf[pos] = 0
	return pos + 1
}

func (DockerfileExternalScanner) Deserialize(payload any, buf []byte) {
	s := payload.(*dockerfileScannerState)
	s.inHeredoc = false
	s.heredocs = s.heredocs[:0]
	if len(buf) == 0 {
		return
	}
	s.inHeredoc = buf[0] != 0
	for pos := 1; pos < len(buf) && buf[pos] != 0; pos++ {
		stripping := buf[pos] == '-'
		pos++
		start := pos
		for pos < len(buf) && buf[pos] != 0 {
			pos++
		}
		s.heredocs = append(s.heredocs, dockerfileHeredoc{delimiter: string(buf[start:pos]), stripping: stripping})
	}
}

func (DockerfileExternalScanner) Scan(payload any, lexer *gotreesitter.ExternalLexer, validSymbols []bool) bool {
	s := payload.(*dockerfileScannerState)

	// Error sentinel dispatches based on current state.
	if dockerfileValid(validSymbols, dockerfileTokErrorSentinel) {
		if s.inHeredoc {
			return dockerfileScanContent(s, lexer, validSymbols)
		}
		return dockerfileScanMarker(s, lexer)
	}

	// Heredoc newline.
	if dockerfileValid(validSymbols, dockerfileTokNL) {
		if len(s.heredocs) > 0 && lexer.Lookahead() == '\n' {
			lexer.Advance(false)
			lexer.MarkEnd()
			lexer.SetResultSymbol(dockerfileSymNL)
			return true
		}
	}

	// Heredoc marker.
	if dockerfileValid(validSymbols, dockerfileTokMarker) {
		return dockerfileScanMarker(s, lexer)
	}

	// Heredoc content.
	if dockerfileValid(validSymbols, dockerfileTokLine) || dockerfileValid(validSymbols, dockerfileTokEnd) {
		return dockerfileScanContent(s, lexer, validSymbols)
	}

	return false
}

// dockerfileSkipBlanks reports whether it skipped nothing but tabs.
func dockerfileSkipBlanks(lexer *gotreesitter.ExternalLexer) bool {
	onlyTabs := true
	for ch := lexer.Lookahead(); ch != '\n' && unicode.IsSpace(ch); ch = lexer.Lookahead() {
		onlyTabs = onlyTabs && ch == '\t'
		lexer.Advance(true)
	}
	return onlyTabs
}

// dockerfileScanMarker scans a <<[-]DELIM marker, with DELIM quoted or not.
func dockerfileScanMarker(s *dockerfileScannerState, lexer *gotreesitter.ExternalLexer) bool {
	dockerfileSkipBlanks(lexer)
	for range 2 {
		if lexer.Lookahead() != '<' {
			return false
		}
		lexer.Advance(false)
	}
	stripping := lexer.Lookahead() == '-'
	if stripping {
		lexer.Advance(false)
	}
	var quote rune
	if ch := lexer.Lookahead(); ch == '"' || ch == '\'' {
		quote = ch
		lexer.Advance(false)
	}

	if ch := lexer.Lookahead(); quote == 0 && (ch == 0 || unicode.IsSpace(ch)) {
		return false
	}

	var delimiter []rune
	for ch := lexer.Lookahead(); ch != 0; ch = lexer.Lookahead() {
		if quote != 0 && ch == quote || quote == 0 && unicode.IsSpace(ch) {
			break
		}
		if ch == '\\' {
			lexer.Advance(false)
			if ch = lexer.Lookahead(); ch == 0 {
				return false
			}
		}
		delimiter = append(delimiter, ch)
		lexer.Advance(false)
	}
	if quote != 0 {
		if lexer.Lookahead() != quote {
			return false
		}
		lexer.Advance(false)
	}

	if text := string(delimiter); len(text) <= dockerfileMaxDelimiter && len(s.heredocs) < dockerfileMaxHeredocs {
		s.heredocs = append(s.heredocs, dockerfileHeredoc{delimiter: text, stripping: stripping})
	}
	lexer.SetResultSymbol(dockerfileSymMarker)
	return true
}

// dockerfileScanContent scans one line of the first open heredoc: its
// delimiter where that may stand, or else a line of content.
//
// As in Docker, the delimiter must be the whole line, after tabs alone when
// stripping. The C scanner takes any line that starts with it.
func dockerfileScanContent(s *dockerfileScannerState, lexer *gotreesitter.ExternalLexer, validSymbols []bool) bool {
	if len(s.heredocs) == 0 {
		s.inHeredoc = false
		return false
	}
	s.inHeredoc = true
	heredoc := s.heredocs[0]
	matched := !heredoc.stripping || dockerfileSkipBlanks(lexer)

	if dockerfileValid(validSymbols, dockerfileTokEnd) {
		for _, want := range heredoc.delimiter {
			if matched = matched && lexer.Lookahead() == want; !matched {
				break
			}
			lexer.Advance(false)
		}
		lexer.MarkEnd()
		if matched && lexer.Lookahead() == '\r' {
			lexer.Advance(false)
			matched = lexer.Lookahead() == '\n'
		}
		if ch := lexer.Lookahead(); matched && (ch == '\n' || ch == 0) {
			s.heredocs = append(s.heredocs[:0], s.heredocs[1:]...)
			s.inHeredoc = len(s.heredocs) > 0
			lexer.SetResultSymbol(dockerfileSymEnd)
			return true
		}
	}

	if !dockerfileValid(validSymbols, dockerfileTokLine) {
		return false
	}
	lexer.AdvanceUntilNewline(false)
	lexer.MarkEnd()
	if lexer.Lookahead() == 0 {
		s.inHeredoc = false
	}
	lexer.SetResultSymbol(dockerfileSymLine)
	return true
}

func dockerfileValid(validSymbols []bool, idx int) bool {
	return idx >= 0 && idx < len(validSymbols) && validSymbols[idx]
}
