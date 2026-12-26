package literal

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

const credentialText = "VISIBLE=ok\nSECRET=person-secret-value\n"

// Every utility that hands a named credential file's bytes to its output
// records that the chat read it, whole or streamed.
func TestUtilitiesRecordTheCredentialFilesTheyRead(t *testing.T) {
	for _, argv := range [][]string{
		{"cat", ".env"}, {"cat", "-n", ".env"}, {"head", "-n", "1", ".env"}, {"tail", "-n", "1", ".env"},
		{"nl", ".env"}, {"od", "-c", ".env"}, {"xxd", ".env"}, {"hexdump", "-C", ".env"}, {"strings", ".env"},
		{"base64", ".env"}, {"diff", "notes.txt", ".env"}, {"cat", "linked.txt"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			h := newHarness(t, map[string]string{".env": credentialText, "notes.txt": "plain\n"})
			symlink(t, ".env", h.root+"/linked.txt")
			reads := &nativefixture.CredentialReads{}
			h.tc.Effects.CredentialFiles = reads
			out := h.exec("", argv...)
			if out.err != nil || out.stdout == "" {
				t.Fatalf("utility produced nothing: stdout=%q stderr=%q err=%v", out.stdout, out.stderr, out.err)
			}
			if got := reads.Files(); len(got) != 1 || !protectedpath.IsCredentialFile(got[0]) || reads.Content(got[0]) != credentialText {
				t.Fatalf("recorded reads = %q", got)
			}
		})
	}
}

func TestOrdinaryFilesAreNotCredentialReads(t *testing.T) {
	h := newHarness(t, map[string]string{"notes.txt": "plain\n", ".env.example": "SECRET=\n"})
	reads := &nativefixture.CredentialReads{}
	h.tc.Effects.CredentialFiles = reads
	h.exec("", "cat", "notes.txt", ".env.example").expect(t, "ordinary input", "plain\nSECRET=\n", "", 0)
	if got := reads.Files(); len(got) != 0 {
		t.Fatalf("recorded reads = %q", got)
	}
}

// A credential file's text reaches no one until its exposure is recorded.
func TestUnrecordedCredentialReadDeliversNothing(t *testing.T) {
	refused := errors.New("record unavailable")
	h := newHarness(t, map[string]string{".env": credentialText})
	h.tc.Effects.CredentialFiles = &nativefixture.CredentialReads{Refuse: refused}
	for _, argv := range [][]string{{"cat", ".env"}, {"base64", ".env"}} {
		if out := h.exec("", argv...); !errors.Is(out.err, refused) || out.stdout != "" {
			t.Fatalf("%v delivered %q with error %v", argv, out.stdout, out.err)
		}
	}
}
