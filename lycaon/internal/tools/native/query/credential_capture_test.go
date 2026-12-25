package query

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

const credentialJSON = `{"visible":"ok","secret":"person-secret-value"}`

// Querying a credential file via OpenTextStream (such as through a symlink that
// bypasses the direct sensitive-path check) records the credential read before
// delivering output, while ordinary JSON files are not recorded.
func TestQueryRecordsCredentialFilesOpenedAsTextStreams(t *testing.T) {
	h := newHarness(t, map[string]string{
		".env":        credentialJSON + "\n",
		"values.json": credentialJSON + "\n",
	})
	testutil.FailErr(t, "symlink credential file", os.Symlink(".env", filepath.Join(h.root, "linked.json")))
	reads := &nativefixture.CredentialReads{}
	h.tc.Effects.CredentialFiles = reads

	h.exec("", "jq", "-r", ".visible", "values.json").expect(t, "ordinary json", "ok\n", 0)
	if got := reads.Files(); len(got) != 0 {
		t.Fatalf("ordinary file recorded credential reads = %q", got)
	}

	h.exec("", "jq", "-r", ".visible", "linked.json").expect(t, "credential json", "ok\n", 0)
	if got := reads.Files(); len(got) != 1 || !protectedpath.IsCredentialFile(got[0]) || reads.Content(got[0]) != credentialJSON+"\n" {
		t.Fatalf("recorded reads = %q content = %q", got, reads.Content(".env"))
	}

	refused := errors.New("record unavailable")
	h.tc.Effects.CredentialFiles = &nativefixture.CredentialReads{Refuse: refused}
	if out := h.exec("", "jq", "-r", ".visible", "linked.json"); !errors.Is(out.err, refused) || out.stdout != "" {
		t.Fatalf("unrecorded jq delivered %q with error %v", out.stdout, out.err)
	}
}
