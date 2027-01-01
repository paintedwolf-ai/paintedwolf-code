package secretmatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEncodedFormsSpellsEverySerializedForm(t *testing.T) {
	const value = `pa"ss\word/+ &?#~`
	forms := EncodedForms(value)
	quoted, err := json.Marshal(value)
	testutil.FailErr(t, "json.Marshal", err)
	escaped := strings.Trim(string(quoted), `"`)
	requoted, err := json.Marshal(escaped)
	testutil.FailErr(t, "json.Marshal", err)
	for name, want := range map[string]string{
		"query":        url.QueryEscape(value),
		"path":         url.PathEscape(value),
		"component":    strings.ReplaceAll(url.QueryEscape(value), "+", "%20"),
		"json":         escaped,
		"json in json": strings.Trim(string(requoted), `"`),
		"base64":       base64.StdEncoding.EncodeToString([]byte(value)),
		"base64 url":   base64.RawURLEncoding.EncodeToString([]byte(value)),
	} {
		found := false
		for _, form := range forms {
			found = found || form == want
		}
		if !found {
			t.Errorf("%s spelling %q is missing from %q", name, want, forms)
		}
	}
	for i, form := range forms {
		if form == value {
			t.Fatal("the plain value is listed as its own encoded form")
		}
		for _, other := range forms[:i] {
			if other == form {
				t.Fatalf("form %q is listed twice", form)
			}
		}
	}
}

// A value no serializer rewrites has only its base64 spellings, so the screen
// does little extra work for it.
func TestEncodedFormsOfAnUnchangedValueAreOnlyBase64(t *testing.T) {
	const value = "plainvalue1234"
	forms := EncodedForms(value)
	// Standard and URL alphabets agree on this value, so only padding differs.
	if len(forms) != 2 {
		t.Fatalf("forms = %q, want the padded and unpadded base64 spellings", forms)
	}
	for _, form := range forms {
		if !strings.HasPrefix(form, "cGxhaW52YWx1ZTEyMzQ") {
			t.Fatalf("form %q is not a base64 spelling of the value", form)
		}
	}
	if EncodedForms("") != nil {
		t.Fatal("an empty value has spellings")
	}
}

func managedEvidence(secret, reference string) HarvestedValue {
	return HarvestedValue{
		Name: "deploy token", Container: "managed secret", Secret: secret,
		RuleID: ManagedRuleID, Title: ManagedRuleTitle, Source: SourceRememberedMatch,
		Reference: reference, NonDisclosable: true,
	}
}

// A tool result carries file content as a JSON string, so the bytes the model
// would read are the escaped spelling, and the reference must replace those.
func TestManagedValueIsRecognizedInItsSerializedSpellings(t *testing.T) {
	const reference = "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}"
	for name, secret := range map[string]string{
		"backslash":        `Az7\Kp9!Tr2zz`,
		"double quote":     `pa"ss-word-9911`,
		"gcp key fragment": `"private_key": "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg"`,
		"url reserved":     `to&ken=with?reserved/chars`,
	} {
		t.Run(name, func(t *testing.T) {
			m := matcherWithHarvest(t, managedEvidence(secret, reference))
			serialized, err := json.Marshal(map[string]any{"content": "1\tDB_PASSWORD=" + secret + "\n2\tPORT=3000"})
			testutil.FailErr(t, "json.Marshal", err)
			out, replacements := m.ProjectLabeledWhere(context.Background(), "", string(serialized), nil)
			quoted, _ := json.Marshal(secret)
			if strings.Contains(out, strings.Trim(string(quoted), `"`)) {
				t.Fatalf("the escaped spelling survived: %s", out)
			}
			if len(replacements) != 1 || replacements[0].Reference != reference {
				t.Fatalf("replacements = %+v, want one reference", replacements)
			}
			var decoded map[string]string
			testutil.FailErr(t, "decode projected JSON", json.Unmarshal([]byte(out), &decoded))
			if decoded["content"] != "1\tDB_PASSWORD="+reference+"\n2\tPORT=3000" {
				t.Fatalf("content = %q, want the reference in place of the value", decoded["content"])
			}
			percent := "https://example.test/callback?token=" + url.QueryEscape(secret)
			redacted, _ := m.ProjectLabeledWhere(context.Background(), "", percent, nil)
			if strings.Contains(redacted, url.QueryEscape(secret)) || !strings.Contains(redacted, reference) {
				t.Fatalf("percent-encoded spelling was not written as the reference: %s", redacted)
			}
		})
	}
}

