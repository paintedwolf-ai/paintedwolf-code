package fileoutline

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const maxConfigNestedKeys = 48

// enrichConfigOutline qualifies nested configuration keys as parent.child.
func enrichConfigOutline(res *Result, text string) {
	switch res.Language {
	case "json", "json5":
		addConfigKeys(res, text, walkJSONKeys)
	case "yaml":
		addConfigKeys(res, text, walkYAMLKeys)
	case "toml":
		enrichTOMLOutline(res, text)
	}
}

func enrichTOMLOutline(res *Result, text string) {
	// Section headers qualify nested keys alongside the parser's bare keys.
	lines := strings.Split(text, "\n")
	section := ""
	seen := symbolNameSet(res.Symbols)
	var extra []Symbol
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") && !strings.HasPrefix(t, "[[") {
			section = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(t, "["), "]"))
			continue
		}
		if section == "" || !strings.Contains(t, "=") {
			continue
		}
		key := strings.TrimSpace(strings.SplitN(t, "=", 2)[0])
		if key == "" || strings.HasPrefix(key, "#") {
			continue
		}
		name := section + "." + key
		if seen[name] {
			continue
		}
		seen[name] = true
		extra = append(extra, Symbol{Kind: "field", Name: name, Line: i + 1})
		if len(extra) >= maxConfigNestedKeys {
			break
		}
	}
	if len(extra) > 0 {
		res.Symbols = appendConfigSymbols(res.Symbols, extra)
	}
}

// configKeyWalk calls visit for each key of a document's top mapping, and for
// the keys below one when visit asks for them, in the order they are written.
type configKeyWalk func(text string, visit func(parent, key string, line int) (below bool)) error

// addConfigKeys names every top-level key and the first nested ones.
func addConfigKeys(res *Result, text string, walk configKeyWalk) {
	var keys []Symbol
	nested := 0
	err := walk(text, func(parent, key string, line int) bool {
		if parent != "" {
			if nested < maxConfigNestedKeys {
				nested++
				keys = append(keys, Symbol{Kind: "field", Name: parent + "." + key, Line: line})
			}
			return false
		}
		keys = append(keys, Symbol{Kind: "field", Name: key, Line: line})
		return nested < maxConfigNestedKeys
	})
	if err == nil && len(keys) > 0 {
		res.Symbols = appendConfigSymbols(res.Symbols, keys)
	}
}

func walkJSONKeys(text string, visit func(parent, key string, line int) bool) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	offset, line := 0, 1
	var object func(parent string) error
	object = func(parent string) error {
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			// A key holds no line break, so its end is on its line.
			end := int(decoder.InputOffset())
			line += strings.Count(text[offset:end], "\n")
			offset = end
			key, _ := token.(string)
			below := visit(parent, key, line)
			if !below || !startsObject(text[end:]) {
				var value json.RawMessage
				if err := decoder.Decode(&value); err != nil {
					return err
				}
				continue
			}
			if _, err := decoder.Token(); err != nil {
				return err
			}
			if err := object(key); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return err
	}
	if err := object(""); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("text after the JSON document")
	}
	return nil
}

// startsObject reports whether the value after a JSON key is an object.
func startsObject(afterKey string) bool {
	return strings.HasPrefix(strings.TrimLeft(afterKey, ": \t\r\n"), "{")
}

func walkYAMLKeys(text string, visit func(parent, key string, line int) bool) error {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		return err
	}
	if len(document.Content) == 0 {
		return nil
	}
	var mapping func(parent string, node *yaml.Node)
	mapping = func(parent string, node *yaml.Node) {
		if node.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			// Merged keys are named under the anchor that writes them.
			if key.Kind != yaml.ScalarNode || key.Tag == "!!merge" {
				continue
			}
			if visit(parent, key.Value, key.Line) {
				mapping(key.Value, node.Content[i+1])
			}
		}
	}
	mapping("", document.Content[0])
	return nil
}

// appendConfigSymbols adds qualified config keys even when they share a line
// with an existing bare key.
func appendConfigSymbols(primary, extra []Symbol) []Symbol {
	type place struct {
		name string
		line int
	}
	seen := make(map[place]bool, len(primary))
	for _, s := range primary {
		seen[place{s.Name, s.Line}] = true
	}
	out := slices.Clone(primary)
	for _, s := range extra {
		if at := (place{s.Name, s.Line}); !seen[at] {
			seen[at] = true
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b Symbol) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Name, b.Name))
	})
	return out
}

func symbolNameSet(symbols []Symbol) map[string]bool {
	out := make(map[string]bool, len(symbols))
	for _, s := range symbols {
		out[s.Name] = true
	}
	return out
}

func isConfigLanguage(lang, path string) bool {
	switch lang {
	case "json", "json5", "yaml", "toml":
		return true
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json", ".yaml", ".yml", ".toml":
		return true
	}
	base := strings.ToLower(filepath.Base(path))
	return base == "package.json" || base == "tsconfig.json" || base == "cargo.toml"
}
