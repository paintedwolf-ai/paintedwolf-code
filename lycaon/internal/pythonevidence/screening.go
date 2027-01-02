package pythonevidence

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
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
	// ScreenableEnd returns where a text that was cut off at its end has to stop, so
	// that no piece of a secret is left: at end or before it.
	ScreenableEnd(text string, end int) int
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

// ScreenText screens text through secretmatch: URL credentials, then the secret-pattern catalog.
func (h *HostSecretScreener) ScreenText(text string) (string, int) {
	if text == "" || h == nil || h.matcher == nil {
		return text, 0
	}
	out, total := secretmatch.RedactURLCredentials(text)
	out, replacements := h.matcher.ProjectLabeledWhere(h.ctx, "", out, nil)
	return out, total + len(replacements)
}

// ScreenableEnd implements SecretScreener. Text it cannot read is withheld.
func (h *HostSecretScreener) ScreenableEnd(text string, end int) int {
	if text == "" || h == nil || h.matcher == nil {
		return end
	}
	out, err := h.matcher.ScreenableEnd(h.ctx, text, end)
	if err != nil {
		return 0
	}
	return out
}

// ScreenToOutput screens text and wraps it in Painted Wolf's typed
// tooloutput.ScreenedOutput seam.
func ScreenToOutput(s SecretScreener, text string) (tooloutput.ScreenedOutput, int) {
	screened, n := effectiveScreener(s).ScreenText(text)
	return tooloutput.Screened(screened), n
}

// TestSecretScreener screens standalone fixtures exactly as production does, with the bundled
// secretmatch catalog in place of the active host matcher.
type TestSecretScreener struct{}

var fixtureSecretMatcher = sync.OnceValues(secretmatch.BuildMatcher)

// ScreenText redacts secrets in text and returns the screened text alongside
// the number of redactions applied.
func (TestSecretScreener) ScreenText(text string) (string, int) {
	if text == "" {
		return "", 0
	}
	matcher, err := fixtureSecretMatcher()
	if err != nil {
		return redactedMarker, 1
	}
	return (&HostSecretScreener{matcher: matcher, ctx: context.Background()}).ScreenText(text)
}

// ScreenableEnd implements SecretScreener with the bundled catalog.
func (TestSecretScreener) ScreenableEnd(text string, end int) int {
	matcher, err := fixtureSecretMatcher()
	if err != nil {
		return 0
	}
	return (&HostSecretScreener{matcher: matcher, ctx: context.Background()}).ScreenableEnd(text, end)
}

func effectiveScreener(s SecretScreener) SecretScreener {
	if s == nil {
		return TestSecretScreener{}
	}
	return s
}

// ScreenText screens text using s (or TestSecretScreener if s is nil).
func ScreenText(s SecretScreener, text string) (string, int) {
	if text == "" {
		return "", 0
	}
	return effectiveScreener(s).ScreenText(text)
}

// ScreenURL retains the recipient and escaped path. The count includes one
// change for URL projection plus replacements made by the secret screener.
func ScreenURL(s SecretScreener, raw string) (string, int) {
	if raw == "" {
		return "", 0
	}
	safe := outboundhttp.RecordURL(raw)
	if safe == "" {
		return redactedMarker, 1
	}
	n := 0
	out := secretcap.ReferenceURL(safe, func(field string) string {
		screened, count := ScreenText(s, field)
		n += count
		return screened
	})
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
	if rec.Method != "" {
		rec.Method = outboundhttp.RecordMethod(rec.Method)
	}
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
	sameTarget := rec.Target == rec.AuthoritativeTarget
	rec.Target, n = screenAdmissionTarget(s, rec.Family, rec.Target)
	total += n
	if sameTarget {
		rec.AuthoritativeTarget = rec.Target
	} else {
		rec.AuthoritativeTarget, n = screenAdmissionTarget(s, rec.Family, rec.AuthoritativeTarget)
	}
	total += n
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

func screenAdmissionTarget(s SecretScreener, family pythonruntime.EffectFamily, target pythonruntime.CanonicalTarget) (pythonruntime.CanonicalTarget, int) {
	var count int
	if family == pythonruntime.EffectHTTP {
		target.RelPath, count = ScreenURL(s, target.RelPath)
	} else {
		target.RelPath, count = ScreenText(s, target.RelPath)
	}
	for _, field := range []*string{&target.RootID, &target.Branch, &target.DocumentID, &target.EntryID} {
		screened, n := ScreenText(s, *field)
		*field = screened
		count += n
	}
	return target, count
}
