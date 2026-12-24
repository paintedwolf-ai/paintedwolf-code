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
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

const (
	pageURL  = "https://pages.example.test/spec"
	otherURL = "https://other.example.test/notes"
)

// originFixture has two project files from outside, page.txt and other.txt,
// and local.txt, beside the folders sub and shelf. sub/page.txt is local too.
func originFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	gittestsetup.Enable()
	f := newComposedProgramFixture(t)
	for _, dir := range []string{"sub", "shelf"} {
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(f.Dir, dir), 0o700))
	}
	for _, name := range []string{"page.txt", "other.txt", "local.txt", "sub/page.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("words of "+name+"\n"), 0o600))
	}
	for name, url := range map[string]string{"page.txt": pageURL, "other.txt": otherURL} {
		_, err := sessionstore.NewSQL(f.Database).Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{
			SessionID: f.Session, ChatSessionID: f.Session, ProjectDir: f.Dir,
		}, evidence.ProgramHTTPProvenance{ObservedURLs: []string{url}, CustodyPaths: []string{name}})
		testutil.FailErr(t, "record the origin", err)
	}
	return f
}

// A file's origin follows the file to the exact place where an operation puts
// it, however the command names that place and whichever tool moves the file.
// An operation that ends early is recorded as far as it came.
func TestCopiedMovedAndRemovedFilesHaveTheRightOrigin(t *testing.T) {
	type origins map[string]string
	const local = ""
	for source, want := range map[string]struct {
		status  int
		origins origins
	}{
		`cp page.txt copy.txt`:                                    {0, origins{"page.txt": pageURL, "copy.txt": pageURL}},
		`mv page.txt moved.txt`:                                   {0, origins{"page.txt": local, "moved.txt": pageURL}},
		`mv page.txt one.txt; mv one.txt two.txt`:                 {0, origins{"one.txt": local, "two.txt": pageURL}},
		`cp page.txt shelf`:                                       {0, origins{"shelf/page.txt": pageURL}},
		`mv page.txt shelf/`:                                      {0, origins{"page.txt": local, "shelf/page.txt": pageURL}},
		`cp page.txt local.txt shelf`:                             {0, origins{"shelf/page.txt": pageURL, "shelf/local.txt": local}},
		`cd sub; cp ../page.txt copy.txt`:                         {0, origins{"sub/copy.txt": pageURL, "copy.txt": local}},
		`cd sub; mv page.txt other.txt`:                           {0, origins{"page.txt": pageURL, "sub/other.txt": local, "other.txt": otherURL}},
		`cd sub; rm page.txt`:                                     {0, origins{"page.txt": pageURL}},
		`ln -s page.txt link; cp link copy.txt`:                   {0, origins{"copy.txt": pageURL}},
		`mv page.txt "$scratch/moved.txt"`:                        {0, origins{"page.txt": local, "@scratch/moved.txt": pageURL}},
		`git init -q; git add .; git mv page.txt moved.txt`:       {0, origins{"page.txt": local, "moved.txt": pageURL}},
		`cp local.txt page.txt`:                                   {0, origins{"page.txt": local}},
		`mv page.txt other.txt`:                                   {0, origins{"page.txt": local, "other.txt": pageURL}},
		`mv local.txt other.txt`:                                  {0, origins{"other.txt": local}},
		`cp page.txt twice.txt; cp other.txt twice.txt`:           {0, origins{"twice.txt": otherURL}},
		`cp -n local.txt page.txt`:                                {0, origins{"page.txt": pageURL}},
		`rm page.txt; cp local.txt page.txt; cp page.txt new.txt`: {0, origins{"page.txt": local, "new.txt": local}},
		`cp page.txt local.txt shelf; mv shelf rack`:              {0, origins{"shelf/page.txt": local, "rack/page.txt": pageURL, "rack/local.txt": local}},
		`cp page.txt local.txt shelf; cp -r shelf rack`:           {0, origins{"shelf/page.txt": pageURL, "rack/page.txt": pageURL, "rack/local.txt": local}},
		`cp page.txt local.txt shelf; mv shelf "$scratch"`:        {0, origins{"shelf/page.txt": local, "@scratch/shelf/page.txt": pageURL, "@scratch/shelf/local.txt": local}},
		`mv page.txt shelf; rm -r shelf`:                          {0, origins{"shelf/page.txt": local}},
		`cp page.txt missing.txt shelf`:                           {1, origins{"shelf/page.txt": pageURL, "shelf/missing.txt": local}},
		`mv missing.txt page.txt shelf`:                           {1, origins{"page.txt": local, "shelf/page.txt": pageURL, "shelf/missing.txt": local}},
		`mv page.txt sub/page.txt/inside`:                         {1, origins{"page.txt": pageURL, "sub/page.txt": local}},
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run "+source, err)
			if out := decodeProgramOutcome(t, raw); (out.Status != 0) != (want.status != 0) {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			assertFileOrigins(t, f, want.origins)
		})
	}
}

