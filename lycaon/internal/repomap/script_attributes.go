package repomap

import (
	"bytes"
	"strings"
)

// HasEmbeddedSource reports whether an embedded region needs its own parse.
func HasEmbeddedSource(src []byte) bool { return len(bytes.TrimSpace(src)) != 0 }

// ScriptAttributes consumes complete CST attributes from a single script
// start tag. A data attribute containing language-like text is not a selector.
type ScriptAttributes struct {
	language, mime     string
	setup, unsupported bool
}

// Add accepts the source slice for one attribute or directive_attribute.
func (a *ScriptAttributes) Add(raw string) {
	key, value, assigned := strings.Cut(raw, "=")
	key = strings.ToLower(strings.TrimSpace(key))
	switch key {
	case "setup":
		a.setup = true
		return
	case ":lang", "v-bind:lang", ":type", "v-bind:type", "v-bind":
		a.unsupported = true
		return
	case "type", "lang":
	default:
		return
	}
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value = value[1 : len(value)-1]
	}
	value = strings.ToLower(strings.TrimSpace(value))
	if !assigned || value == "" {
		a.unsupported = true
		return
	}
	if key == "type" {
		if a.mime != "" {
			a.unsupported = true
		}
		a.mime = value
	} else {
		if a.language != "" {
			a.unsupported = true
		}
		a.language = value
	}
}

func (a ScriptAttributes) Setup() bool { return a.setup }

// Language returns the registered grammar name. Empty means the script
// has an unsupported, dynamic or conflicting language declaration.
func (a ScriptAttributes) Language() string {
	if a.unsupported {
		return ""
	}
	var lang string
	switch a.language {
	case "":
	case "js", "javascript":
		lang = "javascript"
	case "ts", "typescript":
		lang = "typescript"
	case "tsx":
		lang = "tsx"
	default:
		return ""
	}
	var mime string
	switch a.mime {
	case "", "module":
	case "text/javascript", "application/javascript", "text/ecmascript", "application/ecmascript":
		mime = "javascript"
	case "application/typescript", "text/typescript":
		mime = "typescript"
	default:
		return ""
	}
	if lang != "" && mime != "" && mime != lang {
		return ""
	}
	if lang != "" {
		return lang
	}
	if mime != "" {
		return mime
	}
	return "javascript"
}
