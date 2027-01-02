package citationmd

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

var (
	handleWithCoordinate = regexp.MustCompile(`^(` + hostmarker.EvidenceHandlePattern + `)(?::(?:line[ \t]*)?([0-9]+)(?:-(?:line[ \t]*)?([0-9]+))?)?$`)
	// handleWithPath is a handle joined to the path it observed, as in `read#3/a.go:42`.
	handleWithPath = regexp.MustCompile(`^(` + hostmarker.EvidenceHandlePattern + `)/`)
	// plainWord is a word beside a reference, as in `[task#4 round 4]`.
	plainWord = regexp.MustCompile(`^[\pL\pN]+(?:[-'’][\pL\pN]+)*$`)
	// linesAfterHandle spells a coordinate in words, so that it is checked as one.
	linesAfterHandle = regexp.MustCompile(`^(?i:lines?)[ \t]+([0-9]+)(?:-([0-9]+))?$`)
	// linesAmongWords is a coordinate that words do not spell alone.
	linesAmongWords = regexp.MustCompile(`(?i)\blines?\b.*\pN`)
	linesOnly       = regexp.MustCompile(`^([0-9]+)(?:-([0-9]+))?$`)
	coordinateTail  = regexp.MustCompile(`:(?:line[ \t]*)?([0-9]+)(?:-(?:line[ \t]*)?([0-9]+))?$`)
	folderVariable  = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*/`)
	artifactID      = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	repairTarget    = regexp.MustCompile(`^c[1-9][0-9]*$`)
)

// maxRemarkWords bounds the remark on one side of a reference; more is malformed.
const maxRemarkWords = 3

// parsedMember is one typed member of a node, with its span inside the node.
type parsedMember struct {
	kind     NodeKind
	start    int
	end      int
	citation *Citation
	before   string
	words    string
	artifact string
	repair   *Repair
}

func (m parsedMember) occurrence() Occurrence {
	return Occurrence{Kind: m.kind, Citation: m.citation, Before: m.before, Words: m.words, Artifact: m.artifact, Repair: m.repair}
}

// parsedNode is a closed node's meaning. prose means the bracket turned out to
// be ordinary Markdown; issue means it is a damaged node. defects are spans of
// members that are no citation inside a group that is one.
type parsedNode struct {
	members []parsedMember
	defects []Span
	issue   IssueCode
	kind    NodeKind
	prose   bool
}

// parseNode interprets a complete bracketed node under the scanner's mode.
func parseNode(token string, mode bodyMode, attempt, indexed bool, opts Options) parsedNode {
	body := token[1 : len(token)-1]
	switch mode {
	case modeArtifact:
		return parseArtifact(body)
	case modeRepair:
		return parseRepair(body)
	case modeLexeme, modeCitation:
	}
	return parseCitationGroup(body, attempt, indexed, opts)
}

// parseCitationGroup decides a group as a group. With any attempt among its
// members, the others are defects; with none, the bracket is prose.
func parseCitationGroup(body string, attempt, indexed bool, opts Options) parsedNode {
	node := parsedNode{kind: KindCitation}
	r := memberReader{body: body, gate: &memberGate{opts: opts, indexed: indexed}}
	var previous *Citation
	var aside string
	for {
		start := r.skipSpace()
		r.words = Span{}
		citation, code := r.furtherLines(previous)
		var before string
		if citation == nil && code == "" {
			var alone bool
			if before, alone = r.wordsBefore(); alone && attempt {
				// A member of words alone is a remark on the reference beside it.
				if last := len(node.members) - 1; last >= 0 {
					node.members[last].words = joinWords(node.members[last].words, before)
				} else {
					aside = joinWords(aside, before)
				}
				if previous = nil; r.done() {
					break
				}
				r.at++
				continue
			}
			start = r.at
			citation, code = r.member()
		}
		previous = citation
		end := start + len(strings.TrimRight(body[start:r.at], " \t\r"))
		words := body[r.words.Start:r.words.End]
		if words != "" {
			end = start + len(strings.TrimRight(body[start:r.words.Start], " \t"))
		}
		switch {
		case code != "" && (attempt || code == IssueInvalidRange):
			return parsedNode{issue: code, kind: KindCitation}
		case code != "":
			return parsedNode{prose: true, kind: KindCitation}
		case citation != nil:
			node.members = append(node.members, parsedMember{kind: KindCitation, start: start + 1, end: end + 1, citation: citation, before: joinWords(aside, before), words: words})
			aside = ""
		default:
			node.defects = append(node.defects, Span{start + 1, end + 1})
		}
		r.skipSpace()
		if r.done() {
			break
		}
		if body[r.at] != ',' {
			if attempt {
				return parsedNode{issue: IssueMalformedCitation, kind: KindCitation}
			}
			return parsedNode{prose: true, kind: KindCitation}
		}
		r.at++
	}
	if len(node.members) == 0 {
		return parsedNode{prose: true, kind: KindCitation}
	}
	return node
}

// memberGate decides whether an ordinary path member is a citation attempt. A nil
// gate means the context already makes every path explicit.
type memberGate struct {
	opts    Options
	indexed bool
}

// memberReader walks a citation body outside and across quoted strings.
type memberReader struct {
	body string
	at   int
	gate *memberGate
	// words is the remark after the current member's reference.
	words Span
}

func (r *memberReader) done() bool { return r.at >= len(r.body) }

func (r *memberReader) skipSpace() int {
	for !r.done() && (r.body[r.at] == ' ' || r.body[r.at] == '\t') {
		r.at++
	}
	return r.at
}

// lexeme reads an unquoted run up to whitespace or a separator, keeping spaces inside
// `:line N` and `-line N` coordinates.
func (r *memberReader) lexeme() string {
	start := r.at
	for !r.done() {
		if strings.ContainsRune(" \t,", rune(r.body[r.at])) {
			if r.body[r.at] != ',' && hasSpacedLineNumber(r.body[start:r.at], r.body[r.at:]) {
				for !r.done() && (r.body[r.at] == ' ' || r.body[r.at] == '\t') {
					r.at++
				}
				continue
			}
			break
		}
		r.at++
	}
	return r.body[start:r.at]
}

func hasSpacedLineNumber(prefix, rest string) bool {
	if !strings.HasSuffix(prefix, ":line") && !strings.HasSuffix(prefix, "-line") {
		return false
	}
	trimmed := strings.TrimLeft(rest, " \t")
	return len(trimmed) > 0 && trimmed[0] >= '0' && trimmed[0] <= '9'
}

// quoted reads a JSON string at the cursor. It also takes the Markdown escapes
// `\\[` and `\\]`, which are not JSON escapes.
func (r *memberReader) quoted() (string, bool) {
	raw := []byte{'"'}
	r.at++
	for ; !r.done(); r.at++ {
		c := r.body[r.at]
		switch {
		case c == '"':
			r.at++
			var out string
			if err := json.Unmarshal(append(raw, c), &out); err != nil {
				return "", false
			}
			return out, true
		case c == '\\' && r.at+1 < len(r.body):
			r.at++
			if next := r.body[r.at]; next == '[' || next == ']' {
				raw = append(raw, next)
			} else {
				raw = append(raw, c, next)
			}
		default:
			raw = append(raw, c)
		}
	}
	return "", false
}

func (r *memberReader) atQuote() bool { return !r.done() && r.body[r.at] == '"' }

func joinWords(first, second string) string {
	return strings.TrimSpace(first + " " + second)
}

// wordsBefore reads the plain words in front of a member's reference, as in
// `[reader's finding a.go:3]`. alone means the member holds several words and no
// reference; a single one may be a path nobody observed. Otherwise the cursor rests
// where the reference begins.
func (r *memberReader) wordsBefore() (words string, alone bool) {
	start := r.at
	for count := 0; ; count++ {
		at := r.skipSpace()
		if r.done() || r.body[r.at] == ',' {
			if count > 1 {
				return strings.TrimSpace(r.body[start:at]), true
			}
			break
		}
		word := r.lexeme()
		if count > 0 && isReference(word, r.gate.indexed, r.gate.opts) {
			r.at = at
			return strings.TrimSpace(r.body[start:at]), false
		}
		word = strings.TrimSuffix(word, ":")
		if count == maxRemarkWords || !plainWord.MatchString(word) || strings.ContainsFunc(word, unicode.IsNumber) || r.gate.opts.known(word) {
			break
		}
	}
	r.at = start
	return "", false
}

// member parses `handle[:lines] [path[:lines]] ["excerpt"]`, `handle/path[:lines]` or
// `path[:lines] ["excerpt"]`. A well-formed member that is no attempt yields nil
// with no code.
func (r *memberReader) member() (*Citation, IssueCode) {
	c := &Citation{}
	if !r.atQuote() {
		saved := r.at
		lexeme := r.lexeme()
		if match := handleWithCoordinate.FindStringSubmatch(lexeme); match != nil {
			if r.gate != nil && !r.gate.opts.claimsHandle(terminalKind(match[1])) {
				return nil, ""
			}
			c.Handle = match[1]
			if code := setLines(c, match[2], match[3]); code != "" {
				return nil, code
			}
			if taken, code := r.remark(c); taken || code != "" {
				return c, code
			}
			return r.afterHandle(c)
		}
		if match := handleWithPath.FindStringSubmatch(lexeme); len(match) > 1 && (r.gate == nil || r.gate.opts.claimsHandle(terminalKind(match[1]))) {
			c.Handle = match[1]
			r.at = saved + len(match[0])
			return r.afterHandle(c)
		}
		if strings.Contains(lexeme, "#") {
			if r.gate != nil && !isMalformedCoordinate(lexeme) && !r.gate.opts.claimsHandle(terminalKind(lexeme[:strings.IndexByte(lexeme, '#')])) {
				return nil, ""
			}
			return nil, IssueMalformedCitation
		}
		r.at = saved
	}
	attempt, code := r.pathRef(c, r.gate)
	if code != "" {
		return nil, code
	}
	if attempt {
		if taken, code := r.remark(c); taken || code != "" {
			return c, code
		}
	}
	citation, code := r.excerpt(c)
	if !attempt {
		return nil, code
	}
	return citation, code
}

// furtherLines reads a member that is only `line[-line]` as more lines of the source
// the member before it names, as in `[a.go:3,9-12]`. It yields nil for any other member.
func (r *memberReader) furtherLines(previous *Citation) (*Citation, IssueCode) {
	if previous == nil || previous.Line == 0 || r.atQuote() {
		return nil, ""
	}
	saved := r.at
	lexeme := r.lexeme()
	match := linesOnly.FindStringSubmatch(lexeme)
	if r.skipSpace(); match == nil || !r.done() && r.body[r.at] != ',' || r.gate.opts.known(lexeme) {
		r.at = saved
		return nil, ""
	}
	c := &Citation{Handle: previous.Handle, Path: previous.Path}
	return c, setLines(c, match[1], match[2])
}

func terminalKind(handle string) string {
	kind, _, _ := strings.Cut(handle, "#")
	return kind[strings.LastIndexByte(kind, ':')+1:]
}

func (r *memberReader) afterHandle(c *Citation) (*Citation, IssueCode) {
	if r.skipSpace(); r.done() || r.body[r.at] == ',' {
		return c, ""
	}
	if r.atQuote() {
		saved := r.at
		text, ok := r.quoted()
		if !ok {
			return nil, IssueMalformedCitation
		}
		if r.done() || r.body[r.at] != ':' {
			c.Excerpt = text
			return c, ""
		}
		r.at = saved
	}
	if _, code := r.pathRef(c, nil); code != "" {
		return nil, code
	}
	return r.excerpt(c)
}

// restOfMember is the source from the cursor to the member's end.
func (r *memberReader) restOfMember() string {
	rest, _, _ := strings.Cut(r.body[r.at:], ",")
	return rest
}

// remark reads the rest of a member as plain words about its reference. Words that name
// lines are a coordinate instead. Beside a path, or a record that may hold a file, a
// number is no remark: it may name a line nobody checked. One word after such a record
// stays a path.
func (r *memberReader) remark(c *Citation) (bool, IssueCode) {
	if r.gate == nil {
		return false, ""
	}
	r.skipSpace()
	rest := r.restOfMember()
	end := r.at + len(rest)
	text := strings.TrimRight(rest, " \t\r")
	if match := linesAfterHandle.FindStringSubmatch(text); match != nil && c.Line == 0 {
		r.at = end
		return true, setLines(c, match[1], match[2])
	}
	words := strings.Fields(text)
	if len(words) == 0 || len(words) > maxRemarkWords || linesAmongWords.MatchString(text) {
		return false, ""
	}
	if first, _ := utf8.DecodeRuneInString(words[0]); !unicode.IsLetter(first) || r.gate.opts.known(words[0]) {
		return false, ""
	}
	for _, word := range words {
		if !plainWord.MatchString(word) {
			return false, ""
		}
	}
	if (len(words) == 1 && c.Path == "" || strings.ContainsFunc(text, unicode.IsNumber)) && !r.gate.opts.namesNoFile(terminalKind(c.Handle)) {
		return false, ""
	}
	r.words = Span{r.at, r.at + len(text)}
	r.at = end
	return true, ""
}

// pathRef reads a quoted or bare path with an optional coordinate and reports
// whether it is a citation attempt. A quoted path needs a coordinate or a ledger
// match, like any other; strings in prose are common.
func (r *memberReader) pathRef(c *Citation, gate *memberGate) (attempt bool, code IssueCode) {
	var path, start, end string
	if r.atQuote() {
		text, ok := r.quoted()
		if !ok || text == "" {
			return false, IssueMalformedCitation
		}
		path = text
		if !r.done() && r.body[r.at] == ':' {
			tail := r.lexeme()
			match := coordinateTail.FindStringSubmatch(tail)
			if len(match) == 0 || match[0] != tail {
				return false, IssueMalformedCitation
			}
			start, end = match[1], match[2]
		}
		attempt = gate == nil || (!gate.indexed && (start != "" || gate.opts.known(path)))
	} else {
		lexeme := r.lexeme()
		var ok bool
		path, start, end, ok = splitCoordinate(lexeme)
		if !ok || !validBarePath(path) {
			return false, IssueMalformedCitation
		}
		coordinate := start
		if gate != nil && linesAfterHandle.MatchString(strings.TrimSpace(r.restOfMember())) {
			coordinate = "in words"
		}
		attempt = gate == nil || isCitationAttempt(path, coordinate, gate.indexed, gate.opts)
	}
	if !attempt {
		return false, ""
	}
	c.Path = path
	if start != "" && c.Line != 0 {
		return false, IssueMalformedCitation
	}
	return true, setLines(c, start, end)
}

func (r *memberReader) excerpt(c *Citation) (*Citation, IssueCode) {
	if r.skipSpace(); !r.atQuote() {
		return c, ""
	}
	text, ok := r.quoted()
	if !ok {
		return nil, IssueMalformedCitation
	}
	c.Excerpt = text
	return c, ""
}

// setLines applies a coordinate; bounds must be positive and ordered.
func setLines(c *Citation, start, end string) IssueCode {
	if start == "" {
		return ""
	}
	line, err := strconv.Atoi(start)
	if err != nil || line <= 0 || line > MaxLineNumber {
		return IssueInvalidRange
	}
	c.Line = line
	if end == "" {
		return ""
	}
	last, err := strconv.Atoi(end)
	if err != nil || last < line || last > MaxLineNumber {
		return IssueInvalidRange
	}
	if last > line {
		c.EndLine = last
	}
	return ""
}

// splitCoordinate separates a trailing `:line[-line]`. A colon elsewhere means
// the lexeme is not a bare path.
func splitCoordinate(lexeme string) (path, start, end string, ok bool) {
	path = lexeme
	if match := coordinateTail.FindStringSubmatchIndex(lexeme); match != nil {
		path = lexeme[:match[0]]
		start = lexeme[match[2]:match[3]]
		if match[4] >= 0 {
			end = lexeme[match[4]:match[5]]
		}
	}
	return path, start, end, path != "" && !strings.Contains(path, ":")
}

// validBarePath checks the workspace-path grammar by rune. It carries no
// extension or vocabulary rule. A path may start from a folder variable.
func validBarePath(path string) bool {
	path = folderVariable.ReplaceAllString(path, "")
	for _, r := range path {
		switch {
		case r == unicode.ReplacementChar:
			return false
		case unicode.IsLetter(r), unicode.IsMark(r), unicode.IsDigit(r):
		case r < 0x80 && strings.ContainsRune("-_.@+~%=/", r):
		default:
			return false
		}
	}
	return path != ""
}
