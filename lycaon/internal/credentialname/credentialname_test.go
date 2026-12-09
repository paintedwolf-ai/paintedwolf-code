package credentialname

import (
	"strings"
	"testing"
)

// Every declared entry matches itself in every spelling the normalizer folds,
// and its match mode decides whether a name merely containing it matches.
func TestEveryEntryMatchesByItsDeclaredMode(t *testing.T) {
	c, err := Bundled()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c.Entries() {
		spellings := []string{e.Name, strings.ToUpper(e.Name), strings.ReplaceAll(e.Name, "_", "-"), " " + e.Name + " "}
		for _, s := range spellings {
			if !c.Matches(s) || !IsCredential(s) {
				t.Fatalf("%q (%s) does not match spelling %q", e.Name, e.Match, s)
			}
		}
		wrapped := "zq_" + e.Name + "_zq"
		want := e.Match == MatchContains
		if c.Matches(wrapped) != want {
			t.Fatalf("%q (%s): wrapped name %q matched %t, want %t", e.Name, e.Match, wrapped, !want, want)
		}
	}
	if c.Matches("") || c.Matches("zq") {
		t.Fatal("a name with no declared entry matched")
	}
}

func TestParseRefusesUndeclaredShapes(t *testing.T) {
	for _, doc := range []string{
		"version: 2\nnames: [{name: token, match: contains}]\n",
		"version: 1\nnames: []\n",
		"version: 1\nnames: [{name: Token, match: contains}]\n",
		"version: 1\nnames: [{name: token, match: prefix}]\n",
		"version: 1\nnames: [{name: token, match: exact}, {name: token, match: contains}]\n",
		"version: 1\nnames: [{name: token, match: contains}, {name: access_token, match: exact}]\n",
		"version: 1\nnames: [{name: token, match: contains, extra: 1}]\n",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Fatalf("Parse accepted %q", doc)
		}
	}
}
