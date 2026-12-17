package modelinfo

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

func TestParseAndStripModelIDNamespace(t *testing.T) {
	for _, raw := range []string{"", "none", "fireworks_account", "cloudflare_scoped", "vendor_slash", "bedrock_profile"} {
		if _, ok := providerkind.ParseModelIDNamespace(raw); !ok {
			t.Fatalf("providerkind.ParseModelIDNamespace(%q) failed", raw)
		}
	}
	if _, ok := providerkind.ParseModelIDNamespace("bogus"); ok {
		t.Fatal("providerkind.ParseModelIDNamespace accepted unknown namespace")
	}

	cases := []struct {
		ns    providerkind.ModelIDNamespace
		input string
		want  []string
	}{
		{providerkind.ModelIDNamespaceNone, "gpt-5.6-sol", nil},
		{providerkind.ModelIDNamespaceFireworksAccount, "accounts/fireworks/models/kimi-k2p6", []string{"kimi-k2p6"}},
		{providerkind.ModelIDNamespaceFireworksAccount, "accounts/fireworks/routers/glm-flash-latest", []string{"glm-flash-latest"}},
		{providerkind.ModelIDNamespaceFireworksAccount, "accounts/bad/extra/models/kimi-k2p6", nil},
		{providerkind.ModelIDNamespaceFireworksAccount, "kimi-k2p6", nil},
		{providerkind.ModelIDNamespaceCloudflareScoped, "@cf/openai/gpt-oss-120b", []string{"gpt-oss-120b"}},
		{providerkind.ModelIDNamespaceCloudflareScoped, "@hf/thebloke/llama-2-7b", []string{"llama-2-7b"}},
		{providerkind.ModelIDNamespaceCloudflareScoped, "@cf/missing-model", nil},
		{providerkind.ModelIDNamespaceCloudflareScoped, "gpt-oss-120b", nil},
		{providerkind.ModelIDNamespaceVendorSlash, "anthropic/claude-sonnet-4-6", []string{"claude-sonnet-4-6"}},
		{providerkind.ModelIDNamespaceVendorSlash, "@cf/openai/gpt-oss-120b", nil},
		{providerkind.ModelIDNamespaceVendorSlash, "accounts/fireworks/models/kimi-k2p6", nil},
		{providerkind.ModelIDNamespaceVendorSlash, "claude-sonnet-4-6", nil},
		{providerkind.ModelIDNamespaceBedrockProfile, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", []string{"anthropic.claude-sonnet-4-5-20250929-v1:0", "claude-sonnet-4-5-20250929-v1:0"}},
		{providerkind.ModelIDNamespaceBedrockProfile, "anthropic.claude-3-5-sonnet-20241022-v2:0", []string{"claude-3-5-sonnet-20241022-v2:0"}},
		{providerkind.ModelIDNamespaceBedrockProfile, "gpt-5.6-sol", nil},
		{providerkind.ModelIDNamespaceBedrockProfile, "   ", nil},
	}
	for _, tc := range cases {
		got := tc.ns.StripModelID(tc.input)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("(%q).StripModelID(%q) = %v, want %v", tc.ns, tc.input, got, tc.want)
		}
	}

	prev := ActiveModelIDNamespaces()
	StoreCatalogSnapshot(NewCatalogSnapshot([]providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceNone, providerkind.ModelIDNamespaceVendorSlash, providerkind.ModelIDNamespaceVendorSlash}, nil, nil))
	t.Cleanup(func() { StoreCatalogSnapshot(NewCatalogSnapshot(prev, nil, nil)) })
	gotActive := ActiveModelIDNamespaces()
	if !slices.Equal(gotActive, []providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceVendorSlash}) {
		t.Fatalf("ActiveModelIDNamespaces = %v, want [vendor_slash]", gotActive)
	}
	gotActive[0] = providerkind.ModelIDNamespaceBedrockProfile
	if after := ActiveModelIDNamespaces(); !slices.Equal(after, []providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceVendorSlash}) {
		t.Fatalf("ActiveModelIDNamespaces mutated backing slice = %v", after)
	}
	StoreCatalogSnapshot(NewCatalogSnapshot(nil, nil, nil))
	wantDeclared := DeclaredModelIDNamespaces()
	if got := ActiveModelIDNamespaces(); !slices.Equal(got, wantDeclared) {
		t.Fatalf("ActiveModelIDNamespaces after reset = %v, want %v", got, wantDeclared)
	}
	wantDeclared[0] = providerkind.ModelIDNamespaceNone
	if got := DeclaredModelIDNamespaces(); got[0] != providerkind.ModelIDNamespaceFireworksAccount {
		t.Fatalf("DeclaredModelIDNamespaces mutated backing slice = %v", got)
	}
}

