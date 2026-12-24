package fsname

import (
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
)

const (
	stagingSuffix = ".tmp"
	stagingDigits = 24
)

// StagingName is the name beside target under which the app prepares what it
// then moves to target.
func StagingName(target string, nonce [stagingDigits / 2]byte) string {
	return "." + target + "." + hex.EncodeToString(nonce[:]) + stagingSuffix
}

// StagedTarget returns the target of a StagingName.
func StagedTarget(name string) (string, bool) {
	rest, prepared := strings.CutSuffix(name, stagingSuffix)
	rest, hidden := strings.CutPrefix(rest, ".")
	digits := len(rest) - stagingDigits
	if !prepared || !hidden || digits < 2 || rest[digits-1] != '.' || strings.Trim(rest[digits:], "0123456789abcdef") != "" {
		return "", false
	}
	return rest[:digits-1], true
}

// StagingPatterns match the staging names of targets in folder, and what lies
// below them. The targets match without case, as a volume may look them up.
// Each pattern has at most limit bytes; a target too long for one stands for
// every target in the folder.
func StagingPatterns(folder string, targets []string, limit int) []string {
	head := "^" + regexp.QuoteMeta(folder) + `/\.(`
	tail := `)\.` + strings.Repeat("[0-9a-f]", stagingDigits) + regexp.QuoteMeta(stagingSuffix) + "(/|$)"
	var out, some []string
	size := 0
	flush := func() {
		if len(some) > 0 {
			out = append(out, head+strings.Join(some, "|")+tail)
		}
		some, size = nil, 0
	}
	for _, target := range targets {
		var pattern strings.Builder
		for _, r := range target {
			if lower, upper := unicode.ToLower(r), unicode.ToUpper(r); lower != upper && r < unicode.MaxASCII {
				pattern.WriteString("[" + string(lower) + string(upper) + "]")
				continue
			}
			pattern.WriteString(regexp.QuoteMeta(string(r)))
		}
		room := limit - len(head) - len(tail)
		if pattern.Len() > room {
			return []string{head + "[^/]+" + tail}
		}
		if size+pattern.Len() > room {
			flush()
		}
		some = append(some, pattern.String())
		size += pattern.Len() + 1
	}
	flush()
	return out
}
