package managedwrite

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func outsideSinkReject(command, place, field string) error {
	data := map[string]any{"command": command}
	if place != "" {
		data["secret_place"] = place
	}
	if field != "" {
		data["field"] = field
	}
	return &toolrejection.ToolReject{
		Code:       policycode.SecretReferenceOutsideSink,
		Data:       data,
		NoFallback: true,
	}
}

func malformedRefReject(command string) error {
	return &toolrejection.ToolReject{
		Code:       policycode.SecretReferenceMalformed,
		Retryable:  true,
		Data:       map[string]any{"command": command},
		NoFallback: true,
	}
}

// ParseSedRequest validates and compiles a secret-bearing native sed
// invocation into a typed GuardedLineReplace request. It never resolves
// secrets and never compiles a secret reference as regex source.
func ParseSedRequest(bound commandprogram.BoundArgv, rawArgv commandprogram.Fields) (*Request, error) {
	_, malformed := InspectArgvSecrets(rawArgv)
	if malformed {
		return nil, malformedRefReject("sed")
	}

	var (
		inPlace  bool
		extended bool
		script   string
		hasExpr  bool
	)
	for _, item := range bound.Items {
		opt := item.Option
		if opt == nil {
			continue
		}
		switch opt.Key {
		case "-i":
			if len(opt.Values) > 0 && opt.Values[0].Value != "" {
				return nil, outsideSinkReject("sed", "non_sink_option", "-i")
			}
			inPlace = true
		case "-E":
			extended = true
		case "-e":
			if hasExpr || len(opt.Values) != 1 {
				return nil, outsideSinkReject("sed", "non_sink_option", "-e")
			}
			script = opt.Values[0].Value
			hasExpr = true
		default:
			// Disallow -I (backup), -n (quiet), -f (script file), -z (NUL records), etc.
			return nil, outsideSinkReject("sed", "non_sink_option", opt.Key)
		}
	}
	if !inPlace {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}

	operands := bound.Operands()
	// Handle BSD-style `sed -i '' ...` empty backup suffix operand.
	if len(operands) > 0 && operands[0].Value == "" {
		operands = operands[1:]
	}
	if !hasExpr {
		if len(operands) < 2 {
			return nil, outsideSinkReject("sed", "builtin_argument", "sed")
		}
		// Reject backup suffix before script (e.g. `sed -i .bak 's/...' file`).
		if len(operands) != 2 {
			return nil, outsideSinkReject("sed", "non_sink_option", "-i")
		}
		script = operands[0].Value
		operands = operands[1:]
	}
	if len(operands) != 1 {
		return nil, outsideSinkReject("sed", "path", "path")
	}
	target := operands[0]
	if target.Value == "" || target.Value == "-" || target.ProcessSubstitution() != nil {
		return nil, outsideSinkReject("sed", "path", "path")
	}
	if secretmatch.ContainsReferenceToken(target.Value) || secretmatch.ContainsMalformedReferenceToken(target.Value) {
		return nil, outsideSinkReject("sed", "path", "path")
	}

	spec, err := parseSedSinkScript(script, extended)
	if err != nil {
		return nil, err
	}
	req := &Request{
		Kind:        KindGuardedLineReplace,
		Command:     "sed",
		Target:      target.Value,
		GuardedLine: spec,
	}
	if len(req.Operands()) == 0 {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	return req, nil
}

func parseSedSinkScript(script string, extended bool) (*GuardedLineReplace, error) {
	if script == "#n" || strings.HasPrefix(script, "#n\n") {
		return nil, outsideSinkReject("sed", "non_sink_option", "#n")
	}
	pos := skipSedSpace(script, 0)
	if pos >= len(script) {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	addr, pos, err := parseSedSinkAddress(script, pos)
	if err != nil {
		return nil, err
	}
	pos = skipSedSpace(script, pos)
	if pos >= len(script) || script[pos] != 's' {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	pos++
	if pos >= len(script) {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	delim := script[pos]
	if delim == 0 || delim == '\n' || delim == '\\' {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	pos++

	rawPattern, nextPos, ok := scanSedDelimited(script, pos, delim)
	if !ok {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	rawReplacement, nextPos, ok := scanSedDelimited(script, nextPos, delim)
	if !ok {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}
	flags, nextPos, err := parseSedSinkFlags(script, nextPos)
	if err != nil {
		return nil, err
	}
	// Reject any additional commands after the single substitution.
	nextPos = skipSedTrailing(script, nextPos)
	if nextPos < len(script) {
		return nil, outsideSinkReject("sed", "builtin_argument", "sed")
	}

	spec := &GuardedLineReplace{
		Extended: extended,
		Fold:     flags.fold,
		Global:   flags.global,
		Ordinal:  flags.ordinal,
		Address:  addr,
	}

	if secretmatch.ContainsReferenceToken(rawPattern) {
		prefix, oldID, suffix, err := parseGuardedSedPattern(rawPattern, delim)
		if err != nil {
			return nil, err
		}
		if flags.fold || flags.ordinal > 1 {
			return nil, outsideSinkReject("sed", "non_sink_option", "flags")
		}
		spec.GuardedOldID = oldID
		spec.PublicPrefix = prefix
		spec.PublicSuffix = suffix
	} else {
		if rawPattern == "" {
			return nil, outsideSinkReject("sed", "builtin_argument", "sed")
		}
		spec.Pattern = unescapeSedDelimiter(rawPattern, delim)
	}

	pieces, err := parseSedSinkReplacement(rawReplacement, delim, spec.GuardedOldID != "")
	if err != nil {
		return nil, err
	}
	spec.Replacement = pieces
	return spec, nil
}

func skipSedSpace(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos
}

func skipSedTrailing(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == ';' || s[pos] == '\n') {
		pos++
	}
	return pos
}

func parseSedSinkAddress(s string, pos int) (*LineAddress, int, error) {
	firstKind, firstLine, next, ok := parseOneSedAddress(s, pos)
	if !ok {
		return nil, pos, nil
	}
	addr := &LineAddress{FirstKind: firstKind, FirstLine: firstLine}
	pos = skipSedSpace(s, next)
	if pos < len(s) && s[pos] == ',' {
		pos = skipSedSpace(s, pos+1)
		secondKind, secondLine, next2, ok2 := parseOneSedAddress(s, pos)
		if !ok2 {
			return nil, pos, outsideSinkReject("sed", "builtin_argument", "address")
		}
		addr.SecondKind, addr.SecondLine = secondKind, secondLine
		pos = skipSedSpace(s, next2)
	}
	if pos < len(s) && s[pos] == '!' {
		addr.Negate = true
		pos++
	}
	return addr, pos, nil
}

func parseOneSedAddress(s string, pos int) (AddressKind, int, int, bool) {
	if pos >= len(s) {
		return AddrNone, 0, pos, false
	}
	if s[pos] == '$' {
		return AddrLast, 0, pos + 1, true
	}
	if s[pos] >= '0' && s[pos] <= '9' {
		start := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		n, err := strconv.Atoi(s[start:pos])
		if err != nil || n < 1 {
			return AddrNone, 0, start, false
		}
		return AddrLine, n, pos, true
	}
	return AddrNone, 0, pos, false
}

// scanSedDelimited scans until an unescaped delimiter while skipping over
// complete managed reference tokens verbatim.
func scanSedDelimited(s string, pos int, delim byte) (string, int, bool) {
	start := pos
	for pos < len(s) {
		if strings.HasPrefix(s[pos:], "{{paintedwolf-secret:") {
			if idx := secretmatch.ReferenceTokenIndexes(s[pos:]); len(idx) > 0 && idx[0][0] == 0 {
				pos += idx[0][1]
				continue
			}
		}
		c := s[pos]
		if c == '\n' {
			return "", pos, false
		}
		if c == delim {
			return s[start:pos], pos + 1, true
		}
		if c == '\\' && pos+1 < len(s) {
			pos += 2
			continue
		}
		pos++
	}
	return "", pos, false
}

type sedSinkFlags struct {
	global  bool
	fold    bool
	ordinal int
}

func parseSedSinkFlags(s string, pos int) (sedSinkFlags, int, error) {
	var flags sedSinkFlags
	for pos < len(s) {
		c := s[pos]
		switch {
		case c == ' ' || c == '\t' || c == ';' || c == '\n':
			return flags, pos, nil
		case c == 'g' && !flags.global:
			flags.global = true
			pos++
		case (c == 'I' || c == 'i') && !flags.fold:
			flags.fold = true
			pos++
		case c >= '1' && c <= '9' && flags.ordinal == 0:
			start := pos
			for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
				pos++
			}
			n, err := strconv.Atoi(s[start:pos])
			if err != nil || n < 1 {
				return sedSinkFlags{}, pos, outsideSinkReject("sed", "non_sink_option", "flags")
			}
			flags.ordinal = n
		default:
			// Reject p, w, e, M, m, duplicate flags, or unknown flags.
			return sedSinkFlags{}, pos, outsideSinkReject("sed", "non_sink_option", string(c))
		}
	}
	return flags, pos, nil
}

// parseGuardedSedPattern parses ^<publicPrefix><$OLD><publicSuffix>$ as typed
// literals, never as regex source.
func parseGuardedSedPattern(raw string, delim byte) (prefix, oldID, suffix string, err error) {
	if !strings.HasPrefix(raw, "^") || !strings.HasSuffix(raw, "$") || len(raw) < 2 {
		return "", "", "", outsideSinkReject("sed", "builtin_argument", "pattern")
	}
	// Ensure trailing $ is not escaped.
	backslashes := 0
	for i := len(raw) - 2; i >= 0 && raw[i] == '\\'; i-- {
		backslashes++
	}
	if backslashes%2 == 1 {
		return "", "", "", outsideSinkReject("sed", "builtin_argument", "pattern")
	}
	body := raw[1 : len(raw)-1]
	matches := secretmatch.ReferenceTokenIndexes(body)
	if len(matches) != 1 {
		return "", "", "", outsideSinkReject("sed", "builtin_argument", "pattern")
	}
	m := matches[0]
	oldID = body[m[2]:m[3]]
	prefix, err = parsePublicLiteralSegment(body[:m[0]], delim)
	if err != nil {
		return "", "", "", err
	}
	suffix, err = parsePublicLiteralSegment(body[m[1]:], delim)
	if err != nil {
		return "", "", "", err
	}
	return prefix, oldID, suffix, nil
}

func parsePublicLiteralSegment(raw string, delim byte) (string, error) {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' {
			if i+1 >= len(raw) {
				return "", outsideSinkReject("sed", "builtin_argument", "pattern")
			}
			next := raw[i+1]
			// Allow escaping the delimiter or regex punctuation as literal bytes.
			if next == delim || strings.ContainsRune(`.*+?[](){}|^$\`, rune(next)) {
				b.WriteByte(next)
				i++
				continue
			}
			return "", outsideSinkReject("sed", "builtin_argument", "pattern")
		}
		if strings.ContainsRune(`.*+?[](){}|^$`, rune(c)) {
			return "", outsideSinkReject("sed", "builtin_argument", "pattern")
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

func unescapeSedDelimiter(raw string, delim byte) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) && raw[i+1] == delim {
			b.WriteByte(delim)
			i++
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

func parseSedSinkReplacement(raw string, delim byte, guardedRotation bool) ([]ReplacementPiece, error) {
	var pieces []ReplacementPiece
	var literal []byte
	flush := func() {
		if len(literal) > 0 {
			pieces = append(pieces, ReplacementPiece{Kind: PieceLiteral, Literal: literal})
			literal = nil
		}
	}
	for pos := 0; pos < len(raw); {
		if strings.HasPrefix(raw[pos:], "{{paintedwolf-secret:") {
			if idx := secretmatch.ReferenceTokenIndexes(raw[pos:]); len(idx) > 0 && idx[0][0] == 0 {
				flush()
				id := raw[pos+idx[0][2] : pos+idx[0][3]]
				pieces = append(pieces, ReplacementPiece{Kind: PieceSecretRef, SecretID: id})
				pos += idx[0][1]
				continue
			}
		}
		c := raw[pos]
		pos++
		switch {
		case c == '&':
			if guardedRotation {
				return nil, outsideSinkReject("sed", "builtin_argument", "replacement")
			}
			flush()
			pieces = append(pieces, ReplacementPiece{Kind: PieceGroup, Group: 0})
		case c == '\\' && pos < len(raw):
			e := raw[pos]
			pos++
			switch {
			case e == delim || e == '\\' || e == '&':
				literal = append(literal, e)
			case e == 't':
				literal = append(literal, '\t')
			case e >= '0' && e <= '9':
				if guardedRotation {
					return nil, outsideSinkReject("sed", "builtin_argument", "replacement")
				}
				flush()
				pieces = append(pieces, ReplacementPiece{Kind: PieceGroup, Group: int(e - '0')})
			case e == 'U' || e == 'L' || e == 'u' || e == 'l' || e == 'E' || e == 'n' || e == 'r':
				return nil, outsideSinkReject("sed", "builtin_argument", "replacement")
			default:
				literal = append(literal, e)
			}
		default:
			literal = append(literal, c)
		}
	}
	flush()
	return pieces, nil
}
