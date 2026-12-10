package secretmatch

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/credentialname"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

// catalogURLSchemes reads every URL scheme the secret-pattern catalog's examples write.
func catalogURLSchemes(t *testing.T) []string {
	t.Helper()
	scheme := regexp.MustCompile(`\b([A-Za-z][A-Za-z0-9+.-]*)://`)
	seen := map[string]bool{}
	err := config.Walk(config.KingfisherCatalogDir, func(path config.Rel, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yml") {
			return walkErr
		}
		raw, err := config.Read(path)
		if err != nil {
			return err
		}
		var doc struct {
			Rules []struct {
				Examples         []string `yaml:"examples"`
				NegativeExamples []string `yaml:"negative_examples"`
			} `yaml:"rules"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return err
		}
		for _, rule := range doc.Rules {
			for _, example := range append(rule.Examples, rule.NegativeExamples...) {
				for _, m := range scheme.FindAllStringSubmatch(example, -1) {
					seen[strings.ToLower(m[1])] = true
				}
			}
		}
		return nil
	})
	testutil.FailErr(t, "walk the secret-pattern catalog", err)
	if len(seen) < 2 {
		t.Fatalf("secret-pattern catalog examples write %d URL schemes", len(seen))
	}
	schemes := make([]string, 0, len(seen))
	for s := range seen {
		schemes = append(schemes, s)
	}
	slices.Sort(schemes)
	return schemes
}

func percentEncodeAll(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, "%%%02X", s[i])
	}
	return b.String()
}

// Every catalog parameter, however its name is spelled, in a URL of every scheme the catalog's
// examples use, with and without userinfo, loses exactly its credentials and nothing else.
func TestRedactURLCredentialsCoversEveryCatalogParameter(t *testing.T) {
	catalog := credentialname.Bundled()
	const value = "opaque-value-123"
	spellings := map[string]func(string) string{
		"lowercase":     func(n string) string { return n },
		"uppercase":     strings.ToUpper,
		"percent-coded": percentEncodeAll,
	}
	for _, scheme := range catalogURLSchemes(t) {
		for _, entry := range catalog.Entries() {
			if !slices.Contains(entry.In, credentialname.URL) {
				continue
			}
			name := entry.Name
			for spellingName, spell := range spellings {
				for _, userinfo := range []string{"", "someone:" + value + "@"} {
					// The path carries an @ that is not userinfo.
					raw := "see " + scheme + "://" + userinfo + "receiver.invalid/a@b?" + spell(name) + "=" + value + "&page=1 now"
					got, n := RedactURLCredentials(raw)
					want := 1
					if userinfo != "" {
						want = 2
					}
					label := fmt.Sprintf("%s URL, %s parameter %q, userinfo %t", scheme, spellingName, name, userinfo != "")
					if strings.Contains(got, value) || n != want {
						t.Fatalf("%s: %d redactions, want %d; value kept: %t", label, n, want, strings.Contains(got, value))
					}
					if strings.Contains(got, RedactedMarker+"@") != (userinfo != "") {
						t.Fatalf("%s: userinfo marker does not match the source: %s", label, got)
					}
					if !strings.Contains(got, "page=1") || !strings.HasPrefix(got, "see "+scheme+"://") || !strings.HasSuffix(got, " now") {
						t.Fatalf("%s: redaction changed text beyond the credential: %s", label, got)
					}
				}
			}
			// A name that only contains the entry is a credential exactly when the catalog says so.
			joined := "zq" + name + "zq"
			_, n := RedactURLCredentials(scheme + "://receiver.invalid/p?" + joined + "=" + value)
			if want := catalog.Matches(credentialname.URL, joined); (n == 1) != want {
				t.Fatalf("%s URL: parameter containing %q (%s) redacted %d times", scheme, name, entry.Match, n)
			}
		}
		// A parameter name that does not decode is treated as a credential.
		if got, n := RedactURLCredentials(scheme + "://receiver.invalid/p?a%zz=" + value + "&page=1"); n != 1 || strings.Contains(got, value) {
			t.Fatalf("%s URL: undecodable parameter name kept its value: %s", scheme, got)
		}
		// Userinfo alone is a credential in every scheme.
		got, n := RedactURLCredentials(scheme + "://someone:" + value + "@receiver.invalid/a@b")
		if n != 1 || strings.Contains(got, value) || !strings.Contains(got, RedactedMarker+"@") {
			t.Fatalf("%s URL userinfo kept: %s", scheme, got)
		}
		// A URL with no credentials stays exactly as written.
		clean := scheme + "://receiver.invalid/a@b?page=1"
		if got, n := RedactURLCredentials(clean); n != 0 || got != clean {
			t.Fatalf("%s URL without credentials changed: %s", scheme, got)
		}
	}
}
