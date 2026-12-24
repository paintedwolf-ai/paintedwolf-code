//go:build darwin || linux

package textutil

import (
	"slices"
	"testing"

	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestUtilitiesRecordTheCredentialFilesTheyRead(t *testing.T) {
	const text = "VISIBLE=ok\nSECRET=person-secret-value\n"
	for _, source := range []string{
		"sed -n 1p .env", "awk '{print}' .env", "cut -d= -f2 .env", "sort .env", "uniq .env", "tac .env", "rev .env",
		"paste .env notes.txt", "sed 'r .env' notes.txt",
	} {
		t.Run(source, func(t *testing.T) {
			h := newHarness(t)
			h.seed(".env", text)
			h.seed("notes.txt", "plain\n")
			reads := &nativefixture.CredentialReads{}
			h.tc.Effects.CredentialFiles = reads
			out := h.run(source, "")
			if out.err != nil || out.stdout == "" {
				t.Fatalf("utility produced nothing: stdout=%q stderr=%q err=%v", out.stdout, out.stderr, out.err)
			}
			if got := reads.Files(); !slices.Equal(got, []string{".env"}) || reads.Content(".env") != text {
				t.Fatalf("recorded reads = %q", got)
			}
		})
	}
}
