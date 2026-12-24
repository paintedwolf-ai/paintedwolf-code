package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/programtest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

const outsideURL = "https://pages.example.test/spec"

// originFixture has the project file page.txt, which came from outside, and
// local.txt, which did not, beside the folders sub and shelf.
func originFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	f := newComposedProgramFixture(t)
	for _, dir := range []string{"sub", "shelf"} {
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(f.Dir, dir), 0o700))
	}
	for _, name := range []string{"page.txt", "local.txt", "sub/page.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("words of "+name+"\n"), 0o600))
	}
	_, err := sessionstore.NewSQL(f.Database).Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{
		SessionID: f.Session, ChatSessionID: f.Session, ProjectDir: f.Dir,
	}, evidence.ProgramHTTPProvenance{ObservedURLs: []string{outsideURL}, CustodyPaths: []string{"page.txt"}})
	testutil.FailErr(t, "record the origin", err)
	return f
}

// A file's origin follows the file to the exact place where cp or mv puts it,
// however the command names that place.
func TestCopiedAndMovedFilesKeepTheirOrigin(t *testing.T) {
	for source, want := range map[string]struct{ outside, local []string }{
		`cp page.txt copy.txt`:                                    {outside: []string{"page.txt", "copy.txt"}},
		`mv page.txt moved.txt`:                                   {outside: []string{"moved.txt"}, local: []string{"page.txt"}},
		`mv page.txt one.txt; mv one.txt two.txt`:                 {outside: []string{"two.txt"}, local: []string{"page.txt", "one.txt"}},
		`cp page.txt shelf`:                                       {outside: []string{"shelf/page.txt"}},
		`mv page.txt shelf/`:                                      {outside: []string{"shelf/page.txt"}, local: []string{"page.txt"}},
		`cp page.txt local.txt shelf`:                             {outside: []string{"shelf/page.txt"}, local: []string{"shelf/local.txt"}},
		`cd sub; cp ../page.txt copy.txt`:                         {outside: []string{"sub/copy.txt"}, local: []string{"copy.txt"}},
		`cd sub; mv page.txt other.txt`:                           {outside: []string{"page.txt"}, local: []string{"sub/other.txt"}},
		`cd sub; rm page.txt`:                                     {outside: []string{"page.txt"}},
		`mv page.txt shelf; mv shelf rack`:                        {outside: []string{"rack/page.txt"}},
		`mv page.txt shelf; cp -r shelf rack`:                     {outside: []string{"shelf/page.txt", "rack/page.txt"}},
		`cp local.txt page.txt`:                                   {local: []string{"page.txt"}},
		`cp -n local.txt page.txt`:                                {outside: []string{"page.txt"}},
		`rm page.txt; cp local.txt page.txt; cp page.txt new.txt`: {local: []string{"page.txt", "new.txt"}},
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run "+source, err)
			if out := decodeProgramOutcome(t, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			store := sessionstore.NewSQL(f.Database).Evidence
			for origin, paths := range map[string][]string{outsideURL: want.outside, "": want.local} {
				for _, path := range paths {
					urls, err := store.ExternalCustodyURLsForPaths(t.Context(), f.Session, f.Dir, []string{path})
					testutil.FailErr(t, "read the origin of "+path, err)
					if strings.Join(urls, " ") != origin {
						t.Errorf("origin of %s = %v, want %q", path, urls, origin)
					}
				}
			}
		})
	}
}

type unreadableOrigins struct{ command.ProgramProvenance }

var errOriginsUnreadable = errors.New("origins cannot be read")

func (unreadableOrigins) ExternalCustodyURLsForPaths(context.Context, string, string, []string) ([]string, error) {
	return nil, errOriginsUnreadable
}

// Without the origin of the source, no file appears that would lack it.
func TestAFileOfUnreadableOriginStaysWhereItIs(t *testing.T) {
	for _, source := range []string{`cp page.txt copy.txt`, `mv page.txt copy.txt`} {
		f := originFixture(t)
		f.Runtime.Provenance = unreadableOrigins{f.Runtime.Provenance}
		_, _ = f.Call(t, t.Context(), source)
		entries, err := os.ReadDir(f.Dir)
		testutil.FailErr(t, "list the project", err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		if !slices.Contains(names, "page.txt") || slices.Contains(names, "copy.txt") {
			t.Errorf("%s left %v", source, names)
		}
	}
}
