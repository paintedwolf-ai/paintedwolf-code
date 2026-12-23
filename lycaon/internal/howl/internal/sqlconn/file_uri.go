package sqlconn

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
)

// FileURI encodes only host-private workspace images and their ledger.
// Keep the native path for all filesystem operations, including sidecar checks.
func FileURI(path string) (url.URL, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexByte(path, 0) >= 0 {
		return url.URL{}, errors.New("invalid private database location")
	}
	if filepath.Separator == '\\' {
		return windowsFileURI(path)
	}
	return url.URL{Scheme: "file", Path: path}, nil
}

func windowsFileURI(path string) (url.URL, error) {
	drive, extended := strings.CutPrefix(path, `\\?\`)
	if len(drive) < 4 || drive[1:3] != `:\` || !(drive[0] >= 'a' && drive[0] <= 'z' || drive[0] >= 'A' && drive[0] <= 'Z') {
		return url.URL{}, errors.New("invalid private database drive path")
	}
	// IsLocal applies the native reserved-device check on Windows. Reject
	// alternate data streams and trailing-dot/space aliases before URI encoding.
	for part := range strings.SplitSeq(drive[3:], `\`) {
		if !filepath.IsLocal(part) || strings.ContainsAny(part, ":/?*<>|\"\x00") || strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			return url.URL{}, errors.New("invalid private database path component")
		}
	}
	// SQLite's Windows VFS removes the URI slash before a drive or
	// verbatim prefix. A verbatim path must retain native separators,
	// including the literal backslashes around the escaped question mark.
	if !extended {
		path = strings.ReplaceAll(path, `\`, "/")
	}
	return url.URL{Scheme: "file", Path: "/" + path}, nil
}
