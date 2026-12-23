package secretmatch

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

func bundledUnits(tb testing.TB) []catalogUnit {
	tb.Helper()
	units, err := loadCatalogUnits()
	testutil.FailErr(tb, "load bundled catalog", err)
	return units
}

func fixtureUnits(tb testing.TB, name string, data []byte) []catalogUnit {
	tb.Helper()
	units, err := compileCatalog(fstest.MapFS{name: {Data: data}})
	testutil.FailErr(tb, "compile fixture catalog", err)
	return units
}

func fixtureMatcher(units []catalogUnit) (*Matcher, error) {
	m, _, _, err := buildMatcherTemplate(units)
	return m, err
}

func TestBundledCatalogProfiles(t *testing.T) {
	units := bundledUnits(t)
	vendor, err := bundledKingfisherCatalog()
	testutil.FailErr(t, "load bundled vendor catalog", err)
	if len(units) == 0 || len(vendor.rules) == 0 {
		t.Fatal("missing catalog rules")
	}
	outbound, err := buildConfig(outboundProfile, units)
	testutil.FailErr(t, "build outbound profile", err)
	profile, err := BuildScannerProfile()
	testutil.FailErr(t, "build scanner profile", err)
	scanner := profile.Config()
	check := func(id string, enabled bool) {
		t.Helper()
		if _, ok := scanner.Rules[id]; !ok {
			t.Errorf("at-rest profile missing %s", id)
		}
		if _, ok := outbound.Rules[id]; ok != enabled {
			t.Errorf("outbound rule %s active=%t, want %t", id, ok, enabled)
		}
	}
	entries, err := config.List(config.SecretPatternsDir)
	testutil.FailErr(t, "list catalog files", err)
	files := make(map[string]bool)
	for _, entry := range entries {
		if !entry.IsDir() && (strings.HasSuffix(entry.Name(), ".yaml") || strings.HasSuffix(entry.Name(), ".yml")) {
			files[config.SecretPatternsDir.Join(entry.Name()).String()] = true
		}
	}
	for i, unit := range units {
		if !files[unit.Path] {
			t.Errorf("unexpected rule source %s", unit.Path)
		}
		delete(files, unit.Path)
		if i > 0 && units[i-1].ID >= unit.ID {
			t.Fatalf("unordered rules %s and %s", units[i-1].ID, unit.ID)
		}
		check(unit.ID, unit.enabled())
	}
	for path := range files {
		t.Errorf("catalog failed to load %s", path)
	}
	for _, rule := range vendor.rules {
		_, excluded := vendor.outboundExclusions[rule.id]
		check(rule.id, !excluded)
	}
}

func TestOutboundExclusionExamplesDoNotMatch(t *testing.T) {
	matcher, err := BuildMatcher()
	testutil.FailErr(t, "build outbound matcher", err)

	values := map[string]string{
		"curl-auth-header":         `curl -H "Authorization: Bearer your-api-key" https://example.test/v1/search`,
		"sourcegraph-access-token": "sourcegraph documentation describes commits; sha=0123456789abcdef0123456789abcdef01234567",
		"kingfisher.braintree.1":   `BRAINTREE_TOKENIZATION_KEY="sandbox_f252zhq7_hh4cpc39zq4rgjcg"`,
		"kingfisher.datadog.4":     "DATADOG_RUM_TOKEN=pub0123456789abcdef0123456789abcdef",
		"kingfisher.firebase.2":    "FCM_DEVICE_TOKEN=AbCdEfGhIjKlMnOpQrStUv:APA91bZaYxWvUtSrQpOnMlKjIhGfEdCbA9876543210ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-AaBbCcDdEeFfGgHhIiJj",
		"kingfisher.gcp.1":         `{"auth_provider_x509_cert_url":"https://www.googleapis.com/oauth2/v1/certs","client_id":"218284793146200123456"}`,
		"kingfisher.gcp.3":         "gcp_secret = ANzaSy0c3475372a7b10f7740dbda47abfdca42",
		"kingfisher.mapbox.1":      "mapboxApiKey=pk.eyJ1Ijoia3Jpc3R3IiwiYSI6ImNqbGg1N242NTFlczczdnBcf99iMjgzZ2sifQ.lUneM-o3NucXN189EYyXxQ",
		"kingfisher.pubnub.1":      "pub-c-12345678-1234-1234-1234-123456789012",
		"kingfisher.pubnub.2":      "sub-c-12345678-abcd-1234-efgh-567890abcdef",
		"kingfisher.reactapp.2":    "REACT_APP_AUTH_PASSWORD=MyS3cretP@ss",
		"kingfisher.sentry.4":      "SENTRY_DSN=https://0123456789abcdef0123456789abcdef@sentry.io/12345",
	}
	for id, value := range values {
		if hits := matcher.Screen(value); len(hits) != 0 {
			t.Errorf("outbound-only exclusion %s still matched through another rule: %#v", id, hits)
		}
	}
}

