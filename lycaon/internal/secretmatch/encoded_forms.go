package secretmatch

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"
)

// No spelling is longer than maxEncodedExpansion bytes per source byte plus
// base64Padding: escaping a byte as \u00XX inside a further JSON string takes seven.
const (
	maxEncodedExpansion = 7
	base64Padding       = 4
)

var (
	nestedSerializers = []func(string) string{jsonEscaped(true), jsonEscaped(false)}
	serializers       = []func(string) string{
		url.QueryEscape, url.PathEscape, jsonEscaped(true), jsonEscaped(false),
		fileEscaped(`\u%04x`), fileEscaped(`\u%04X`), yamlDoubleQuoted, yamlSingleQuoted,
	}
	wholeValueEncodings = []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}

	// maxEncodedForms is the most spellings EncodedForms returns for one value.
	maxEncodedForms = int64(len(serializers)*(1+len(nestedSerializers)) + len(wholeValueEncodings))
)

// EncodedForms lists the spellings a serializer gives value on its way into a
// transcript, request, or file: percent-encoded for a URL, escaped inside a
// JSON string with and without HTML-safe escaping, escaped as an edited JSON,
// YAML or TOML file states it, each of those inside one further JSON string,
// and base64 of the whole value. A form equal to value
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
	for _, serialize := range serializers {
		encoded := serialize(value)
		add(encoded)
		for _, again := range nestedSerializers {
			add(again(encoded))
		}
	}
	raw := []byte(value)
	for _, encoding := range wholeValueEncodings {
		add(encoding.EncodeToString(raw))
	}
	return forms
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

// fileEscaped spells value as edited JSON and TOML files do, which differ in
// the case of the digits: only quotes, backslashes and ASCII control characters
// are escaped.
func fileEscaped(control string) func(string) string {
	short := map[rune]string{'"': `\"`, '\\': `\\`, '\b': `\b`, '\t': `\t`, '\n': `\n`, '\f': `\f`, '\r': `\r`}
	return func(value string) string {
		var out strings.Builder
		for _, r := range value {
			if escape, ok := short[r]; ok {
				out.WriteString(escape)
			} else if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&out, control, r)
			} else {
				out.WriteRune(r)
			}
		}
		return out.String()
	}
}

// yamlDoubleQuoted spells value as the body of a double-quoted YAML string.
func yamlDoubleQuoted(value string) string {
	if !strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return value // jsonEscaped has the only escapes it needs
	}
	quoted, err := yaml.Marshal(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: value})
	if err != nil {
		return value
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(string(quoted), "\n"), `"`), `"`)
}

// yamlSingleQuoted spells value as the body of a single-quoted YAML string.
func yamlSingleQuoted(value string) string { return strings.ReplaceAll(value, "'", "''") }
