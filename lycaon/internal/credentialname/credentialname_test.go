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
	for _, e := range c.Entries() {
		for _, ctx := range Contexts() {
			declared := slices.Contains(e.In, ctx)
			own := c.entriesMatching(ctx, e.Name)
			if declared != slices.Contains(own, e.Name) {
				t.Fatalf("%q in %s: declared %t, matched %v", e.Name, ctx, declared, own)
			}
			if !declared {
				continue
			}
			for _, s := range []string{strings.ToUpper(e.Name), strings.ReplaceAll(e.Name, "_", "-"), " " + e.Name + " ", "zq_" + e.Name + "_zq"} {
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

func TestEntriesReturnsIndependentSnapshot(t *testing.T) {
	c := Bundled()
	baseline := c.Entries()
	baselineFieldNames := c.Names(Field)
	baselineURLNames := c.Names(URL)

	mutated := c.Entries()
	for i := range mutated {
		mutated[i].Name = "mutated_name"
		mutated[i].Match = Match("mutated_match")
		for j := range mutated[i].In {
			mutated[i].In[j] = Context("mutated_context")
		}
	}
	injected := c.Entries()
	for i := range injected {
		if !slices.Contains(injected[i].In, Field) && len(injected[i].In) > 0 {
			injected[i].In[0] = Field
		}
	}

	after := Bundled().Entries()
	if len(after) != len(baseline) {
		t.Fatalf("Entries() length changed after caller mutation: got %d, want %d", len(after), len(baseline))
	}
	for i := range baseline {
		if after[i].Name != baseline[i].Name || after[i].Match != baseline[i].Match || !slices.Equal(after[i].In, baseline[i].In) {
			t.Fatalf("Entries()[%d] mutated: got %+v, want %+v", i, after[i], baseline[i])
		}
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
				t.Fatalf("Matches(%s, %q) returned false after caller mutated Entries()", ctx, name)
			}
		}
	}
	if Bundled().Matches(Field, "mutated_name") || Bundled().Matches(URL, "mutated_name") {
		t.Fatal("mutated entry name leaked into Bundled().Matches")
	}
	if Bundled().Matches(Field, "passwd") {
		t.Fatal("URL-only entry matched Field after caller mutated Entries()")
	}
}
