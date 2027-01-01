package managedwrite

import (
	"regexp"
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

// MalformedReference refuses a word with a broken secret reference.
func MalformedReference(command string) error {
	return &toolrejection.ToolReject{
		Code:       policycode.SecretReferenceMalformed,
		Retryable:  true,
		Data:       map[string]any{"command": command},
		NoFallback: true,
	}
}

// ParseSedRotation recognizes sed -i 's/^TEXT$OLD TEXT$/NEW LINE/' FILE: an
// edit that finds its line by a secret. Every other form with a secret is an
// ordinary sed.
func ParseSedRotation(bound commandprogram.BoundArgv) (*Request, bool) {
	var scripts []string
	for _, item := range bound.Items {
		if item.Option == nil {
			continue
		}
		switch values := item.Option.Values; item.Option.Key {
		case "-i":
			if len(values) > 0 && values[0].Value != "" {
				return nil, false
			}
		case "-E":
		case "-e":
			scripts = append(scripts, values[0].Value)
		default:
			return nil, false
		}
	}
	operands := bound.Operands()
	// BSD sed takes an empty backup suffix as a word of its own.
	if len(operands) > 0 && operands[0].Value == "" {
		operands = operands[1:]
	}
	if len(scripts) == 0 && len(operands) > 0 {
		scripts, operands = []string{operands[0].Value}, operands[1:]
	}
	if len(scripts) != 1 || len(operands) != 1 {
		return nil, false
	}
	target := operands[0]
	if target.Value == "" || target.Value == "-" || target.ProcessSubstitution() != nil || secretmatch.ContainsReferenceToken(target.Value) {
		return nil, false
	}
	line, ok := parseRotation(scripts[0])
	return &Request{Kind: KindGuardedLineReplace, Command: "sed", Target: target.Value, GuardedLine: line}, ok
}

func parseRotation(script string) (*GuardedLineReplace, bool) {
	script = strings.TrimLeft(script, " \t")
	address := sedSinkAddress.FindString(script)
	script = script[len(address):]
	if len(script) < 2 || script[0] != 's' || script[1] == '\\' || script[1] == '\n' {
		return nil, false
	}
	delim := script[1]
	pattern, next, ok := scanSedDelimited(script, 2, delim)
	if !ok {
		return nil, false
	}
	replacement, next, ok := scanSedDelimited(script, next, delim)
	// The pattern is a whole line, so g adds nothing.
	if flags := strings.TrimRight(script[min(next, len(script)):], " \t;\n"); !ok || flags != "" && flags != "g" {
		return nil, false
	}
	if len(pattern) < 2 || pattern[0] != '^' || pattern[len(pattern)-1] != '$' {
		return nil, false
	}
	pattern = pattern[1 : len(pattern)-1]
	old := secretmatch.ReferenceTokenIndexes(pattern)
	if len(old) != 1 {
		return nil, false
	}
	prefix, before := literalSegment(pattern[:old[0][0]], delim)
	suffix, after := literalSegment(pattern[old[0][1]:], delim)
	line, whole := rotatedLine(replacement, delim)
	return &GuardedLineReplace{OldID: pattern[old[0][2]:old[0][3]], Prefix: prefix, Suffix: suffix, Address: address, Replacement: line}, before && after && whole
}

var sedSinkAddress = regexp.MustCompile(`^(?:(?:[1-9][0-9]*|\$)[ \t]*(?:,[ \t]*(?:[1-9][0-9]*|\$)[ \t]*)?!?[ \t]*)?`)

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

// literalSegment is the text that a part of a pattern matches, if it is only
// literal text.
func literalSegment(raw string, delim byte) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' {
			if i++; i == len(raw) || raw[i] != delim && strings.IndexByte(`.*+?[](){}|^$\`, raw[i]) < 0 {
				return "", false
			}
			c = raw[i]
		} else if strings.IndexByte(`.*+?[](){}|^$`, c) >= 0 {
			return "", false
		}
		b.WriteByte(c)
	}
	return b.String(), true
}

// rotatedLine is the line that a replacement writes, if it takes nothing from
// the line it replaces, which holds a secret.
func rotatedLine(raw string, delim byte) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '&' {
			return "", false
		}
		if c == '\\' && i+1 < len(raw) {
			i++
			switch c = raw[i]; {
			case c == delim:
			case c == 't':
				c = '\t'
			case c >= '0' && c <= '9', strings.IndexByte("ULulEnr", c) >= 0:
				return "", false
			}
		}
		b.WriteByte(c)
	}
	return b.String(), true
}
