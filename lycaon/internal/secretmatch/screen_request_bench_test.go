package secretmatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
)

// The screen runs ahead of every model request over every message in it, and a
// session re-sends most of its context each turn. These measure both shapes.

// transcriptMessage is one screened field: the caller's label and the body.
type transcriptMessage struct {
	label string
	text  string
}

// syntheticTranscript builds a coordinator-shaped context — source, JSON tool
// results, prose — with no credential in it. The no-hit path is the one almost
// every request pays in full.
func syntheticTranscript(approxBytes int) []transcriptMessage {
	var out []transcriptMessage
	total := 0
	for i := 0; total < approxBytes; i++ {
		var body string
		switch i % 3 {
		case 0:
			body = goSourceBlock(i)
		case 1:
			body = jsonToolResult(i)
		default:
			body = proseBlock(i)
		}
		out = append(out, transcriptMessage{label: "", text: body})
		total += len(body)
	}
	return out
}

func goSourceBlock(seed int) string {
	var b strings.Builder
	for i := range 120 {
		fmt.Fprintf(&b, "%d\tfunc handler%d%d(ctx context.Context, req *Request) (*Response, error) {\n",
			i+1, seed, i)
		fmt.Fprintf(&b, "%d\t\tif err := req.Validate(); err != nil { return nil, fmt.Errorf(\"validate: %%w\", err) }\n", i+2)
	}
	return b.String()
}

