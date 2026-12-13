package secretmatch

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// urlText finds URLs of any scheme written in free text (RFC 3986 scheme syntax).
var urlText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

type urlParameterFile struct {
	Version    int      `yaml:"version"`
	Parameters []string `yaml:"parameters"`
}

var bundledURLCredentialParameters = sync.OnceValues(func() (map[string]bool, error) {
	raw, err := config.Read(config.SecretURLParameters)
	if err != nil {
		return nil, fmt.Errorf("secretmatch: url parameter catalog: %w", err)
	}
	return parseURLCredentialParameters(raw)
})

func parseURLCredentialParameters(raw []byte) (map[string]bool, error) {
	var file urlParameterFile
	if err := config.DecodeYAML(raw, &file); err != nil {
		return nil, fmt.Errorf("secretmatch: url parameter catalog: %w", err)
	}
	if file.Version != 1 {
		return nil, fmt.Errorf("secretmatch: url parameter catalog version %d is not supported", file.Version)
	}
	if len(file.Parameters) == 0 {
		return nil, errors.New("secretmatch: url parameter catalog names no parameters")
	}
	names := make(map[string]bool, len(file.Parameters))
	for _, name := range file.Parameters {
		if name == "" || name != strings.ToLower(strings.TrimSpace(name)) {
			return nil, fmt.Errorf("secretmatch: url parameter %q must be lowercase with no surrounding space", name)
		}
		if names[name] {
			return nil, fmt.Errorf("secretmatch: url parameter %q is listed twice", name)
		}
		names[name] = true
	}
	return names, nil
}

// RedactURLCredentials removes the userinfo and the declared credential parameter values from
// every URL in text, and counts the redactions. An unreadable catalog redacts the
// whole text.
func RedactURLCredentials(text string) (string, int) {
	names, err := bundledURLCredentialParameters()
	if err != nil {
		return RedactedMarker, 1
	}
	total := 0
	out := urlText.ReplaceAllStringFunc(text, func(raw string) string {
		screened, n := redactURLCredentials(raw, names)
		total += n
		return screened
	})
	return out, total
}

func redactURLCredentials(raw string, names map[string]bool) (string, int) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw, 0
	}
	redactions := 0
	hadUser := u.User != nil
	if hadUser {
		redactions++
		u.User = nil
	}

	if u.RawQuery != "" {
		parts := strings.Split(u.RawQuery, "&")
		for i, part := range parts {
			k, v, hasEq := strings.Cut(part, "=")
			if !hasEq || v == "" || v == RedactedMarker {
				continue
			}
			// A name that does not decode cannot be matched, so it is treated as a credential.
			name, err := url.QueryUnescape(k)
			if err != nil || names[strings.ToLower(name)] {
				parts[i] = k + "=" + RedactedMarker
				redactions++
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}

	if redactions == 0 {
		return raw, 0
	}
	res := u.String()
	if hadUser {
		if idx := strings.Index(res, "://"); idx >= 0 {
			res = res[:idx+3] + RedactedMarker + "@" + res[idx+3:]
		}
	}
	return res, redactions
}