// One line of a multi-line value is evidence but not the value its reference
// names, in any spelling.
func TestALineOfAMultiLineValueCarriesNoReferenceInAnySpelling(t *testing.T) {
	const reference = "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}"
	const secret = "-----BEGIN KEY-----\nabc/def+ghi==\n-----END KEY-----"
	m := matcherWithHarvest(t, managedEvidence(secret, reference))
	line := url.QueryEscape("abc/def+ghi==")
	out, replacements := m.ProjectLabeledWhere(context.Background(), "", "fragment "+line+" seen", nil)
	if strings.Contains(out, line) {
		t.Fatalf("the encoded line survived: %s", out)
	}
	if len(replacements) != 1 || replacements[0].Reference != "" {
		t.Fatalf("replacements = %+v, want a placeholder without a reference", replacements)
	}
	hits := m.ScreenContext(context.Background(), "whole "+url.QueryEscape(secret))
	if len(hits) != 1 || hits[0].Reference != reference {
		t.Fatalf("hits = %+v, want the whole encoded value to carry its reference", hits)
	}
}

// A base64 spelling inside a longer encoded token is not a standalone
// occurrence of a harvested value.
func TestBase64SpellingOfAHarvestedValueStaysWordBounded(t *testing.T) {
	const secret = "q4Wv8ZbN2mKx7Lp3"
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	m := harvestMatcher(t, HarvestedValue{Name: "TOKEN", Container: ".env", Secret: secret, Fingerprint: "sf1_harvest"})
	if hits := m.ScreenContext(context.Background(), "blob AAAA"+encoded+"BBBB end"); len(hits) != 0 {
		t.Fatalf("hits = %+v, want none inside a longer token", hits)
	}
	if hits := m.ScreenContext(context.Background(), "value "+encoded+" end"); len(hits) != 1 {
		t.Fatalf("hits = %+v, want the standalone base64 spelling", hits)
	}
}

// Whatever a value holds, what QuotedLine writes is one line, reads back as the
// value and is one of the spellings a screen looks for.
func TestQuotedLineIsAlwaysRecognized(t *testing.T) {
	value := `quote " ' back \u2028 <&> `
	for r := rune(0); r < 0x120; r++ {
		value += string(r)
	}
	value += "\u2028\u2029\ufeff\ufffe\uffff🔐"
	quoted, ok := QuotedLine(value)
	if !ok || strings.ContainsAny(quoted, "\r\n\u0085\u2028\u2029") {
		t.Fatalf("QuotedLine = %q, %v", quoted, ok)
	}
	var read string
	testutil.FailErr(t, "read back", json.Unmarshal([]byte(quoted), &read))
	if read != value || !slices.Contains(EncodedForms(value), quoted[1:len(quoted)-1]) {
		t.Fatalf("QuotedLine wrote %q", quoted)
	}
	if _, ok := QuotedLine("not text \xff"); ok {
		t.Fatal("bytes that are not text got a spelling")
	}
}

// Base64 of a text around a managed value shows neither the value nor the part
// that it decides, wherever the value starts.
func TestBase64AroundAManagedValueIsHidden(t *testing.T) {
	const reference = "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}"
	for _, secret := range []string{"pass-Kp9Tr2zz", "pass-Kp9Tr2zzQ", "pass-Kp9Tr2zz?>~", "-----BEGIN KEY-----\nline-one-abc\nline-two-xyz"} {
		m := matcherWithHarvest(t, managedEvidence(secret, reference))
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawURLEncoding} {
			for before := range 4 {
				for after := range 4 {
					text := strings.Repeat("u", before) + secret + strings.Repeat("v", after)
					encoded := encoding.EncodeToString([]byte(text))
					shown, _ := m.ProjectLabeledWhere(t.Context(), "", "auth: Basic "+encoded+" end", nil)
					for from := 0; from+8 <= len(encoded); from += 4 {
						raw, err := encoding.WithPadding(base64.NoPadding).DecodeString(strings.TrimRight(encoded[from:from+8], "="))
						testutil.FailErr(t, "decode a part", err)
						if strings.Contains(secret, string(raw)) && strings.Contains(shown, encoded[from:from+8]) {
							t.Fatalf("%d bytes before and %d after: a part is still shown", before, after)
						}
					}
					if before+after == 0 && !strings.Contains(shown, reference) {
						t.Fatal("base64 of the whole value lost its reference")
					}
				}
			}
		}
	}
}
