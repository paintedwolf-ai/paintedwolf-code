package sensitivepath_test

import (
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A name asks before a read of the file it stands for. It asks nothing for a
// folder of that name, nor, where the entry says so, for a file that provably
// holds nothing but certificates and public keys.
func TestAReadNameSpeaksForTheFileItStandsFor(t *testing.T) {
	block := func(kind string) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: []byte("an encoded body")})
	}
	certificate, public, private := block("CERTIFICATE"), block("PUBLIC KEY"), block("RSA PRIVATE KEY")
	catalog := bundled(t)
	seen := false
	for _, location := range catalog.Locations() {
		if location.Mode == sensitivepath.ModeWrite {
			continue
		}
		seen = seen || location.UnlessPublic
		for _, glob := range location.Names {
			for name, tc := range map[string]struct {
				body   []byte
				public bool
			}{
				"a certificate":           {body: certificate, public: true},
				"a chain with public key": {body: slices.Concat([]byte("# subject=test\n\n"), certificate, certificate, public), public: true},
				"a key":                   {body: private},
				"a certificate and a key": {body: slices.Concat(certificate, private)},
				"an unknown block":        {body: slices.Concat(certificate, block("SOMETHING"))},
				"a damaged key":           {body: slices.Concat(certificate, private[:len(private)/2])},
				"a key in another form":   {body: slices.Concat(certificate, []byte("QUxQSEE=\n"))},
				"a key before a block":    {body: slices.Concat([]byte("QUxQSEE=\n"), certificate)},
				"no block":                {body: []byte("alpha\n")},
				"nothing":                 {},
				"more than is read":       {body: slices.Concat(certificate, make([]byte, 1<<20), private)},
			} {
				t.Run(location.ID+"/"+glob+"/"+name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), strings.ReplaceAll(glob, "*", "x"))
					testutil.FailErr(t, "write file", os.WriteFile(path, tc.body, 0o600))
					match, asks := catalog.Match(path, sensitivepath.ModeRead)
					if want := !location.UnlessPublic || !tc.public; asks != want {
						t.Errorf("a read asks %v (%+v), want %v", asks, match, want)
					}
				})
			}
			t.Run(location.ID+"/"+glob+"/a folder", func(t *testing.T) {
				path := filepath.Join(t.TempDir(), strings.ReplaceAll(glob, "*", "x"))
				testutil.FailErr(t, "create folder", os.Mkdir(path, 0o755))
				if match, asks := catalog.Match(path, sensitivepath.ModeRead); asks {
					t.Errorf("a folder asks as %+v", match)
				}
			})
		}
	}
	if !seen {
		t.Fatal("no entry of the list passes public parts")
	}
}
