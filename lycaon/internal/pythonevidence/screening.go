package pythonevidence

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// ErrMissingSecretScreener is returned by fail-closed production constructors
// when no active host secret screener (secretmatch.Matcher) is provided.
var ErrMissingSecretScreener = errors.New("production pythonevidence requires an active host secretmatch.Matcher")

const redactedMarker = secretmatch.RedactedMarker

// SecretScreener redacts credentials, tokens, and secrets from text before
// persistence to the execution ledger, retained artifacts, Den projections, or
// model feedback.
type SecretScreener interface {
	ScreenText(text string) (screened string, redactedCount int)
}

// HostSecretScreener adapts Painted Wolf's secretmatch.Matcher as the
// production secret screening engine, layered with URL credential scrubbing.
type HostSecretScreener struct {
	matcher *secretmatch.Matcher
	ctx     context.Context
}

// NewHostSecretScreener constructs a fail-closed production screener backed by
// an active secretmatch.Matcher. Returns ErrMissingSecretScreener if matcher is
// nil or inert.
func NewHostSecretScreener(matcher *secretmatch.Matcher) (*HostSecretScreener, error) {
	if matcher == nil || matcher.Inert() {
		return nil, ErrMissingSecretScreener
	}
	return &HostSecretScreener{matcher: matcher, ctx: context.Background()}, nil
}

// ForExecution pins the session's screening evidence when producing its receipts.
func (h *HostSecretScreener) ForExecution(ctx context.Context) *HostSecretScreener {
	return &HostSecretScreener{matcher: h.matcher, ctx: h.matcher.WithClassifications(ctx, h.matcher.ClassificationSnapshot(ctx))}
}

// ScreenText screens text through secretmatch.Matcher and URL credential rules.
func (h *HostSecretScreener) ScreenText(text string) (string, int) {
	if text == "" || h == nil || h.matcher == nil {
		return text, 0
	}
	total := 0
	out := reURLWithCreds.ReplaceAllStringFunc(text, func(raw string) string {
		screened, n := screenRawURL(raw)
		total += n
		return screened
	})
	matches := h.matcher.ScreenContext(h.ctx, out)
	if len(matches) > 0 {
		out = secretmatch.RedactMatches(out, matches)
		total += len(matches)
	}
	return out, total
}

// ScreenToOutput screens text and wraps it in Painted Wolf's typed
// tooloutput.ScreenedOutput seam.
func ScreenToOutput(s SecretScreener, text string) (tooloutput.ScreenedOutput, int) {
	screened, n := effectiveScreener(s).ScreenText(text)
	return tooloutput.Screened(screened), n
}

// TestSecretScreener uses the bundled catalog and structural credential rules
// for standalone fixtures. Production uses the active host matcher.
type TestSecretScreener struct{}

var (
	rePrivateKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reAuthHeader      = regexp.MustCompile(`(?i)\b(Bearer|Basic|Token)\s+([A-Za-z0-9._~+/=-]{8,})`)
	reURLWithCreds    = regexp.MustCompile(`https?://[^\s"'<>]+`)
	reKVSecret        = regexp.MustCompile(`(?i)\b(password|passwd|secret|api_key|apikey|access_token|auth_token|client_secret|aws_secret_access_key|token)\s*([=:])\s*([^\s&"',;]+)`)
)

var fixtureSecretMatcher = sync.OnceValues(func() (*secretmatch.Matcher, error) {
	return secretmatch.BuildMatcher(secretmatch.Bundled())
})

var secretQueryKeys = map[string]struct{}{
	"api_key":       {},
	"apikey":        {},
	"token":         {},
	"access_token":  {},
	"auth_token":    {},
	"secret":        {},
	"client_secret": {},
	"password":      {},
	"passwd":        {},
	"auth":          {},
	"key":           {},
	"sig":           {},
	"signature":     {},
}

// ScreenText redacts secrets in text and returns the screened text alongside
// the number of redactions applied.
func (TestSecretScreener) ScreenText(text string) (string, int) {
	if text == "" {
		return "", 0
	}
	total := 0
	out := text

	out = rePrivateKeyBlock.ReplaceAllStringFunc(out, func(_ string) string {
		total++
		return redactedMarker
	})

	out = reURLWithCreds.ReplaceAllStringFunc(out, func(raw string) string {
		screened, n := screenRawURL(raw)
		total += n
		return screened
	})

	out = reAuthHeader.ReplaceAllStringFunc(out, func(match string) string {
		parts := reAuthHeader.FindStringSubmatch(match)
		if len(parts) < 3 || parts[2] == redactedMarker {
			return match
		}
		total++
		return parts[1] + " " + redactedMarker
	})

	out = reKVSecret.ReplaceAllStringFunc(out, func(match string) string {
		parts := reKVSecret.FindStringSubmatch(match)
		if len(parts) < 4 || strings.Contains(parts[3], redactedMarker) {
			return match
		}
		total++
		return parts[1] + parts[2] + redactedMarker
	})

	matcher, err := fixtureSecretMatcher()
	if err != nil {
		return redactedMarker, 1
	}
	hits := matcher.ScreenContext(context.Background(), out)
	return secretmatch.RedactMatches(out, hits), total + len(hits)
}

