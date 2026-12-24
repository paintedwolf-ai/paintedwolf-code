package search

import (
	"errors"
	"slices"
	"strings"
	"testing"

	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// A search reads the credential file it is given, and one it walks to only
// when a record in it matched.
func TestSearchRecordsTheCredentialFilesItReads(t *testing.T) {
	const text = "VISIBLE=ok\nSECRET=person-secret-value\n"
	for _, tc := range []struct {
		argv []string
		want []string
	}{
		{[]string{"grep", "-F", "VISIBLE", ".env"}, []string{".env"}},
		{[]string{"grep", "-F", "absent", ".env"}, []string{".env"}},
		{[]string{"grep", "-c", "SECRET", ".env"}, []string{".env"}},
		{[]string{"grep", "-r", "SECRET", "."}, []string{".env"}},
		{[]string{"grep", "-rl", "SECRET", "."}, []string{".env"}},
		{[]string{"grep", "-rq", "SECRET", "."}, []string{".env"}},
		{[]string{"grep", "-r", "plain", "."}, nil},
		{[]string{"rg", "--hidden", "--json", "SECRET", "."}, []string{".env"}},
		{[]string{"rg", "--hidden", "--json", "plain", "."}, nil},
	} {
		t.Run(strings.Join(tc.argv, " "), func(t *testing.T) {
			h := newHarness(t, map[string]string{".env": text, "notes.txt": "plain\n"})
			reads := &nativefixture.CredentialReads{}
			h.tc.Effects.CredentialFiles = reads
			if out := h.exec("", tc.argv...); out.err != nil {
				t.Fatalf("search failed: stderr=%q err=%v", out.stderr, out.err)
			}
			if got := reads.Files(); !slices.Equal(got, tc.want) {
				t.Fatalf("recorded reads = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnrecordedCredentialMatchPrintsNothing(t *testing.T) {
	refused := errors.New("record unavailable")
	h := newHarness(t, map[string]string{".env": "SECRET=person-secret-value\n"})
	h.tc.Effects.CredentialFiles = &nativefixture.CredentialReads{Refuse: refused}
	for _, argv := range [][]string{{"grep", "SECRET", ".env"}, {"grep", "-r", "SECRET", "."}, {"rg", "--hidden", "--json", "SECRET", "."}} {
		if out := h.exec("", argv...); !errors.Is(out.err, refused) || strings.Contains(out.stdout, "person-secret-value") {
			t.Fatalf("%v delivered %q with error %v", argv, out.stdout, out.err)
		}
	}
}