func TestValidateModelRuleSetRefusesLegacyMatchAndDuplicates(t *testing.T) {
	cases := []struct {
		name  string
		specs []ModelIDRuleSpec
		want  string
	}{
		{name: "whole ID overlaps model", specs: []ModelIDRuleSpec{{Exact: []string{" Raw "}}, {Models: []string{"raw"}}}, want: "duplicate model id"},
		{name: "duplicate whole IDs", specs: []ModelIDRuleSpec{{Exact: []string{" Raw ", "raw"}}}, want: "duplicate model id"},
		{name: "blank whole ID", specs: []ModelIDRuleSpec{{Exact: []string{" "}}}, want: "blank model id"},
		{
			name:  "legacy match refused",
			specs: []ModelIDRuleSpec{{LegacyMatch: []string{"claude"}}},
			want:  "match is not supported",
		},
		{
			name:  "empty rule refused",
			specs: []ModelIDRuleSpec{{}},
			want:  "models or prefixes is required",
		},
		{
			name:  "blank model refused",
			specs: []ModelIDRuleSpec{{Models: []string{"  "}}},
			want:  "blank model id",
		},
		{
			name:  "blank prefix refused",
			specs: []ModelIDRuleSpec{{Prefixes: []string{"  "}}},
			want:  "blank prefix",
		},
		{
			name: "duplicate model refused",
			specs: []ModelIDRuleSpec{
				{Models: []string{"gpt-5"}},
				{Models: []string{"GPT-5"}},
			},
			want: "duplicate model id",
		},
		{
			name: "duplicate prefix refused",
			specs: []ModelIDRuleSpec{
				{Prefixes: []string{"claude-"}},
				{Prefixes: []string{"CLAUDE-"}},
			},
			want: "duplicate prefix",
		},
		{
			name: "duplicate prefix in shared scope refused",
			specs: []ModelIDRuleSpec{
				{Scopes: []string{"openai", "azure"}, Prefixes: []string{"gpt-5"}},
				{Scopes: []string{"azure"}, Prefixes: []string{"gpt-5"}},
			},
			want: "duplicate prefix",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateModelRuleSet("test_table", tc.specs)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateModelRuleSet() = %v, want substring %q", err, tc.want)
			}
		})
	}

	// Overlapping prefixes and identical keys in disjoint scopes are valid.
	valid := []ModelIDRuleSpec{
		{Scopes: []string{"openai"}, Models: []string{"gpt-5"}, Prefixes: []string{"gpt-5.6", "gpt-5"}},
		{Scopes: []string{"openrouter"}, Models: []string{"gpt-5"}, Prefixes: []string{"gpt-5"}},
	}
	if err := ValidateModelRuleSet("test_table", valid); err != nil {
		t.Fatalf("valid overlapping/disjoint rules rejected: %v", err)
	}
}

func TestDecodeModelContextWindowsValidation(t *testing.T) {
	if _, err := LoadModelContextWindows(); err != nil {
		t.Fatalf("bundled model-context-windows.yaml invalid: %v", err)
	}
	for name, body := range map[string]string{
		"legacy match":     "windows:\n  - match: [claude]\n    context_window: 200000\n",
		"duplicate model":  "windows:\n  - models: [o3]\n    context_window: 128000\n  - models: [O3]\n    context_window: 128000\n",
		"duplicate prefix": "windows:\n  - prefixes: [claude]\n    context_window: 200000\n  - prefixes: [CLAUDE]\n    context_window: 200000\n",
		"zero window":      "windows:\n  - models: [o3]\n    context_window: 0\n",
		"bad encoding":     "windows:\n  - models: [o3]\n    context_window: 128000\n    text_encoding: nonexistent\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeModelContextWindows([]byte(body)); err == nil {
				t.Fatalf("invalid model-context-windows accepted for %s", name)
			}
		})
	}
}

