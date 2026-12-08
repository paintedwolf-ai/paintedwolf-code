package secretmatch

import (
	"strings"
	"testing"
)

func TestRedactURLCredentialsCoversEveryCatalogParameter(t *testing.T) {
	names, err := bundledURLCredentialParameters()
	if err != nil {
		t.Fatal(err)
	}
	const value = "opaque-value-123"
	for name := range names {
		for _, spelling := range []string{name, strings.ToUpper(name)} {
			for _, userinfo := range []string{"", "someone:" + value + "@"} {
				raw := "see https://" + userinfo + "receiver.invalid/p?" + spelling + "=" + value + "&page=1 now"
				got, n := RedactURLCredentials(raw)
				want := 1
				if userinfo != "" {
					want = 2
				}
				if strings.Contains(got, value) || n != want {
					t.Fatalf("parameter %q with userinfo %t: %d redactions, want %d; value kept: %t", spelling, userinfo != "", n, want, strings.Contains(got, value))
				}
				if !strings.Contains(got, "page=1") || !strings.HasPrefix(got, "see https://") || !strings.HasSuffix(got, " now") {
					t.Fatalf("parameter %q: redaction changed text beyond the credential", spelling)
				}
			}
		}
		if got, n := RedactURLCredentials("https://receiver.invalid/p?" + name + "x=" + value); n != 0 || !strings.Contains(got, value) {
			t.Fatalf("a parameter only prefixed by %q was redacted", name)
		}
	}
}
