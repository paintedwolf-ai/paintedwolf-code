package repomap

import "strings"

// EmbedAttributes consumes complete CST attributes from a single script or
// style start tag. A data attribute containing language-like text is not a
// selector.
type EmbedAttributes struct {
	language, mime     string
	setup, unsupported bool
}

// Add accepts the source slice for one attribute or directive_attribute.
func (a *EmbedAttributes) Add(raw string) {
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

func (a EmbedAttributes) Setup() bool { return a.setup }

// Declared returns the language or type written on the element, for reporting.
func (a EmbedAttributes) Declared() string {
	if a.language != "" {
		return a.language
	}
	return a.mime
}

// scriptDataTypes are the script types that hold data or templates. Every
// other type that names no supported language could be code.
var scriptDataTypes = map[string]bool{
	"application/json": true, "application/ld+json": true, "importmap": true, "speculationrules": true,
	"text/html": true, "text/template": true, "text/x-template": true, "text/x-handlebars-template": true,
	"text/plain": true, "text/xml": true, "application/xml": true,
}

// Data reports a script element that holds data instead of code.
func (a EmbedAttributes) Data() bool {
	return !a.unsupported && a.language == "" && scriptDataTypes[a.mime]
}

// StyleLanguage returns the registered grammar name of a style element. Empty
// means a preprocessor, dynamic or conflicting language declaration.
func (a EmbedAttributes) StyleLanguage() string {
	if a.unsupported || a.language != "" && a.language != "css" || a.mime != "" && a.mime != "text/css" {
		return ""
	}
	return "css"
}

// ScriptLanguage returns the registered grammar name of a script element, or
// undeclared for one that names none. Empty means it holds data or has an unsupported, dynamic or conflicting
// language declaration.
func (a EmbedAttributes) ScriptLanguage(undeclared string) string {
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
	return undeclared
}
