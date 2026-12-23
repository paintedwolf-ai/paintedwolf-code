package secretmatch

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
)

// EncodedForms returns at most maxEncodedForms spellings. None is longer than
// maxEncodedExpansion bytes per source byte plus base64Padding: escaping a
// byte as \u00XX inside a further JSON string takes seven.
const (
	maxEncodedForms     = 19
	maxEncodedExpansion = 7
	base64Padding       = 4
)

// EncodedForms lists the spellings a serializer gives value on its way into a
// transcript, request, or file: percent-encoded for a URL, escaped inside a
// JSON string with and without HTML-safe escaping, each of those inside one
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
	for _, serialize := range []func(string) string{url.QueryEscape, url.PathEscape, jsonEscaped(true), jsonEscaped(false), yamlSingleQuoted} {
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

// yamlSingleQuoted spells value as the body of a YAML single-quoted scalar
// (where single quotes are escaped by doubling).
func yamlSingleQuoted(value string) string {
	if !strings.Contains(value, "'") {
		return value
	}
	return strings.ReplaceAll(value, "'", "''")
}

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
