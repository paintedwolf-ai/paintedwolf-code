package credentialname

import (
	"slices"
	"strings"
	"testing"
)

// Names the redactors this catalog replaced matched, per context: the entries
// of the field scrubber's list, the log URL fragment list and the URL
// parameter catalog, the realistic names in their tests, and joined spellings
// their substring matching caught. The catalog must match every one, so no
// redaction got looser.
var replacedRedactorCorpus = map[Context][]string{
	Field: {
		"api_key", "apikey", "access_key", "auth_key", "access_token", "refresh_token", "client_secret",
		"authorization", "password", "secret", "token", "credential", "private_key",
		"apiKey", "API_KEY", "API-KEY", "X-Api-Key", "Authorization", "user_password",
		"accesstoken", "refreshToken", "clientSecret", "privateKey", "accessKey", "authKey",
		"openai_api_key", "x_api_key", "x-refresh-token", "db_password", "github_token",
	},
	URL: {
		"token", "key", "api_key", "access_token", "secret", "password", "passwd", "pwd", "auth",
		"bearer", "credential", "signature", "sig", "otp", "session", "sid",
		"apikey", "auth_token", "client_secret",
		"X-Amz-Signature", "session_id", "sessionid", "jsessionid", "phpsessid", "accesstoken",
		"x_auth_sig", "api-key", "ApiKey", "access-token", "id_token", "x_api_key", "openai_api_key",
	},
}

func TestCatalogMatchesEveryNameTheReplacedRedactorsMatched(t *testing.T) {
	c := Bundled()
	for ctx, names := range replacedRedactorCorpus {
		for _, name := range names {
			if !c.Matches(ctx, name) {
				t.Errorf("%s name %q is no longer redacted", ctx, name)
			}
		}
	}
}

// Every entry matches itself in each spelling the normalizer folds, in each
// context it declares and in no other; its match mode decides whether a name
// that only contains it, or holds it as a segment, matches.
func TestEveryEntryMatchesByItsDeclaredModeAndContexts(t *testing.T) {
	c := Bundled()
	for _, e := range c.entries {
		for _, ctx := range Contexts() {
			declared := slices.Contains(e.In, ctx)
			own := c.entriesMatching(ctx, e.Name)
			if declared != slices.Contains(own, e.Name) {
				t.Fatalf("%q in %s: declared %t, matched %v", e.Name, ctx, declared, own)
			}
			if !declared {
				continue
			}
			var mixed strings.Builder
			for _, part := range strings.Split(e.Name, "_") {
				mixed.WriteString(strings.ToUpper(part[:1]) + part[1:])
			}
			for _, s := range []string{"prefix" + mixed.String() + "Value", "prefix" + strings.ToUpper(e.Name) + "Value", strings.ToUpper(e.Name), strings.ReplaceAll(e.Name, "_", "-"), " " + e.Name + " ", "zq_" + e.Name + "_zq"} {
				if !c.Matches(ctx, s) {
					t.Fatalf("%q (%s) does not match %q in %s", e.Name, e.Match, s, ctx)
				}
			}
			joined := slices.Contains(c.entriesMatching(ctx, "zq"+e.Name+"zq"), e.Name)
			if joined != (e.Match == MatchContains) {
				t.Fatalf("%q (%s): joined name matched %t in %s", e.Name, e.Match, joined, ctx)
			}
		}
	}
	for _, ctx := range Contexts() {
		if c.Matches(ctx, "") || c.Matches(ctx, "zq") {
			t.Fatalf("a name with no declared entry matched in %s", ctx)
		}
	}
}

// entriesMatching lists the entries that match name in ctx.
func (c Catalog) entriesMatching(ctx Context, name string) []string {
	var out []string
	for _, e := range c.entries {
		if (Catalog{entries: []Entry{e}}).Matches(ctx, name) {
			out = append(out, e.Name)
		}
	}
	return out
}

func TestNamesReturnsIndependentSnapshot(t *testing.T) {
	c := Bundled()
	baselineFieldNames := c.Names(Field)
	baselineURLNames := c.Names(URL)

	mutatedField := c.Names(Field)
	for i := range mutatedField {
		mutatedField[i] = "mutated_field"
	}
	mutatedURL := c.Names(URL)
	for i := range mutatedURL {
		mutatedURL[i] = "mutated_url"
	}

	if got := Bundled().Names(Field); !slices.Equal(got, baselineFieldNames) {
		t.Fatalf("Names(Field) changed after caller mutation: got %v, want %v", got, baselineFieldNames)
	}
	if got := Bundled().Names(URL); !slices.Equal(got, baselineURLNames) {
		t.Fatalf("Names(URL) changed after caller mutation: got %v, want %v", got, baselineURLNames)
	}

	for ctx, names := range replacedRedactorCorpus {
		for _, name := range names {
			if !Bundled().Matches(ctx, name) {
				t.Fatalf("Matches(%s, %q) returned false after caller mutated Names()", ctx, name)
			}
		}
	}
	if Bundled().Matches(Field, "mutated_field") || Bundled().Matches(URL, "mutated_url") {
		t.Fatal("mutated snapshot name leaked into Bundled().Matches")
	}
}
