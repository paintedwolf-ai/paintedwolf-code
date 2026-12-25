package repomap

import "strings"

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

// scriptDataTypes are the script types that hold data or templates. Every
// other type that names no supported language could be code.
var scriptDataTypes = map[string]bool{
	"application/json": true, "application/ld+json": true, "importmap": true, "speculationrules": true,
	"text/html": true, "text/template": true, "text/x-template": true, "text/x-handlebars-template": true,
	"text/ng-template": true, "text/plain": true, "text/xml": true, "application/xml": true,
}

// Data reports a script element that holds data instead of code.
func (a ScriptAttributes) Data() bool {
	return !a.unsupported && a.language == "" && (scriptDataTypes[a.mime] || strings.HasPrefix(a.mime, "x-shader/"))
}

// Language returns the registered grammar name, or undeclared for a script that
// names none. Empty means that the declaration is unsupported, dynamic or
// conflicting.
func (a ScriptAttributes) Language(undeclared string) string {
	if a.unsupported {
		return ""
	}
	var lang string
	switch a.language {
	case "":
	case "js", "javascript", "jsx":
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
	case "text/javascript", "application/javascript", "text/ecmascript", "application/ecmascript", "text/babel", "text/jsx":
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
	return undeclared
}
