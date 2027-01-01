package secretcap

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// base64Run is a candidate encoded span; eight characters encode the shortest admitted value.
var base64Run = regexp.MustCompile(`[A-Za-z0-9+/_-]{8,}={0,2}`)

// ReferenceEchoes rewrites echoed secret values, plain and in every serialized
// spelling secretmatch.EncodedForms lists, back to their secret references. A
// base64 span that embeds a value among other bytes, such as a Basic
// credential, is masked whole, and so is a line that stands apart from the rest
// of its value.
func (r *Resolution) ReferenceEchoes(text string) string {
	if r == nil || len(r.values) == 0 || text == "" {
		return text
	}
	text = r.notedEncodings(text)
	text = base64Run.ReplaceAllStringFunc(text, r.decodedEcho)
	return r.maskLines(r.ReferenceValues(text))
}

// notedEncodings names the encodings this call made, which would else be
// masked as any other.
func (r *Resolution) notedEncodings(text string) string {
	for _, id := range slices.Sorted(maps.Keys(r.spellings)) {
		for _, noted := range r.spellings[id] {
			if base64Run.FindString(noted) == noted {
				text = strings.ReplaceAll(text, noted, secretmatch.ReferenceToken(id))
			}
		}
	}
	return text
}

// maskLines hides the single lines of a value, as a diff or an excerpt shows
// them.
func (r *Resolution) maskLines(text string) string {
	var lines []string
	for _, v := range r.values {
		for _, line := range secretmatch.ManagedLines(v.value) {
			lines = append(append(lines, line), secretmatch.EncodedForms(line)...)
		}
	}
	slices.SortFunc(lines, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	for _, line := range lines {
		text = strings.ReplaceAll(text, line, executionRedaction)
	}
	return text
}

// decodedEcho also tries the run past a glued prefix of up to three
// characters, such as the n of an escaped newline in serialized output.
func (r *Resolution) decodedEcho(run string) string {
	return rewriteBase64Echo(run, func(yield func(string, string) bool) {
		for id, value := range r.values {
			if !yield(id, value.value) {
				return
			}
		}
	})
}

func rewriteBase64Echo(run string, values iter.Seq2[string, string]) string {
	return rewriteBase64Matches(run, nil, values)
}

func rewriteBase64Matches(run string, found map[string]bool, values iter.Seq2[string, string]) string {
	for offset := 0; offset < 4 && len(run)-offset >= 8; offset++ {
		decoded, ok := decodeBase64Run(run[offset:])
		if !ok {
			continue
		}
		embedded := false
		exact := ""
		for id, value := range values {
			if value == "" {
				continue
			}
			if !bytes.Contains(decoded, []byte(value)) {
				continue
			}
			if found != nil {
				found[secretmatch.ReferenceToken(id)] = true
			}
			if string(decoded) == value && (exact == "" || id < exact) {
				exact = id
			}
			embedded = true
		}
		if exact != "" {
			return run[:offset] + secretmatch.ReferenceToken(exact)
		}
		if embedded {
			return run[:offset] + executionRedaction
		}
	}
	return run
}

func decodeBase64Run(run string) ([]byte, bool) {
	raw := strings.TrimRight(run, "=")
	encoding := base64.RawStdEncoding
	if strings.ContainsAny(raw, "-_") {
		if strings.ContainsAny(raw, "+/") {
			return nil, false
		}
		encoding = base64.RawURLEncoding
	}
	decoded, err := encoding.DecodeString(raw)
	return decoded, err == nil
}

// ReferenceEchoesIn applies ReferenceEchoes to every string in structured data.
func (r *Resolution) ReferenceEchoesIn(value any) any {
	if r == nil || len(r.values) == 0 {
		return value
	}
	switch v := value.(type) {
	case string:
		return r.ReferenceEchoes(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = r.ReferenceEchoesIn(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = r.ReferenceEchoesIn(child)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, child := range v {
			out[i] = r.ReferenceEchoes(child)
		}
		return out
	default:
		return v
	}
}
