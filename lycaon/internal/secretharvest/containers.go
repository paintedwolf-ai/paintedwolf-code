package secretharvest

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/textfile"
)

// Pair is one parsed name/value binding.
type Pair struct {
	Name  string
	Value string
}

// ErrNotReadable reports a container whose values the host cannot read.
var ErrNotReadable = errors.New("the values in a binary key store cannot be read")

// ParseContainer extracts bounded JSON, YAML, and key-value bindings, and the
// body of every PEM private key.
func ParseContainer(container string, content []byte) ([]Pair, error) {
	if len(content) == 0 {
		return nil, nil
	}
	if protectedpath.IsKeyStore(container) {
		return nil, ErrNotReadable
	}
	content = readableText(content)
	text := string(content)
	pairs := privateKeyLines(text)
	if !protectedpath.IsPublicKeyFile(container) {
		pairs = append(pairs, bindings(container, content)...)
	}
	out := pairs[:0]
	for _, p := range pairs {
		if harvestable(p.Value) {
			out = append(out, p)
		}
		if len(out) >= MaxValuesPerContainer {
			break
		}
	}
	return out, nil
}

// readableText decodes text in any encoding the app reads. Bytes that are no
// text in between do not hide the values around them.
func readableText(content []byte) []byte {
	if text, _, err := textfile.Decode(content, textfile.LimitsForRaw(int64(len(content)))); err == nil {
		return []byte(text)
	}
	return bytes.ToValidUTF8(bytes.ReplaceAll(content, []byte{0}, nil), nil)
}

func bindings(container string, content []byte) []Pair {
	var doc any
	if json.Valid(content) && json.Unmarshal(content, &doc) == nil {
		return walkDoc("", doc, true)
	}
	if looksYAML(container) && yaml.Unmarshal(content, &doc) == nil {
		return walkDoc("", doc, false)
	}
	return parseLines(string(content))
}

const pemKeyLineBytes = 40

// privateKeyLines returns the body lines of every PEM private key in text, so a
// part of a key is recognized too. The first of several lines is left out: it
// states the format and is the same in many keys.
func privateKeyLines(text string) []Pair {
	var out []Pair
	for {
		_, rest, found := strings.Cut(text, "PRIVATE KEY-----")
		if !found {
			return out
		}
		body, after, closed := strings.Cut(rest, "-----END ")
		if !closed {
			return out
		}
		var lines []Pair
		for _, line := range strings.Fields(body) {
			if len(line) >= pemKeyLineBytes {
				lines = append(lines, Pair{Name: "private key", Value: line})
			}
		}
		if len(lines) > 1 {
			lines = lines[1:]
		}
		out = append(out, lines...)
		_, text, _ = strings.Cut(after, "-----")
	}
}

func looksYAML(container string) bool {
	lower := strings.ToLower(container)
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
}

// parseLines reads KEY=VALUE bindings: dotenv, ini, and properties shapes.
func parseLines(text string) []Pair {
	var out []Pair
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		eq := strings.IndexAny(line, "=:")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:eq])
		value := strings.TrimSpace(line[eq+1:])
		value = strings.Trim(value, `"'`)
		if name == "" || value == "" || strings.HasPrefix(value, "-----BEGIN ") {
			continue
		}
		out = append(out, Pair{Name: name, Value: value})
	}
	return out
}

// walkDoc lists a document's strings. In a JSON credential file the published
// fields are left out.
func walkDoc(prefix string, doc any, jsonFile bool) []Pair {
	var out []Pair
	switch node := doc.(type) {
	case map[string]any:
		for key, child := range node {
			if jsonFile && protectedpath.IsPublicCredentialField(key) && isTextOrTexts(child) {
				continue
			}
			out = append(out, walkDoc(joinPath(prefix, key), child, jsonFile)...)
		}
	case map[any]any:
		for key, child := range node {
			out = append(out, walkDoc(joinPath(prefix, toKey(key)), child, jsonFile)...)
		}
	case []any:
		for i, child := range node {
			out = append(out, walkDoc(joinPath(prefix, strconv.Itoa(i)), child, jsonFile)...)
		}
	case string:
		if prefix != "" {
			out = append(out, Pair{Name: prefix, Value: node})
		}
	}
	return out
}

func isTextOrTexts(value any) bool {
	items, list := value.([]any)
	if !list {
		_, text := value.(string)
		return text
	}
	return !slices.ContainsFunc(items, func(item any) bool { _, text := item.(string); return !text })
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func toKey(key any) string {
	if s, ok := key.(string); ok {
		return s
	}
	return ""
}

// Container bindings use the stricter harvested floor.
func harvestable(value string) bool {
	if utf8.RuneCountInString(value) < secretmatch.MinNeedleRunes(false) {
		return false
	}
	lower := strings.ToLower(value)
	if lower == "true" || lower == "false" {
		return false
	}
	if _, err := strconv.ParseFloat(value, 64); err == nil {
		return false
	}
	return true
}
