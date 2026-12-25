package query

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

const credentialJSON = `{"visible":"ok","secret":"person-secret-value"}`

// Querying a credential file via OpenTextStream records the credential read
// before delivering output, while ordinary JSON files are not recorded.
func TestQueryRecordsCredentialFilesOpenedAsTextStreams(t *testing.T) {
	h := newHarness(t, map[string]string{
		".env":        credentialJSON + "\n",
		"values.json": credentialJSON + "\n",
	})
	reads := &nativefixture.CredentialReads{}
	h.tc.Effects.CredentialFiles = reads

	h.exec("", "jq", "-r", ".visible", "values.json").expect(t, "ordinary json", "ok\n", 0)
	if got := reads.Files(); len(got) != 0 {
		t.Fatalf("ordinary file recorded credential reads = %q", got)
	}

	h.exec("", "jq", "-r", ".visible", ".env").expect(t, "credential json", "ok\n", 0)
	if got := reads.Files(); len(got) != 1 || !protectedpath.IsCredentialFile(got[0]) || reads.Content(got[0]) != credentialJSON+"\n" {
		t.Fatalf("recorded reads = %q content = %q", got, reads.Content(".env"))
	}

	refused := errors.New("record unavailable")
	h.tc.Effects.CredentialFiles = &nativefixture.CredentialReads{Refuse: refused}
	if out := h.exec("", "jq", "-r", ".visible", ".env"); !errors.Is(out.err, refused) || out.stdout != "" {
		t.Fatalf("unrecorded jq delivered %q with error %v", out.stdout, out.err)
	}
}
