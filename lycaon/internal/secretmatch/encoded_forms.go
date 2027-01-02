package secretmatch

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// EncodedForms returns at most maxEncodedForms spellings. None is longer than
// maxEncodedExpansion bytes per source byte plus base64Padding: escaping a
// byte as \u00XX inside a further JSON string takes seven.
const (
	maxEncodedForms     = 25
	maxEncodedExpansion = 7
	base64Padding       = 4
)

// EncodedForms lists the spellings a serializer gives value on its way into a
// transcript, request, or file: percent-encoded for a URL with a space as + or
// %20, escaped inside a
// JSON string with and without HTML-safe escaping, with the doubled quotes of a
// single-quoted YAML string, as QuotedLine writes it, each of those inside one
// further JSON string, and base64 of the whole value. A form equal to value
// or to an earlier form is omitted.
func EncodedForms(value string) []string {
	if value == "" {
		return nil
	}
	seen := map[string]struct{}{value: {}}
	var forms []string
	add := func(form string) {
		if _, dup := seen[form]; dup {
			return
		}
		seen[form] = struct{}{}
		forms = append(forms, form)
	}
	nested := []func(string) string{jsonEscaped(true), jsonEscaped(false)}
	for _, serialize := range []func(string) string{url.QueryEscape, url.PathEscape, URIComponent, jsonEscaped(true), jsonEscaped(false), quotedBody, singleQuoted} {
		encoded := serialize(value)
		add(encoded)
		for _, again := range nested {
			add(again(encoded))
		}
	}
	raw := []byte(value)
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		add(encoding.EncodeToString(raw))
	}
	return forms
}

// URIComponent percent-encodes all but the unreserved characters of a URI.
func URIComponent(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

const (
	// minBase64Part is the shortest part of an encoding that identifies a value,
	// and what base64 decides of five bytes wherever they start.
	minBase64Part  = 6
	maxBase64Parts = 6
)

// base64Parts lists what base64 makes of value inside a longer text: the
// characters that value alone decides, for each position value can start at and
// in both alphabets.
func base64Parts(value string) []string {
	var parts []string
	for before := range 3 {
		padded := append(make([]byte, before), value...)
		from, to := (before*8+5)/6, len(padded)*8/6
		if to-from < minBase64Part {
			continue
		}
		for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			parts = append(parts, encoding.EncodeToString(padded)[from:to])
		}
	}
	return parts
}

// QuotedLine is the one spelling the host gives a protected text in a JSON,
// YAML or TOML file: a quoted string on one line, which the three read alike.
// Its body is a form of EncodedForms, so what is written is also found again.
// Text that is not UTF-8 has no such spelling.
func QuotedLine(value string) (string, bool) {
	if !utf8.ValidString(value) {
		return "", false
	}
	return `"` + quotedBody(value) + `"`, true
}

// quotedBody escapes, beyond what JSON asks, the characters that YAML and TOML
// refuse in plain sight.
func quotedBody(value string) string {
	var out strings.Builder
	for _, r := range jsonEscaped(false)(value) {
		if r >= 0x7f && r <= 0x9f || r == '\ufeff' || r == '\ufffe' || r == '\uffff' {
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

// singleQuoted spells value as the body of a single-quoted YAML string.
func singleQuoted(value string) string { return strings.ReplaceAll(value, "'", "''") }

// jsonEscaped spells value as the body of a JSON string literal.
func jsonEscaped(escapeHTML bool) func(string) string {
	return func(value string) string {
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(escapeHTML)
		if err := encoder.Encode(value); err != nil {
			return value
		}
		return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(buf.String(), "\n"), `"`), `"`)
	}
}
