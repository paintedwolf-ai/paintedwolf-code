package identitykey_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/identitykey"
)

// parts is every part shape a caller can supply: blank, whitespace-only,
// holding the separator, and two distinct identities.
var parts = []string{"", " ", "\t", "a", "b", "a\x00b"}

func lists(maxLen int) [][]string {
	out := [][]string{{}}
	frontier := [][]string{{}}
	for range maxLen {
		var next [][]string
		for _, prefix := range frontier {
			for _, p := range parts {
				next = append(next, append(append([]string(nil), prefix...), p))
			}
		}
		out = append(out, next...)
		frontier = next
	}
	return out
}

func usable(list []string) bool {
	if len(list) == 0 {
		return false
	}
	for _, p := range list {
		if strings.TrimSpace(p) == "" || strings.Contains(p, "\x00") {
			return false
		}
	}
	return true
}

// Of refuses every list with an empty or ambiguous part, and two different
// usable lists never share a key, so principals lacking an identity cannot
// collapse into one bucket.
func TestOfNeverSharesAKeyAcrossPrincipals(t *testing.T) {
	seen := map[identitykey.Key]string{}
	for _, list := range lists(3) {
		key, err := identitykey.Of(list...)
		if !usable(list) {
			if !errors.Is(err, identitykey.ErrEmptyPart) || key.Valid() {
				t.Fatalf("Of(%q) = %q, %v; want a refusal", list, key, err)
			}
			if key.With("q").Valid() || key.Digest("p_").Valid() {
				t.Fatalf("a refused key for %q became usable", list)
			}
			continue
		}
		if err != nil || !key.Valid() {
			t.Fatalf("Of(%q) = %q, %v", list, key, err)
		}
		id := strings.Join(list, "|")
		if prior, ok := seen[key]; ok && prior != id {
			t.Fatalf("Of(%q) and Of(%q) share a key", list, prior)
		}
		seen[key] = id
		if key.Digest("p_") == key || !key.Digest("p_").Valid() {
			t.Fatalf("Digest of %q is not a distinct usable key", list)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no usable part list was enumerated")
	}
}