func TestModelContextWindowsCartesianResolution(t *testing.T) {
	doc, err := LoadModelContextWindows()
	if err != nil {
		t.Fatalf("load bundled context windows: %v", err)
	}
	reversed := doc
	reversed.Windows = slices.Clone(doc.Windows)
	slices.Reverse(reversed.Windows)

	// Reference oracle: exact ID across all eligible forms wins, else longest
	// matching prefix across all eligible forms, else none.
	oracle := func(probe string) (int, string, bool) {
		cands := NamespaceLookupCandidatesAny(probe)
		for _, cand := range cands {
			for _, r := range doc.Windows {
				for _, m := range r.Models {
					if cand == strings.ToLower(strings.TrimSpace(m)) {
						return r.ContextWindow, r.TextEncoding, true
					}
				}
			}
		}
		bestLen := 0
		var best ModelContextWindowRule
		for _, cand := range cands {
			for _, r := range doc.Windows {
				for _, p := range r.Prefixes {
					p = strings.ToLower(strings.TrimSpace(p))
					if strings.HasPrefix(cand, p) && len(p) > bestLen {
						bestLen = len(p)
						best = r
					}
				}
			}
		}
		if bestLen > 0 {
			return best.ContextWindow, best.TextEncoding, true
		}
		return 0, "", false
	}

	var tokens []string
	for _, r := range doc.Windows {
		tokens = append(tokens, r.Models...)
		tokens = append(tokens, r.Prefixes...)
	}
	for _, tok := range tokens {
		probes := []string{
			tok,
			tok + "-probe-suffix",
			tok[:max(1, len(tok)-1)],
			"unrelated-" + tok,
			"accounts/fireworks/models/" + tok,
			"@cf/vendor/" + tok,
			"vendor/" + tok,
			"us.anthropic." + tok,
		}
		for _, probe := range probes {
			wantWin, wantEnc, wantOK := oracle(probe)
			gotWin, gotOK := doc.Lookup(probe)
			gotEnc := doc.TextEncoding(probe)
			if gotOK != wantOK || gotWin != wantWin || gotEnc != wantEnc {
				t.Fatalf("probe %q: got (%d, %q, %v), want (%d, %q, %v)", probe, gotWin, gotEnc, gotOK, wantWin, wantEnc, wantOK)
			}
			revWin, revOK := reversed.Lookup(probe)
			if revOK != gotOK || revWin != gotWin {
				t.Fatalf("probe %q order-dependent: normal (%d,%v) vs reversed (%d,%v)", probe, gotWin, gotOK, revWin, revOK)
			}
		}
	}
	if _, ok := doc.Lookup("unrelated-claude-wrapper"); ok {
		t.Fatal("substring probe matched context window")
	}
}

