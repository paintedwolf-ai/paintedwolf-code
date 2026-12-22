package invariants_test

import (
	"bytes"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/clientnotice"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Rules read the checkout so a fixture can replace one input. Check that
// those same bytes are embedded in the application.
func TestEmbeddedConfigMatchesCheckout(t *testing.T) {
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "load repository", err)
	files := []config.Rel{
		config.ScannersDir.Join("rules-provenance.yaml"),
		config.SecretMintProvenance,
		config.ScannersList,
		config.Providers,
		config.CoordinatorSurface,
		config.EvidenceKinds,
		config.WebResearchProviders,
		config.PathScopes,
	}
	for _, file := range corpus.Glob(invariants.ToolProfilePattern) {
		files = append(files, config.Rel(strings.TrimPrefix(file, "lycaon/config/")))
	}
	names := func(entries []fs.DirEntry) []string {
		var out []string
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".yaml") {
				out = append(out, entry.Name())
			}
		}
		return out
	}
	dir := config.ClientNoticesDir
	disk, err := os.ReadDir(corpus.Path("lycaon/config/" + dir.String()))
	contractcheck.FailErr(t, "list notices in checkout", err)
	bundled, err := config.List(dir)
	contractcheck.FailErr(t, "list bundled notices", err)
	if !slices.Equal(names(disk), names(bundled)) {
		t.Errorf("client notice files differ, checkout %v, bundled %v", names(disk), names(bundled))
	}
	for _, name := range names(disk) {
		files = append(files, dir.Join(name))
	}
	for _, path := range files {
		embedded, err := config.ReadEmbedded(path)
		contractcheck.FailErr(t, "read embedded "+path.String(), err)
		if !bytes.Equal(embedded, corpus.Bytes("lycaon/config/"+path.String())) {
			t.Errorf("embedded %s differs from the checkout", path)
		}
	}
}

func TestBundledClientNotices(t *testing.T) {
	_, err := clientnotice.Load()
	contractcheck.FailErr(t, "load bundled client notices", err)
}
