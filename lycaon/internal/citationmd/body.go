package citationmd

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

var (
	handleWithCoordinate = regexp.MustCompile(`^(` + hostmarker.EvidenceHandlePattern + `)(?::(?:line[ \t]*)?([0-9]+)(?:-(?:line[ \t]*)?([0-9]+))?)?$`)
	// handleWithPath is a handle joined to the path it observed, as in `read#3/a.go:42`.
	handleWithPath = regexp.MustCompile(`^(` + hostmarker.EvidenceHandlePattern + `)/`)
	// linesInWords spells a coordinate in words, so that it is checked as one.
	linesInWords = regexp.MustCompile(`^(?i:line(s?))[ \t]+([0-9]+)(?:-([0-9]+))?(?:[ \t]+|$)`)
	// moreLinesAfter catches a second line number joined to `line N` or `lines N`
	// by a conjunction or range connector (e.g. `line 3 and 9`, `line 3 to 9`).
	moreLinesAfter = regexp.MustCompile(`^(?i:(?:and|or|to|through|thru|&|-|–|—)[ \t]+[0-9])`)
	// linesAmongWords is a coordinate that cannot be read for certain.
	linesAmongWords = regexp.MustCompile(`(?i)\blines?[ \t]+[0-9]|(?:^|[ \t]):[0-9]`)
	linesOnly       = regexp.MustCompile(`^([0-9]+)(?:-([0-9]+))?$`)
	coordinateTail  = regexp.MustCompile(`:(?:line[ \t]*)?([0-9]+)(?:-(?:line[ \t]*)?([0-9]+))?$`)
	folderVariable  = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*/`)
	artifactID      = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	artifactColonID = regexp.MustCompile(`(?i)^[0-9a-f][0-9a-f-]{0,35}$`)
	artifactSpaceID = regexp.MustCompile(`(?i)^[0-9a-f][0-9a-f-]{3,35}$`)
	repairTarget    = regexp.MustCompile(`^c[1-9][0-9]*$`)
)

// sentenceMarks may close a reference that words follow, as in `[a.go:3: the loop]`.
const sentenceMarks = ";:.!?"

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
			if attempt {
				before, alone = r.wordsBefore()
			}
			if linesAmongWords.MatchString(before) {
				return parsedNode{issue: IssueMalformedCitation, kind: KindCitation}
			}
			if alone {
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
		words := strings.TrimLeft(body[r.words.Start:r.words.End], sentenceMarks+" \t")
		if r.words.End > 0 {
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
		if attempt {
			return parsedNode{issue: IssueMalformedCitation, kind: KindCitation}
		}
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

// wordsBefore reads the words in front of a member's reference, as in
// `[reader's finding a.go:3]`, and leaves the cursor on the reference. alone means the
// member holds words and no reference. A member that begins with something that may
// itself be one yields nothing.
func (r *memberReader) wordsBefore() (words string, alone bool) {
	start := r.at
	if r.atQuote() || r.reaches(r.peek()) {
		return "", false
	}
	first := r.peek()
	for count := 0; ; count++ {
		at := r.skipSpace()
		if r.done() || r.body[r.at] == ',' {
			if count == 0 || count == 1 && (pathShaped(first) || strings.Contains(first, "#") || linesOnly.MatchString(first)) {
				r.at = start
				return "", false
			}
			return strings.TrimSpace(r.body[start:at]), true
		}
		if count > 0 && !r.atQuote() && (r.names(r.peek()) || r.spellsLines()) {
			return strings.TrimSpace(r.body[start:at]), false
		}
		r.word()
	}
}

// word passes one word, or one quoted string with its commas.
func (r *memberReader) word() {
	if r.atQuote() {
		if length := strings.IndexByte(r.body[r.at+1:], '"'); length >= 0 {
			r.at += length + 2
			return
		}
	}
	r.lexeme()
}

// peek reads the next lexeme and leaves the cursor where it is.
func (r *memberReader) peek() string {
	defer func(at int) { r.at = at }(r.at)
	return r.lexeme()
}

// names reports whether a word is a handle or a path with a line, well formed or not.
func (r *memberReader) names(word string) bool {
	word = strings.TrimRight(strings.TrimLeft(word, "("), sentenceMarks+")")
	kind, _, hash := strings.Cut(word, "#")
	return hash && r.gate.opts.claimsHandle(terminalKind(kind)) || isReference(word, r.gate.indexed, r.gate.opts)
}

// reaches reports whether a member that begins with word begins with its reference.
func (r *memberReader) reaches(word string) bool {
	return r.names(word) || r.gate.opts.known(word) || r.spellsLines()
}

// spellsLines reports whether a path with its lines in words begins at the cursor.
func (r *memberReader) spellsLines() bool {
	defer func(at int) { r.at = at }(r.at)
	path := r.lexeme()
	lines := linesInWords.MatchString(strings.TrimSpace(r.restOfMember()))
	return lines && validBarePath(path) && isCitationAttempt(path, "1", r.gate.indexed, r.gate.opts)
}

// reference reads a lexeme without the sentence mark that may close it.
func (r *memberReader) reference() string {
	lexeme := r.lexeme()
	if r.gate == nil {
		return lexeme
	}
	trimmed := strings.TrimRight(lexeme, sentenceMarks)
	if !isReference(trimmed, r.gate.indexed, r.gate.opts) {
		return lexeme
	}
	r.at -= len(lexeme) - len(trimmed)
	return trimmed
}

// member parses `handle[:lines] [path[:lines]] ["excerpt"]`, `handle/path[:lines]` or
// `path[:lines] ["excerpt"]`, and the words after any of them. A well-formed member that is no attempt yields nil
// with no code.
func (r *memberReader) member() (*Citation, IssueCode) {
	c := &Citation{}
	if !r.atQuote() {
		saved := r.at
		lexeme := r.reference()
		if match := handleWithCoordinate.FindStringSubmatch(lexeme); match != nil {
			if r.gate != nil && !r.gate.opts.claimsHandle(terminalKind(match[1])) {
				return nil, ""
			}
			c.Handle = match[1]
			if code := setLines(c, match[2], match[3]); code != "" {
				return nil, code
			}
			if c.Line == 0 {
				if matched, code := r.artifactAfterHandle(c); code != "" {
					return nil, code
				} else if matched {
					return c, r.remark(c)
				}
			}
			if r.gate != nil && !r.pathFollows() {
				return c, r.remark(c)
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
	citation, code := r.excerpt(c)
	if !attempt || code != "" {
		return nil, code
	}
	return citation, r.remark(citation)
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

// artifactAfterHandle parses `artifact:<id>`, `artifact <id>`, or bare `artifact`
// immediately following a call handle, as in `[command#31 artifact:ccf912b9]`.
func (r *memberReader) artifactAfterHandle(c *Citation) (bool, IssueCode) {
	saved := r.at
	r.skipSpace()
	if r.done() || r.body[r.at] == ',' || r.atQuote() {
		r.at = saved
		return false, ""
	}
	word := r.lexeme()
	if len(word) >= len("artifact:") && strings.EqualFold(word[:len("artifact:")], "artifact:") {
		rawID := word[len("artifact:"):]
		id := strings.TrimRight(rawID, sentenceMarks)
		if !artifactColonID.MatchString(id) {
			return false, IssueMalformedCitation
		}
		r.at -= len(rawID) - len(id)
		c.ArtifactRef = true
		c.Artifact = id
		return true, ""
	}
	trimmed := strings.TrimRight(word, sentenceMarks)
	if strings.EqualFold(trimmed, "artifact") {
		r.at -= len(word) - len(trimmed)
		c.ArtifactRef = true
		afterKeyword := r.at
		r.skipSpace()
		if !r.done() && r.body[r.at] != ',' && !r.atQuote() {
			next := r.lexeme()
			nextTrimmed := strings.TrimRight(next, sentenceMarks)
			if isSpacedArtifactID(nextTrimmed) {
				r.at -= len(next) - len(nextTrimmed)
				c.Artifact = nextTrimmed
				return true, ""
			}
		}
		r.at = afterKeyword
		return true, ""
	}
	r.at = saved
	return false, ""
}

func isSpacedArtifactID(token string) bool {
	if !artifactSpaceID.MatchString(token) {
		return false
	}
	return strings.ContainsAny(token, "0123456789-") || len(token) >= 6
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
			return c, r.remark(c)
		}
		r.at = saved
	}
	if _, code := r.pathRef(c, nil); code != "" {
		return nil, code
	}
	if _, code := r.excerpt(c); code != "" {
		return nil, code
	}
	return c, r.remark(c)
}

// pathFollows reports whether a quoted string or a path comes after a handle, rather
// than words about it. A bare name is a path only when it was observed.
func (r *memberReader) pathFollows() bool {
	defer func(at int) { r.at = at }(r.at)
	if r.skipSpace(); r.atQuote() {
		return true
	}
	path, start, _, ok := splitCoordinate(r.reference())
	return ok && validBarePath(path) && (start != "" || r.gate.opts.known(path) || pathShaped(path))
}

// pathShaped reports whether a word without a line has the form of a path.
func pathShaped(word string) bool {
	return strings.ContainsAny(word, "/.") && !strings.HasSuffix(word, ".") && strings.ContainsFunc(word, unicode.IsLetter)
}

// restOfMember is the source from the cursor to the member's end.
func (r *memberReader) restOfMember() string {
	defer func(at int) { r.at = at }(r.at)
	start := r.at
	for r.skipSpace(); !r.done() && r.body[r.at] != ','; r.skipSpace() {
		r.word()
	}
	return r.body[start:r.at]
}

// remark reads the rest of a member as words about its reference, which stay text. They
// are malformed when they name another reference, or lines that cannot be read for
// certain: which one the author meant is then a guess.
func (r *memberReader) remark(c *Citation) IssueCode {
	if r.gate == nil {
		return ""
	}
	r.skipSpace()
	rest := r.restOfMember()
	start, end := r.at, r.at+len(rest)
	text := strings.TrimLeft(rest, sentenceMarks+" \t")
	r.at += len(rest) - len(text)
	text = strings.TrimRight(text, " \t\r")
	inWords := linesInWords.FindStringSubmatch(text)
	if inWords != nil && c.Line == 0 {
		// `lines 3 and 9`, `line 3 and 9`, and `line 3 9` name more lines than were read.
		text = text[len(inWords[0]):]
		unended := inWords[1] != "" && inWords[3] == ""
		more := strings.IndexFunc(text, unicode.IsNumber)
		if more == 0 || (more > 0 && unended) || (inWords[3] == "" && moreLinesAfter.MatchString(text)) {
			return IssueMalformedCitation
		}
		if code := setLines(c, inWords[2], inWords[3]); code != "" {
			return code
		}
		r.at += len(inWords[0])
		start = r.at
	}
	// A number right after a source may be its line; after an event it cannot.
	first, _, _ := strings.Cut(text, " ")
	if linesOnly.MatchString(first) && !r.gate.opts.namesNoFile(terminalKind(c.Handle)) || linesAmongWords.MatchString(text) {
		return IssueMalformedCitation
	}
	if stop := r.at + len(text); start < stop {
		r.words = Span{start, stop}
	}
	for r.skipSpace(); r.at < r.words.End; r.skipSpace() {
		if !r.atQuote() && (r.names(r.peek()) || r.spellsLines()) {
			return IssueMalformedCitation
		}
		r.word()
	}
	r.at = end
	return ""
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
		lexeme := r.reference()
		var ok bool
		path, start, end, ok = splitCoordinate(lexeme)
		if !ok || !validBarePath(path) {
			return false, IssueMalformedCitation
		}
		coordinate := start
		if gate != nil && linesInWords.MatchString(strings.TrimSpace(r.restOfMember())) {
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
