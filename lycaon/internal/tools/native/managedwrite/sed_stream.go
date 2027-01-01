package managedwrite

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// CheckSedStream admits a sed that prints its result and has secrets in the
// replacements of its substitutions only. Such a run places a secret whole.
func CheckSedStream(bound commandprogram.BoundArgv) error {
	err := checkSedStream(bound)
	if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.SecretReferenceOutsideSink && reject.Data["secret_place"] != "path" {
		reject.Data["secret_place"] = "replacement"
		return reject
	}
	return err
}

func checkSedStream(bound commandprogram.BoundArgv) error {
	var scripts []string
	for _, item := range bound.Items {
		if item.Option == nil {
			continue
		}
		switch item.Option.Key {
		case "-E":
		case "-e":
			for _, value := range item.Option.Values {
				scripts = append(scripts, value.Value)
			}
		default:
			return outsideSinkReject("sed", "non_sink_option", item.Option.Key)
		}
	}
	files := bound.Operands()
	if len(scripts) == 0 {
		if len(files) == 0 {
			return outsideSinkReject("sed", "builtin_argument", "sed")
		}
		scripts, files = []string{files[0].Value}, files[1:]
	}
	for _, file := range files {
		if secretmatch.ContainsReferenceToken(file.Value) {
			return outsideSinkReject("sed", "path", "path")
		}
	}
	return checkSedSubstitutions(strings.Join(scripts, "\n"))
}

func checkSedSubstitutions(script string) error {
	unsupported := func() error { return outsideSinkReject("sed", "builtin_argument", "sed") }
	if script == "#n" || strings.HasPrefix(script, "#n\n") {
		return outsideSinkReject("sed", "non_sink_option", "#n")
	}
	placed := false
	for pos := skipSedTrailing(script, 0); pos < len(script); pos = skipSedTrailing(script, pos) {
		pos += len(sedSinkAddress.FindString(script[pos:]))
		if pos+1 >= len(script) || script[pos] != 's' {
			return unsupported()
		}
		delim := script[pos+1]
		// The stand-in of a secret consists of these characters.
		if delim == '\n' || delim == '\\' || standInByte(delim) {
			return unsupported()
		}
		pattern, next, ok := scanSedDelimited(script, pos+2, delim)
		if !ok {
			return unsupported()
		}
		replacement, next, ok := scanSedDelimited(script, next, delim)
		if !ok {
			return unsupported()
		}
		if secretmatch.ContainsReferenceToken(pattern) || placed && !besideSecrets(pattern) {
			// What an earlier substitution placed must not be searched.
			return &toolrejection.ToolReject{Code: policycode.SecretValueOpaque, NoFallback: true, Data: map[string]any{"command": "sed", "opaque_operation": "sed s" + string(delim) + pattern + string(delim)}}
		}
		if _, err := parseSedSinkReplacement(replacement, delim, false); err != nil {
			return err
		}
		placed = placed || secretmatch.ContainsReferenceToken(replacement)
		_, end, err := parseSedSinkFlags(script, next)
		if err != nil {
			return err
		}
		pos = end
	}
	if !placed {
		return unsupported()
	}
	return nil
}

// besideSecrets reports a plain text that no part of a placed secret can be
// in: it begins and ends with characters that no stand-in has.
func besideSecrets(pattern string) bool {
	if pattern == "" || strings.ContainsAny(pattern, `\.*[]^$+?(){}|`) {
		return false
	}
	return !standInByte(pattern[0]) && !standInByte(pattern[len(pattern)-1])
}

func standInByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("{}:-", c) >= 0
}
