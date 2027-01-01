package webresearch

import (
	"bytes"
	"net/http"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/promptattach/docformat"
)

// mimeClass distinguishes readable source bodies from non-document assets.
type mimeClass string

const (
	mimeVisual      mimeClass = "visual"
	mimeTextual     mimeClass = "textual"
	mimeDocument    mimeClass = "document"
	mimeBinary      mimeClass = "binary"
	mimeUnsupported mimeClass = "unsupported"
)

var visualExt = map[string]struct{}{
	".svg": {},
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".webp": {}, ".ico": {},
}

var binaryExt = map[string]struct{}{
	".woff": {}, ".woff2": {}, ".ttf": {}, ".otf": {}, ".eot": {},
}

var textualExt = map[string]struct{}{
	".html": {}, ".htm": {}, ".css": {}, ".js": {}, ".mjs": {}, ".cjs": {},
	".json": {}, ".xml": {}, ".txt": {}, ".md": {}, ".markdown": {},
	".yaml": {}, ".yml": {}, ".ts": {}, ".tsx": {}, ".jsx": {}, ".map": {},
	".csv": {}, ".tsv": {}, ".svgz": {},
}

var unsupportedExt = map[string]struct{}{
	".zip": {}, ".tar": {}, ".gz": {}, ".tgz": {}, ".bz2": {}, ".7z": {}, ".rar": {},
	".mp4": {}, ".webm": {}, ".mov": {}, ".mp3": {}, ".wav": {}, ".ogg": {},
	".wasm": {}, ".exe": {}, ".dll": {}, ".so": {}, ".dmg": {},
}

// classifyFetchMIME classifies the declared type and bounded content prefix.
func classifyFetchMIME(contentType, urlPath string, body []byte) (mimeClass, string) {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	ext := strings.ToLower(path.Ext(strings.TrimSpace(urlPath)))

	if _, ok := fetchDocumentFormat(contentType, urlPath, body); ok {
		return mimeDocument, "document"
	}

	switch {
	case ct == "application/zip", ct == "application/x-tar",
		ct == "application/gzip", ct == "application/x-gzip",
		strings.HasPrefix(ct, "video/"), strings.HasPrefix(ct, "audio/"),
		ct == "application/wasm":
		return mimeUnsupported, "content_type"
	}

	if strings.HasPrefix(ct, "image/") {
		return mimeVisual, "content_type"
	}
	if strings.HasPrefix(ct, "text/") ||
		jsonMediaType(ct) ||
		ct == "application/javascript" ||
		ct == "application/x-javascript" ||
		ct == "application/ecmascript" ||
		ct == "application/xml" ||
		ct == "application/xhtml+xml" ||
		ct == "application/yaml" ||
		ct == "application/x-yaml" {
		return mimeTextual, "content_type"
	}

	if strings.HasPrefix(ct, "font/") ||
		ct == "application/font-woff" ||
		ct == "application/font-woff2" ||
		ct == "application/vnd.ms-fontobject" {
		return mimeBinary, "content_type"
	}

	// Undeclared types use extension hints, then bounded content inspection.
	if ct == "" || ct == "application/octet-stream" {
		if _, ok := unsupportedExt[ext]; ok {
			return mimeUnsupported, "extension"
		}
		if _, ok := visualExt[ext]; ok {
			return mimeVisual, "extension"
		}
		if _, ok := textualExt[ext]; ok {
			return mimeTextual, "extension"
		}
		if _, ok := binaryExt[ext]; ok {
			return mimeBinary, "extension"
		}
		trim := strings.TrimSpace(string(body))
		if strings.HasPrefix(trim, "<") && looksMostlyText(body) {
			return mimeTextual, "sniff"
		}
		if looksMostlyText(body) && !hasNUL(body) {
			return mimeTextual, "sniff"
		}
		if hasNUL(body) {
			return mimeUnsupported, "binary_sniff"
		}
	}

	if ct == "application/octet-stream" {
		return mimeUnsupported, "octet_stream"
	}
	if ct != "" {
		return mimeUnsupported, "content_type"
	}
	return mimeUnsupported, "unknown"
}

// fetchDocumentFormat names the document format of a response. A declared type
// outranks the address: a page about a missing report is a page.
func fetchDocumentFormat(contentType, urlPath string, body []byte) (docformat.Format, bool) {
	ct := mediaTypeOnly(contentType)
	switch ct {
	case "", "application/octet-stream", "application/zip", "application/x-zip-compressed":
		return docformat.Detect(urlPath, "", body)
	}
	return docformat.Detect("", ct, body)
}

func hasNUL(b []byte) bool {
	return bytes.IndexByte(b, 0) >= 0
}

func looksMostlyText(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	sample := b
	if len(sample) > 512 {
		sample = sample[:512]
	}
	nonPrint := 0
	for _, c := range sample {
		if c == 0 {
			return false
		}
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			nonPrint++
		}
	}
	return nonPrint*10 <= len(sample) // ≤10% control bytes
}

// mediaTypeOnly strips parameters from a Content-Type header value.
func mediaTypeOnly(contentType string) string {
	return strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
}

// shouldExtractHTML reports whether a response body should be converted from
// HTML to markdown. Explicit non-HTML types stay literal even when they begin
// with '<'.
func shouldExtractHTML(contentType, body string) bool {
	ct := mediaTypeOnly(contentType)
	if ct == "text/html" || ct == "application/xhtml+xml" {
		return true
	}
	if ct != "" && ct != "application/octet-stream" {
		return false
	}
	return mediaTypeOnly(http.DetectContentType([]byte(body))) == "text/html"
}

const researchAcceptHeader = "text/html,application/xhtml+xml,text/plain;q=0.9,*/*;q=0.8"