func TestDisabledLocalRuleIsOutboundOnlyTuning(t *testing.T) {
	raw := []byte("id: local-token\ntitle: Local token\nregex: 'TOKEN_([A-Za-z0-9_]{8,})'\nsecret_group: 1\nseverity: critical\nenabled: false\n")
	units := fixtureUnits(t, "local-token.yaml", raw)
	m, err := fixtureMatcher(units)
	testutil.FailErr(t, "BuildMatcher disabled local rule", err)
	if hits := m.Screen("TOKEN_aB3dE5fG7hJ9"); len(hits) != 0 {
		t.Fatalf("disabled local rule matched outbound: %#v", hits)
	}
	profile, err := buildScannerProfile(units)
	testutil.FailErr(t, "BuildScannerProfile disabled local rule", err)
	if _, ok := profile.Config().Rules["local-token"]; !ok {
		t.Fatal("at-rest profile must retain a locally defined rule disabled only for outbound screening")
	}
}

func TestTuningSuppliesTitleAndSeverity(t *testing.T) {
	raw := []byte("id: aws-access-token\nupstream_id: aws-access-token\ntitle: Override\nseverity: high\n")
	units := fixtureUnits(t, "aws-access-token.yaml", raw)
	m, err := fixtureMatcher(units)
	testutil.FailErr(t, "BuildMatcher merge", err)
	hits := m.Screen(plantAWS)
	if len(hits) == 0 || hits[0].Title != "Override" || hits[0].Severity != "high" {
		t.Fatalf("screen override: %#v", hits)
	}
}

func TestBuildMatcherLocalStopwordAllowlist(t *testing.T) {
	raw := []byte("id: local-token\ntitle: Local token\nregex: 'TOKEN_([A-Za-z0-9_]{8,})'\nsecret_group: 1\nseverity: critical\nallowlist_stopwords: [EXAMPLE_VALUE]\n")
	units := fixtureUnits(t, "local-token.yaml", raw)
	m, err := fixtureMatcher(units)
	testutil.FailErr(t, "BuildMatcher local stopword allowlist", err)
	if hits := m.Screen("TOKEN_EXAMPLE_VALUE"); len(hits) != 0 {
		t.Fatalf("documented placeholder matched: %#v", hits)
	}
	if hits := m.Screen("TOKEN_aB3dE5fG7hJ9"); !hasRule(hits, "local-token") {
		t.Fatalf("realistic local token did not match: %#v", hits)
	}
}

func TestBuildMatcherUpstreamStopwordAllowlist(t *testing.T) {
	const awsCanary = "AKIAQYJK5TXV4NCANARY"
	baseline, err := fixtureMatcher(nil)
	testutil.FailErr(t, "BuildMatcher baseline", err)
	if !hasRule(baseline.Screen(awsCanary), "gitleaks:aws-access-token") {
		t.Fatal("upstream canary did not match before tuning")
	}

	raw := []byte("id: aws-access-token\nupstream_id: aws-access-token\nallowlist_stopwords: [CANARY]\n")
	units := fixtureUnits(t, "aws-access-token.yaml", raw)
	m, err := fixtureMatcher(units)
	testutil.FailErr(t, "BuildMatcher upstream allowlist", err)
	if hits := m.Screen(awsCanary); len(hits) != 0 {
		t.Fatalf("upstream placeholder matched: %#v", hits)
	}

	profile, err := buildScannerProfile(units)
	testutil.FailErr(t, "BuildScannerProfile upstream allowlist", err)
	rule := profile.Config().Rules["aws-access-token"]
	allowed := false
	for _, allowlist := range rule.Allowlists {
		if ok, _ := allowlist.ContainsStopWord(awsCanary); ok {
			allowed = true
			break
		}
	}
	if !allowed {
		t.Fatal("scanner profile did not inherit upstream placeholder allowlist")
	}
}

func TestBuildMatcherRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing-id.yaml",
			body: "upstream_id: aws-access-token\ntitle: X\nseverity: high\n",
			want: "missing id",
		},
		{
			name: "bad-sev.yaml",
			body: "id: bad-sev\ntitle: X\nregex: 'x'\nseverity: low\n",
			want: "severity",
		},
		{
			name: "both-kinds.yaml",
			body: "id: both-kinds\nupstream_id: aws-access-token\nregex: 'a'\nseverity: high\ntitle: X\n",
			want: "both upstream_id and regex",
		},
		{
			name: "aws-access-token.yaml",
			body: "id: aws-access-token\ntitle: Replacement\nregex: 'TOKEN_[A-Za-z0-9]+'\nseverity: high\n",
			want: "collides with an upstream rule",
		},
		{
			name: "id-mismatch.yaml",
			body: "id: other-id\nupstream_id: aws-access-token\ntitle: X\nseverity: high\n",
			want: "must match filename stem",
		},
		{
			name: "mismatched-upstream.yaml",
			body: "id: mismatched-upstream\nupstream_id: aws-access-token\n",
			want: "must match upstream_id",
		},
		{
			name: "bad-regex.yaml",
			body: "id: bad-regex\ntitle: X\nregex: '('\nseverity: high\n",
			want: "bad regex",
		},
		{
			name: "unknown-field.yaml",
			body: "id: unknown-field\nupstream_id: aws-access-token\nallowlist_stopword: [EXAMPLE]\n",
			want: "field allowlist_stopword not found",
		},
		{
			name: "multiple-documents.yaml",
			body: "id: multiple-documents\nupstream_id: aws-access-token\n---\nid: ignored\n",
			want: "multiple YAML documents are not supported",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			units, err := compileCatalog(fstest.MapFS{tc.name: {Data: []byte(tc.body)}})
			if err == nil {
				_, err = fixtureMatcher(units)
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Errorf("error should name file: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q should contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestInvalidCatalogReturnsNoPartialRules(t *testing.T) {
	rule := &fstest.MapFile{Data: []byte("id: alpha\nupstream_id: alpha\n")}
	for name, dir := range map[string]fstest.MapFS{
		"duplicate":  {"alpha.yml": rule, "alpha.yaml": rule},
		"malformed":  {"alpha.yml": rule, "beta.yml": {Data: []byte("invalid")}},
		"unreadable": {".": {Data: []byte("file")}},
	} {
		t.Run(name, func(t *testing.T) {
			if units, err := compileCatalog(dir); err == nil || units != nil {
				t.Fatalf("invalid catalog yielded %d units and error %v", len(units), err)
			}
		})
	}
}

func TestBuildMatcherBundledSharesDetectorWithIsolatedState(t *testing.T) {
	first, err := BuildMatcher()
	testutil.FailErr(t, "first BuildMatcher", err)
	second, err := BuildMatcher()
	testutil.FailErr(t, "second BuildMatcher", err)
	if first == second {
		t.Fatal("bundled BuildMatcher returned the same Matcher pointer")
	}
	if first.detector != second.detector {
		t.Fatal("bundled BuildMatcher compiled duplicate detectors")
	}
	if first.screenCache == second.screenCache {
		t.Fatal("bundled BuildMatcher shared mutable screenCache across instances")
	}
	if first.ocr == second.ocr {
		t.Fatal("bundled BuildMatcher shared mutable ocrState across instances")
	}
	first.SetScreenWindow(1024, 128)
	if second.screenWindowBytes() == 1024 {
		t.Fatal("mutating screen window on one bundled Matcher affected another")
	}
}

func TestBuildMatcherBundledConcurrentIsolationAndRaceSafety(t *testing.T) {
	alpha, err := BuildMatcher()
	testutil.FailErr(t, "build alpha matcher", err)
	beta, err := BuildMatcher()
	testutil.FailErr(t, "build beta matcher", err)

	fp, err := NewFingerprinter(bytes.Repeat([]byte{0x11}, 32))
	testutil.FailErr(t, "build fingerprinter", err)
	alpha.SetFingerprinter(fp)
	beta.SetFingerprinter(fp)

	const (
		alphaHarvested = "pw_harvested_alpha_secret_9876543210"
		betaHarvested  = "pw_harvested_beta_secret_0123456789"
	)
	ignoredAWS := fp.Fingerprint(plantAWS)
	alpha.SetIgnoredSource(func(context.Context) map[SecretFingerprint]bool {
		return map[SecretFingerprint]bool{ignoredAWS: true}
	})
	alpha.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{{Secret: alphaHarvested, Name: "ALPHA_KEY", RuleID: "harvest:alpha", Source: "env"}}
	})
	alpha.SetScreenWindow(1024, 128)

	beta.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{{Secret: betaHarvested, Name: "BETA_KEY", RuleID: "harvest:beta", Source: "env"}}
	})

	payload := "aws=" + plantAWS + " a=" + alphaHarvested + " b=" + betaHarvested + "\n"
	bounds := StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 36}
	policy := StreamPolicy{}

	var wg sync.WaitGroup
	errs := make(chan string, 16)
	run := func(name string, m *Matcher, wantAWS bool, wantRule, forbidRule, wantHarvest, forbidHarvest string) {
		defer wg.Done()
		for range 8 {
			matches := m.ScreenContext(t.Context(), payload)
			gotAWS := hasRule(matches, "gitleaks:aws-access-token")
			if gotAWS != wantAWS {
				errs <- name + " ScreenContext AWS mismatch"
				return
			}
			if !hasRule(matches, wantRule) || hasRule(matches, forbidRule) {
				errs <- name + " ScreenContext harvest isolation mismatch"
				return
			}

			var out bytes.Buffer
			_, streamErr := m.ScreenBytes(t.Context(), strings.NewReader(payload), &out, name, policy, bounds, nil, nil, nil)
			if streamErr != nil {
				errs <- name + " ScreenBytes error: " + streamErr.Error()
				return
			}
			rendered := out.String()
			if wantAWS && strings.Contains(rendered, plantAWS) {
				errs <- name + " ScreenBytes failed to redact AWS key"
				return
			}
			if !wantAWS && !strings.Contains(rendered, plantAWS) {
				errs <- name + " ScreenBytes redacted ignored AWS key"
				return
			}
			if strings.Contains(rendered, wantHarvest) || !strings.Contains(rendered, forbidHarvest) {
				errs <- name + " ScreenBytes harvest isolation mismatch"
				return
			}
		}
	}

	for range 4 {
		wg.Add(2)
		go run("alpha", alpha, false, "harvest:alpha", "harvest:beta", alphaHarvested, betaHarvested)
		go run("beta", beta, true, "harvest:beta", "harvest:alpha", betaHarvested, alphaHarvested)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

func TestParseGitleaksConfigDefaultAndErrors(t *testing.T) {
	cfg, err := gitleaksDefaultConfig()
	testutil.FailErr(t, "gitleaksDefaultConfig", err)
	if len(cfg.Rules) < 100 {
		t.Fatalf("default config rules = %d, want >= 100", len(cfg.Rules))
	}
	for _, id := range []string{"aws-access-token", "generic-api-key", "github-pat"} {
		if _, ok := cfg.Rules[id]; !ok {
			t.Errorf("default config missing expected rule %q", id)
		}
	}

	if _, err := parseGitleaksConfig("[[rules]\nbroken = ["); err == nil || !strings.Contains(err.Error(), "read gitleaks config") {
		t.Fatalf("malformed TOML err = %v, want read error", err)
	}
	if _, err := parseGitleaksConfig("rules = \"not-a-slice\"\n"); err == nil || !strings.Contains(err.Error(), "unmarshal gitleaks config") {
		t.Fatalf("bad unmarshal type err = %v, want unmarshal error", err)
	}
	deprecatedConflict := `
[[rules]]
id = "conflict"
regex = "foo"
[rules.allowlist]
description = "old"
[[rules.allowlists]]
description = "new"
`
	if _, err := parseGitleaksConfig(deprecatedConflict); err == nil || !strings.Contains(err.Error(), "translate gitleaks config") {
		t.Fatalf("translate conflict err = %v, want translate error", err)
	}
}