func TestMatchModelRulePrecedencePermutationsAndCollisions(t *testing.T) {
	type rule struct {
		name     string
		exact    []string
		models   []string
		prefixes []string
	}
	spec := func(r rule) (ModelIDRuleSpec, bool) {
		return ModelIDRuleSpec{Exact: r.exact, Models: r.models, Prefixes: r.prefixes}, true
	}
	allPerms := func(in []rule) [][]rule {
		var out [][]rule
		var gen func(int, []rule)
		gen = func(k int, cur []rule) {
			if k == 1 {
				out = append(out, slices.Clone(cur))
				return
			}
			gen(k-1, cur)
			for i := 0; i < k-1; i++ {
				if k%2 == 0 {
					cur[i], cur[k-1] = cur[k-1], cur[i]
				} else {
					cur[0], cur[k-1] = cur[k-1], cur[0]
				}
				gen(k-1, cur)
			}
		}
		gen(len(in), slices.Clone(in))
		return out
	}

	cases := []struct {
		name  string
		ns    providerkind.ModelIDNamespace
		probe string
		rules []rule
		want  string
	}{
		{
			name: "whole ID wins over namespace aliases and prefixes",
			ns:   providerkind.ModelIDNamespaceVendorSlash, probe: " Vendor/Model-X ",
			rules: []rule{{name: "raw", exact: []string{" vendor/model-x "}}, {name: "normalized", models: []string{"model-x"}}, {name: "prefix", prefixes: []string{"vendor/model-"}}},
			want:  "raw",
		},
		{
			name: "whole ID never follows namespace stripping",
			ns:   providerkind.ModelIDNamespaceVendorSlash, probe: "vendor/model-x",
			rules: []rule{{name: "raw", exact: []string{"model-x"}}, {name: "prefix", prefixes: []string{"model-"}}},
			want:  "prefix",
		},
		{
			name:  "stripped exact beats raw prefix",
			ns:    providerkind.ModelIDNamespaceVendorSlash,
			probe: "vendor/model-x",
			rules: []rule{
				{name: "raw-prefix", prefixes: []string{"vendor/"}},
				{name: "stripped-exact", models: []string{"model-x"}},
				{name: "stripped-prefix", prefixes: []string{"model-"}},
			},
			want: "stripped-exact",
		},
		{
			name:  "full exact beats stripped exact and prefixes",
			ns:    providerkind.ModelIDNamespaceVendorSlash,
			probe: "vendor/model-x",
			rules: []rule{
				{name: "raw-prefix", prefixes: []string{"vendor/"}},
				{name: "stripped-exact", models: []string{"model-x"}},
				{name: "full-exact", models: []string{"vendor/model-x"}},
			},
			want: "full-exact",
		},
		{
			name:  "equal-length cross-form prefix prefers less-stripped form deterministically",
			ns:    providerkind.ModelIDNamespaceVendorSlash,
			probe: "ab/cde",
			rules: []rule{
				{name: "raw-prefix-3", prefixes: []string{"ab/"}},
				{name: "stripped-prefix-3", prefixes: []string{"cde"}},
			},
			want: "raw-prefix-3",
		},
		{
			name:  "strictly longer stripped prefix beats shorter raw prefix",
			ns:    providerkind.ModelIDNamespaceVendorSlash,
			probe: "ab/cdef-1",
			rules: []rule{
				{name: "raw-prefix-3", prefixes: []string{"ab/"}},
				{name: "stripped-prefix-4", prefixes: []string{"cdef"}},
			},
			want: "stripped-prefix-4",
		},
		{
			name:  "none namespace never strips foreign vendor slash",
			ns:    providerkind.ModelIDNamespaceNone,
			probe: "vendor/model-x",
			rules: []rule{
				{name: "bare-exact", models: []string{"model-x"}},
				{name: "bare-prefix", prefixes: []string{"model-"}},
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for pIdx, perm := range allPerms(tc.rules) {
				got, ok := MatchModelRuleFor(tc.ns, tc.probe, perm, spec)
				if tc.want == "" {
					if ok {
						t.Fatalf("perm %d: matched %q, want no match", pIdx, got.name)
					}
					continue
				}
				if !ok || got.name != tc.want {
					t.Fatalf("perm %d: got (%q, %v), want %q", pIdx, got.name, ok, tc.want)
				}
			}
		})
	}

	// Local layer prepended before shipped layer wins on same exact ID or same prefix.
	layered := []rule{
		{name: "local-exact", models: []string{"model-x"}},
		{name: "local-prefix", prefixes: []string{"model-"}},
		{name: "shipped-exact", models: []string{"model-x"}},
		{name: "shipped-prefix", prefixes: []string{"model-"}},
	}
	if got, ok := MatchModelRuleFor(providerkind.ModelIDNamespaceVendorSlash, "vendor/model-x", layered, spec); !ok || got.name != "local-exact" {
		t.Fatalf("local exact override = (%q, %v), want local-exact", got.name, ok)
	}
	if got, ok := MatchModelRuleFor(providerkind.ModelIDNamespaceVendorSlash, "vendor/model-other", layered, spec); !ok || got.name != "local-prefix" {
		t.Fatalf("local prefix override = (%q, %v), want local-prefix", got.name, ok)
	}
}