func screenRawURL(raw string) (string, int) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw, 0
	}
	redactions := 0
	changed := false

	if u.User != nil {
		redactions++
		changed = true
		u.User = nil
	}

	if u.RawQuery != "" {
		parts := strings.Split(u.RawQuery, "&")
		for i, part := range parts {
			k, v, hasEq := strings.Cut(part, "=")
			if !hasEq || v == "" || v == redactedMarker {
				continue
			}
			if _, isSecret := secretQueryKeys[strings.ToLower(k)]; isSecret {
				parts[i] = k + "=" + redactedMarker
				redactions++
				changed = true
			}
		}
		if changed {
			u.RawQuery = strings.Join(parts, "&")
		}
	}

	if !changed {
		return raw, 0
	}
	res := u.String()
	if redactions > 0 && strings.Contains(raw, "@") && !strings.Contains(res, redactedMarker+"@") {
		if idx := strings.Index(res, "://"); idx >= 0 {
			res = res[:idx+3] + redactedMarker + "@" + res[idx+3:]
		}
	}
	return res, redactions
}

func effectiveScreener(s SecretScreener) SecretScreener {
	if s == nil {
		return TestSecretScreener{}
	}
	return s
}

// ScreenText screens text using s (or TestSecretScreener if s is nil).
func ScreenText(s SecretScreener, text string) (string, int) {
	return effectiveScreener(s).ScreenText(text)
}

// ScreenURL retains only the recipient and escaped path of a request.
func ScreenURL(s SecretScreener, raw string) (string, int) {
	if raw == "" {
		return "", 0
	}
	u, err := url.Parse(raw)
	if err != nil {
		return redactedMarker, 1
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	safe := u.String()
	out, n := ScreenText(s, safe)
	if safe != raw {
		n++
	}
	return out, n
}

// ScreenArgv returns a screened copy of argv and the total redaction count.
func ScreenArgv(s SecretScreener, argv []string) ([]string, int) {
	if len(argv) == 0 {
		return nil, 0
	}
	scr := effectiveScreener(s)
	out := make([]string, len(argv))
	total := 0
	for i, arg := range argv {
		redacted, n := scr.ScreenText(arg)
		out[i] = redacted
		total += n
	}
	return out, total
}

// ScreenHTTPRecord returns a screened copy of an HTTPRecord (URL, FinalURL,
// Redirects, and Error).
func ScreenHTTPRecord(s SecretScreener, rec pythonadmission.HTTPRecord) (pythonadmission.HTTPRecord, int) {
	total := 0
	var n int
	rec.URL, n = ScreenURL(s, rec.URL)
	total += n
	rec.FinalURL, n = ScreenURL(s, rec.FinalURL)
	total += n
	rec.Error, n = ScreenText(s, rec.Error)
	total += n
	if len(rec.Redirects) > 0 {
		hops := make([]pythonadmission.HTTPRedirectHop, len(rec.Redirects))
		for i, hop := range rec.Redirects {
			hop.FromURL, n = ScreenURL(s, hop.FromURL)
			total += n
			hop.ToURL, n = ScreenURL(s, hop.ToURL)
			total += n
			hop.Reason, n = ScreenText(s, hop.Reason)
			total += n
			hops[i] = hop
		}
		rec.Redirects = hops
	}
	return rec, total
}

// ScreenSubprocessRecord returns a screened copy of a SubprocessRecord.
func ScreenSubprocessRecord(s SecretScreener, rec pythonadmission.SubprocessRecord) (pythonadmission.SubprocessRecord, int) {
	total := 0
	var n int
	rec.Argv, n = ScreenArgv(s, rec.Argv)
	total += n
	rec.Reason, n = ScreenText(s, rec.Reason)
	total += n
	return rec, total
}

// ScreenAdmissionRecord returns a screened copy of an AdmissionRecord.
func ScreenAdmissionRecord(s SecretScreener, rec pythonadmission.AdmissionRecord) (pythonadmission.AdmissionRecord, int) {
	total := 0
	var n int
	rec.Reason, n = ScreenText(s, rec.Reason)
	total += n
	for _, target := range []*pythonruntime.CanonicalTarget{&rec.Target, &rec.AuthoritativeTarget} {
		if rec.Family == pythonruntime.EffectHTTP {
			target.RelPath, n = ScreenURL(s, target.RelPath)
			total += n
		}
		for _, field := range []*string{&target.RootID, &target.Branch, &target.RelPath, &target.DocumentID, &target.EntryID} {
			*field, n = ScreenText(s, *field)
			total += n
		}
	}
	if rec.DeclaredFrame != nil {
		copied := *rec.DeclaredFrame
		copied.File, n = ScreenText(s, copied.File)
		total += n
		copied.Function, n = ScreenText(s, copied.Function)
		total += n
		rec.DeclaredFrame = &copied
	}
	if rec.Outcome != nil {
		copied := *rec.Outcome
		copied.Error, n = ScreenText(s, copied.Error)
		total += n
		rec.Outcome = &copied
	}
	return rec, total
}