func jsonToolResult(seed int) string {
	var b strings.Builder
	b.WriteString(`{"receipt":{"tool":"read","paths_touched":1},"results":[`)
	for i := range 90 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"path":"src/pkg%d/module_%d.go","size":%d,"type":"file"}`, seed, i, 1200+i)
	}
	b.WriteString(`]}`)
	return b.String()
}

func proseBlock(seed int) string {
	var b strings.Builder
	for i := range 60 {
		b.WriteString("The coordinator surveys the workspace and reports what it observed in run ")
		b.WriteString(strconv.Itoa(seed*100 + i))
		b.WriteString(", citing paths and line numbers rather than recollection.\n")
	}
	return b.String()
}

// realisticTranscript adds the credential vocabulary real sessions carry —
// configuration listings, authentication prose and logs — to the synthetic
// kinds. Every value is a placeholder, so keyword gates pass but no rule matches.
func realisticTranscript(approxBytes int) []transcriptMessage {
	var out []transcriptMessage
	total := 0
	for i := 0; total < approxBytes; i++ {
		var body string
		switch i % 6 {
		case 0:
			body = goSourceBlock(i)
		case 1:
			body = configListing(i)
		case 2:
			body = jsonToolResult(i)
		case 3:
			body = authProseBlock(i)
		case 4:
			body = proseBlock(i)
		default:
			body = requestLogBlock(i)
		}
		out = append(out, transcriptMessage{label: "", text: body})
		total += len(body)
	}
	return out
}

func configListing(seed int) string {
	var b strings.Builder
	for i := range 12 {
		svc := fmt.Sprintf("svc%d_%d", seed, i)
		fmt.Fprintf(&b, "# services/%s/.env.example\n", svc)
		b.WriteString("API_KEY=<redacted>\nAUTH_TOKEN=${VAULT_TOKEN}\nDATABASE_PASSWORD=changeme\n")
		b.WriteString("AWS_ACCESS_KEY_ID=${AWS_ACCESS_KEY_ID}\nAWS_SECRET_ACCESS_KEY=<redacted>\n\n")
		fmt.Fprintf(&b, "# services/%s/config.yaml\n%s:\n  auth:\n", svc, svc)
		b.WriteString("    client_id: ${OAUTH_CLIENT_ID}\n    client_secret: <redacted>\n")
		b.WriteString("    token_url: https://auth.example.com/oauth/token\n  database:\n    password: changeme\n")
		b.WriteString("  storage:\n    access_key_id: ${STORAGE_ACCESS_KEY_ID}\n    secret_access_key: <redacted>\n\n")
		fmt.Fprintf(&b, `{"service":%q,"api_key":"<redacted>","auth_token":"${AUTH_TOKEN}","client_secret":"changeme","password":"<redacted>"}`+"\n\n", svc)
	}
	return b.String()
}

func authProseBlock(seed int) string {
	var b strings.Builder
	for i := range 24 {
		run := strconv.Itoa(seed*100 + i)
		b.WriteString("Rotate the access key for deployment " + run + " before the token expires; the old secret stays in the vault until every client has refreshed.\n")
		b.WriteString("Requests use bearer authentication: the OAuth client exchanges its client secret for an access token, and the API rejects an expired token with 401.\n")
		b.WriteString("Never paste the password or API key into chat; reference the vault secret by name instead.\n")
	}
	return b.String()
}

func requestLogBlock(seed int) string {
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "2026-12-08T10:%02d:%02dZ INFO request id=req-%d-%d method=GET path=/v1/sessions/%d status=200 duration_ms=%d\n",
			(seed+i)%60, i%60, seed, i, seed*10+i, 12+i%40)
		b.WriteString("> GET /v1/sessions HTTP/1.1\n> Host: api.example.com\n> Authorization: Bearer <token>\n< HTTP/1.1 200 OK\n")
		b.WriteString("$ paintedwolf deploy --api-key \"$API_KEY\" --region us-east-1\n")
		b.WriteString("$ curl -H \"Authorization: Bearer $AUTH_TOKEN\" https://api.example.com/v1/items\n")
	}
	return b.String()
}

// transcriptGenerators are the benchmark corpora: synthetic content never
// passes a keyword gate, realistic content passes many.
var transcriptGenerators = []struct {
	name  string
	build func(approxBytes int) []transcriptMessage
}{
	{"synthetic", syntheticTranscript},
	{"realistic", realisticTranscript},
}

// joinedTranscript is the transcript as one stream, as a command would emit it.
func joinedTranscript(msgs []transcriptMessage) string {
	texts := make([]string, len(msgs))
	for i, msg := range msgs {
		texts[i] = msg.text
	}
	return strings.Join(texts, "\n")
}

// screenStream runs the production stream screen at production bounds; a local
// caller needs no aggregate admission, emit check or span observer.
func screenStream(ctx context.Context, m *Matcher, text string, dst io.Writer) (StreamResult, error) {
	bounds := StreamBounds{InputBytes: int64(len(text)), OutputBytes: int64(len(text)), MemoryBytes: StreamMemoryBytes, DetectorWork: StreamDetectorWork}
	return m.ScreenBytes(ctx, strings.NewReader(text), dst, "", StreamPolicy{}, bounds, nil, nil, nil)
}

// requireRuleFree fails when any catalog rule matches a transcript on the
// request-context or stream path, so a catalog update that starts matching its
// placeholder values cannot skew the timings.
func requireRuleFree(tb testing.TB, m *Matcher, name string, msgs []transcriptMessage) {
	tb.Helper()
	for i, msg := range msgs {
		if hits := m.ScreenLabeledContext(tb.Context(), msg.label, msg.text); len(hits) > 0 {
			tb.Fatalf("%s message %d matches rule %s at runes %d-%d", name, i, hits[0].RuleID, hits[0].Start, hits[0].End)
		}
	}
	text := joinedTranscript(msgs)
	var out strings.Builder
	result, err := screenStream(tb.Context(), m, text, &out)
	if err != nil {
		testutil.FailErr(tb, name+" stream screen", err)
	}
	if result.Redacted || out.String() != text {
		tb.Fatalf("%s stream screen rewrote the transcript", name)
	}
}

// Acceptance P4: the benchmark transcripts screen completely at production bounds.
func TestBenchmarkTranscriptsScreenWithinProductionBounds(t *testing.T) {
	m, err := BuildMatcher(Bundled())
	testutil.FailErr(t, "BuildMatcher", err)
	for _, gen := range transcriptGenerators {
		text := joinedTranscript(gen.build(180 << 10))
		_, err := screenStream(t.Context(), m, text, io.Discard)
		var limit *StreamLimitError
		if errors.As(err, &limit) {
			t.Fatalf("%s transcript exceeds production bounds: %v", gen.name, limit)
		}
		testutil.FailErr(t, gen.name+" stream screen", err)
	}
}

// Every benchmark transcript is free of catalog matches.
func TestBenchmarkTranscriptsAreRuleFree(t *testing.T) {
	m, err := BuildMatcher(Bundled())
	testutil.FailErr(t, "BuildMatcher", err)
	for _, gen := range transcriptGenerators {
		requireRuleFree(t, m, gen.name, gen.build(180<<10))
	}
}

// unkeyedRegexRules lists the regex rules no keyword gates.
func unkeyedRegexRules(cfg gconfig.Config) []string {
	var ids []string
	for id, rule := range cfg.Rules {
		if rule.Regex != nil && len(rule.Keywords) == 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func screenTranscript(b *testing.B, m *Matcher, msgs []transcriptMessage) {
	b.Helper()
	ctx := context.Background()
	for _, msg := range msgs {
		_ = m.ScreenLabeledContext(ctx, msg.label, msg.text)
	}
}

func benchMatcher(b *testing.B) *Matcher {
	b.Helper()
	m, err := BuildMatcher(Bundled())
	if err != nil {
		testutil.FailErr(b, "BuildMatcher failed", err)
	}
	return m
}

// BenchmarkScreenRequestContextCold resets the byte-budgeted cache without rebuilding the detector.
func BenchmarkScreenRequestContextCold(b *testing.B) {
	check := benchMatcher(b)
	unkeyed := unkeyedRegexRules(check.detector.Config)
	for _, gen := range transcriptGenerators {
		for _, size := range []int{64 << 10, 180 << 10, 450 << 10} {
			name := gen.name + "-" + strconv.Itoa(size>>10) + "KB"
			msgs := gen.build(size)
			requireRuleFree(b, check, name, msgs)
			b.Run(name, func(b *testing.B) {
				m := benchMatcher(b)
				b.SetBytes(int64(size))
				b.ResetTimer()
				for range b.N {
					b.StopTimer()
					m.screenCache = newScreenCache(screenCacheBudgetBytes)
					b.StartTimer()
					screenTranscript(b, m, msgs)
				}
				// Unkeyed rules run on every message whatever it contains.
				b.ReportMetric(float64(len(unkeyed)), "unkeyed-regex-rules")
				b.Logf("regex rules without keywords: %s", strings.Join(unkeyed, ", "))
			})
		}
	}
}

// BenchmarkScreenBoundedCold measures production stream screening, which has no
// cache, at production bounds.
func BenchmarkScreenBoundedCold(b *testing.B) {
	const size = 180 << 10
	m := benchMatcher(b)
	for _, gen := range transcriptGenerators {
		name := gen.name + "-" + strconv.Itoa(size>>10) + "KB"
		msgs := gen.build(size)
		requireRuleFree(b, m, name, msgs)
		text := joinedTranscript(msgs)
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ResetTimer()
			for range b.N {
				if _, err := screenStream(b.Context(), m, text, io.Discard); err != nil {
					testutil.FailErr(b, name+" stream screen", err)
				}
			}
		})
	}
}

// BenchmarkScreenRequestContextWarm measures repeated screening with a populated cache.
func BenchmarkScreenRequestContextWarm(b *testing.B) {
	for _, size := range []int{64 << 10, 180 << 10, 450 << 10} {
		b.Run(strconv.Itoa(size>>10)+"KB", func(b *testing.B) {
			msgs := syntheticTranscript(size)
			m := benchMatcher(b)
			screenTranscript(b, m, msgs)
			b.SetBytes(int64(size))
			b.ResetTimer()
			for range b.N {
				screenTranscript(b, m, msgs)
			}
		})
	}
}

// BenchmarkScreenGrowingSession re-screens a transcript that grows by one
// message per turn. Reported time is the whole session, not one turn.
// Interleaved5000 inserts 5,000 unrelated bodies into the cache between
// requests to measure eviction-driven rescanning.
func BenchmarkScreenGrowingSession(b *testing.B) {
	const turns = 24
	const interleavedBodies = 5000
	msgs := syntheticTranscript(180 << 10)

	b.Run("Steady", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			m := benchMatcher(b)
			b.StartTimer()
			for turn := 1; turn <= turns && turn <= len(msgs); turn++ {
				screenTranscript(b, m, msgs[:turn])
			}
		}
	})

	b.Run("Interleaved5000", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			m := benchMatcher(b)
			b.StartTimer()
			seq := 0
			for turn := 1; turn <= turns && turn <= len(msgs); turn++ {
				screenTranscript(b, m, msgs[:turn])
				b.StopTimer()
				for range interleavedBodies {
					seq++
					m.screenCache.put(screenCacheKeyFor("unrelated-"+strconv.Itoa(seq)), nil)
				}
				b.StartTimer()
			}
		}
	})
}
