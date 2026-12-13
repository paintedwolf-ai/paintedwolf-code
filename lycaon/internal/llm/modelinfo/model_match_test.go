package modelinfo

import (
	"slices"
	"strings"
	"testing"
)

func TestParseAndStripModelIDNamespace(t *testing.T) {
	for _, raw := range []string{"", "none", "fireworks_account", "cloudflare_scoped", "vendor_slash", "bedrock_profile"} {
		if _, ok := ParseModelIDNamespace(raw); !ok {
			t.Fatalf("ParseModelIDNamespace(%q) failed", raw)
		}
	}
	if _, ok := ParseModelIDNamespace("bogus"); ok {
		t.Fatal("ParseModelIDNamespace accepted unknown namespace")
	}

	cases := []struct {
		ns    ModelIDNamespace
		input string
		want  []string
	}{
		{ModelIDNamespaceNone, "gpt-5.6-sol", nil},
		{ModelIDNamespaceFireworksAccount, "accounts/fireworks/models/kimi-k2p6", []string{"kimi-k2p6"}},
		{ModelIDNamespaceFireworksAccount, "accounts/fireworks/routers/glm-flash-latest", []string{"glm-flash-latest"}},
		{ModelIDNamespaceFireworksAccount, "accounts/bad/extra/models/kimi-k2p6", nil},
		{ModelIDNamespaceFireworksAccount, "kimi-k2p6", nil},
		{ModelIDNamespaceCloudflareScoped, "@cf/openai/gpt-oss-120b", []string{"gpt-oss-120b"}},
		{ModelIDNamespaceCloudflareScoped, "@hf/thebloke/llama-2-7b", []string{"llama-2-7b"}},
		{ModelIDNamespaceCloudflareScoped, "@cf/missing-model", nil},
		{ModelIDNamespaceCloudflareScoped, "gpt-oss-120b", nil},
		{ModelIDNamespaceVendorSlash, "anthropic/claude-sonnet-4-6", []string{"claude-sonnet-4-6"}},
		{ModelIDNamespaceVendorSlash, "@cf/openai/gpt-oss-120b", nil},
		{ModelIDNamespaceVendorSlash, "accounts/fireworks/models/kimi-k2p6", nil},
		{ModelIDNamespaceVendorSlash, "claude-sonnet-4-6", nil},
		{ModelIDNamespaceBedrockProfile, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", []string{"anthropic.claude-sonnet-4-5-20250929-v1:0", "claude-sonnet-4-5-20250929-v1:0"}},
		{ModelIDNamespaceBedrockProfile, "anthropic.claude-3-5-sonnet-20241022-v2:0", []string{"claude-3-5-sonnet-20241022-v2:0"}},
		{ModelIDNamespaceBedrockProfile, "gpt-5.6-sol", nil},
		{ModelIDNamespaceBedrockProfile, "   ", nil},
	}
	for _, tc := range cases {
		got := StripModelIDNamespace(tc.ns, tc.input)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("StripModelIDNamespace(%q, %q) = %v, want %v", tc.ns, tc.input, got, tc.want)
		}
	}

	prev := ActiveModelIDNamespaces()
	SetModelIDNamespaces([]ModelIDNamespace{ModelIDNamespaceNone, ModelIDNamespaceVendorSlash, ModelIDNamespaceVendorSlash})
	t.Cleanup(func() { SetModelIDNamespaces(prev) })
	if got := ActiveModelIDNamespaces(); !slices.Equal(got, []ModelIDNamespace{ModelIDNamespaceVendorSlash}) {
		t.Fatalf("ActiveModelIDNamespaces = %v, want [vendor_slash]", got)
	}
	SetModelIDNamespaces(nil)
	if got := ActiveModelIDNamespaces(); !slices.Equal(got, DeclaredModelIDNamespaces) {
		t.Fatalf("ActiveModelIDNamespaces after reset = %v, want %v", got, DeclaredModelIDNamespaces)
	}
}

func TestValidateModelRuleSetRefusesLegacyMatchAndDuplicates(t *testing.T) {
	cases := []struct {
		name  string
		specs []ModelIDRuleSpec
		want  string
	}{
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

	// Reference oracle: exact ID wins, else longest matching prefix, else none.
	oracle := func(probe string) (int, string, bool) {
		for _, cand := range NamespaceLookupCandidates(probe) {
			for _, r := range doc.Windows {
				for _, m := range r.Models {
					if cand == strings.ToLower(strings.TrimSpace(m)) {
						return r.ContextWindow, r.TextEncoding, true
					}
				}
			}
			bestLen := 0
			var best ModelContextWindowRule
			for _, r := range doc.Windows {
				for _, p := range r.Prefixes {
					p = strings.ToLower(strings.TrimSpace(p))
					if strings.HasPrefix(cand, p) && len(p) > bestLen {
						bestLen = len(p)
						best = r
					}
				}
			}
			if bestLen > 0 {
				return best.ContextWindow, best.TextEncoding, true
			}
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