// What an archive is made from gives it its origin, and what is unpacked has
// the origin of the archive, also when the archive breaks off.
func TestArchivesCarryTheOriginOfTheirFiles(t *testing.T) {
	const both = otherURL + " " + pageURL
	for source, want := range map[string]map[string]string{
		`tar cf a.tar page.txt local.txt; mkdir out; tar xf a.tar -C out`: {"a.tar": pageURL, "out/page.txt": pageURL, "out/local.txt": pageURL},
		`zip -q a.zip page.txt other.txt; unzip -q a.zip -d out`:          {"a.zip": both, "out/page.txt": both},
		`gzip page.txt`:                                               {"page.txt": "", "page.txt.gz": pageURL},
		`gzip page.txt; gunzip page.txt.gz`:                           {"page.txt": pageURL, "page.txt.gz": ""},
		`tar cf a.tar local.txt; mkdir out; tar xf a.tar -C out`:      {"a.tar": "", "out/local.txt": ""},
		`tar cf a.tar page.txt; tar cf a.tar local.txt`:               {"a.tar": ""},
		`tar cf a.tar local.txt; mv page.txt local.txt; tar xf a.tar`: {"local.txt": ""},
		`tar cf a.tar page.txt other.txt; head -c 1600 a.tar > cut.tar; mkdir out; tar xf cut.tar -C out || true`: {"cut.tar": both, "out/page.txt": both},
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run "+source, err)
			if out := decodeProgramOutcome(t, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			assertFileOrigins(t, f, want)
		})
	}
}

// Between folders of different file systems a move is a copy and a removal.
// When the removal fails, both files hold what came from outside.
func TestAMoveThatOnlyCopiedLeavesBothOrigins(t *testing.T) {
	f := originFixture(t)
	locked := filepath.Join(f.Dir, "locked")
	raw, err := f.Call(t, t.Context(), `mkdir locked; mv page.txt locked`)
	testutil.FailErr(t, "fill the folder", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
	}
	testutil.FailErr(t, "lock the folder", os.Chmod(locked, 0o500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	_, _ = f.Call(t, t.Context(), `mv locked/page.txt "$scratch/moved.txt"`)
	for _, path := range []string{filepath.Join(locked, "page.txt"), filepath.Join(f.ScratchDir, "moved.txt")} {
		_, err := os.Stat(path)
		testutil.FailErr(t, "find "+path, err)
	}
	assertFileOrigins(t, f, map[string]string{"locked/page.txt": pageURL, "@scratch/moved.txt": pageURL})
}

func assertFileOrigins(t *testing.T, f *programtest.Fixture, want map[string]string) {
	t.Helper()
	custody, err := sessionstore.NewSQL(f.Database).Evidence.ExternalCustody(t.Context(), f.Session, f.Dir)
	testutil.FailErr(t, "read the origins", err)
	for path, origin := range want {
		if urls := slices.Sorted(slices.Values(custody(path))); strings.Join(urls, " ") != origin {
			t.Errorf("origin of %s = %v, want %q", path, urls, origin)
		}
	}
}

type unreadableOrigins struct{ command.ProgramProvenance }

var errOriginsUnreadable = errors.New("origins cannot be read")

func (unreadableOrigins) ExternalCustody(context.Context, string, string) (evidence.CustodyLookup, error) {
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
