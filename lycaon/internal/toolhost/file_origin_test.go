package toolhost

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/programtest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

const (
	pageURL  = "https://pages.example.test/spec"
	otherURL = "https://other.example.test/notes"
	repoURL  = "https://code.example.test/repo.git"
)

// originFixture has two project files from outside, page.txt and other.txt,
// and local.txt, beside the folders sub and shelf. sub/page.txt is local too.
// The folder repo came from outside as a whole.
func originFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	gittestsetup.Enable()
	f := newComposedProgramFixture(t)
	for _, dir := range []string{"sub", "shelf", "repo"} {
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(f.Dir, dir), 0o700))
	}
	for _, name := range []string{"page.txt", "other.txt", "local.txt", "sub/page.txt", "repo/code.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("words of "+name+"\n"), 0o600))
	}
	recordOrigin(t, f, "page.txt", pageURL, false)
	recordOrigin(t, f, "other.txt", otherURL, false)
	recordOrigin(t, f, "repo", repoURL, true)
	return f
}

// recordOrigin leaves what an earlier download, or for a folder a clone, recorded.
func recordOrigin(t *testing.T, f *programtest.Fixture, path, url string, folder bool) {
	t.Helper()
	_, err := sessionstore.NewSQL(f.Database).Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{
		SessionID: f.Session, ChatSessionID: f.Session, ProjectDir: f.Dir,
	}, evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{Path: path, Folder: folder, URLs: []string{url}}}})
	testutil.FailErr(t, "record the origin of "+path, err)
}

// A file's origin follows the file to the exact place where an operation puts
// it, however the command names that place and whichever tool moves the file.
// An operation that ends early is recorded as far as it came. Each line of a
// source is a command of its own.
func TestCopiedMovedAndRemovedFilesHaveTheRightOrigin(t *testing.T) {
	type origins map[string]string
	const local, both = "", otherURL + " " + pageURL
	for source, want := range map[string]struct {
		status  int
		origins origins
	}{
		`cp page.txt copy.txt`:                                                 {0, origins{"page.txt": pageURL, "copy.txt": pageURL}},
		`mv page.txt moved.txt`:                                                {0, origins{"page.txt": local, "moved.txt": pageURL}},
		`mv page.txt one.txt; mv one.txt two.txt`:                              {0, origins{"one.txt": local, "two.txt": pageURL}},
		`cp page.txt shelf`:                                                    {0, origins{"shelf/page.txt": pageURL}},
		`mv page.txt shelf/`:                                                   {0, origins{"page.txt": local, "shelf/page.txt": pageURL}},
		`cp page.txt local.txt shelf`:                                          {0, origins{"shelf/page.txt": pageURL, "shelf/local.txt": local}},
		`cp page.txt shelf; cd shelf; cp page.txt copy.txt`:                    {0, origins{"shelf/copy.txt": pageURL, "copy.txt": local}},
		`cd sub; mv page.txt other.txt`:                                        {0, origins{"page.txt": pageURL, "sub/other.txt": local, "other.txt": otherURL}},
		`cd sub; rm page.txt`:                                                  {0, origins{"page.txt": pageURL}},
		`ln -s page.txt link; cp link copy.txt`:                                {0, origins{"copy.txt": pageURL}},
		`mv page.txt "$scratch/moved.txt"`:                                     {0, origins{"page.txt": local, "@scratch/moved.txt": pageURL}},
		`git init -q; git add .; git mv page.txt moved.txt`:                    {0, origins{"page.txt": local, "moved.txt": pageURL}},
		`cp local.txt page.txt`:                                                {0, origins{"page.txt": local}},
		`mv page.txt other.txt`:                                                {0, origins{"page.txt": local, "other.txt": pageURL}},
		`mv local.txt other.txt`:                                               {0, origins{"other.txt": local}},
		`cp page.txt twice.txt; cp other.txt twice.txt`:                        {0, origins{"twice.txt": otherURL}},
		`cp -n local.txt page.txt`:                                             {0, origins{"page.txt": pageURL}},
		`rm page.txt; cp local.txt page.txt; cp page.txt new.txt`:              {0, origins{"page.txt": local, "new.txt": local}},
		`cp page.txt local.txt shelf; mv shelf rack`:                           {0, origins{"shelf/page.txt": local, "rack/page.txt": pageURL, "rack/local.txt": local}},
		`cp page.txt local.txt shelf; cp -r shelf rack`:                        {0, origins{"shelf/page.txt": pageURL, "rack/page.txt": pageURL, "rack/local.txt": local}},
		`cp page.txt local.txt shelf; mv shelf "$scratch"`:                     {0, origins{"shelf/page.txt": local, "@scratch/shelf/page.txt": pageURL, "@scratch/shelf/local.txt": local}},
		`mv page.txt shelf; rm -r shelf`:                                       {0, origins{"shelf/page.txt": local}},
		`cp page.txt other.txt shelf`:                                          {0, origins{"shelf/page.txt": pageURL, "shelf/other.txt": otherURL}},
		`cp page.txt other.txt shelf; cp -r repo twin`:                         {0, origins{"shelf/page.txt": pageURL, "shelf/other.txt": otherURL, "twin/code.txt": repoURL}},
		"cp page.txt other.txt shelf\nmv shelf rack":                           {0, origins{"shelf/page.txt": local, "rack/page.txt": pageURL, "rack/other.txt": otherURL}},
		"cp page.txt \"$scratch/kept.txt\"\ncp \"$scratch/kept.txt\" copy.txt": {0, origins{"copy.txt": pageURL}},
		`cat repo/code.txt > copy.txt`:                                         {0, origins{"copy.txt": repoURL}},
		`cat other.txt > page.txt`:                                             {0, origins{"page.txt": otherURL}},
		`cat local.txt > page.txt`:                                             {0, origins{"page.txt": local}},
		`: > page.txt`:                                                         {0, origins{"page.txt": local}},
		`{ cat page.txt; cat local.txt; } > copy.txt`:                          {0, origins{"copy.txt": pageURL}},
		`{ cat local.txt; cat page.txt; } > other.txt`:                         {0, origins{"other.txt": pageURL}},
		`cat page.txt >> other.txt`:                                            {0, origins{"other.txt": both}},
		`cat local.txt >> page.txt`:                                            {0, origins{"page.txt": pageURL}},
		"cat page.txt >> other.txt\ncat other.txt > copy.txt":                  {0, origins{"other.txt": both, "copy.txt": both}},
		`cat page.txt > other.txt; cat local.txt >> other.txt`:                 {0, origins{"other.txt": pageURL}},
		`rm -r repo`:       {0, origins{"repo": local, "repo/code.txt": local, "repo/new.txt": local}},
		`rm repo/code.txt`: {0, origins{"repo/code.txt": local, "repo/new.txt": repoURL}},
		`mv repo moved`:    {0, origins{"repo/new.txt": local, "moved/code.txt": repoURL}},
		`rm -r repo; mkdir repo; cp page.txt local.txt repo`:   {0, origins{"repo/page.txt": pageURL, "repo/local.txt": local, "repo/new.txt": local}},
		"rm -r repo\nmkdir repo; cp page.txt local.txt repo":   {0, origins{"repo/page.txt": pageURL, "repo/local.txt": local, "repo/new.txt": local}},
		`cp page.txt repo; rm -r repo`:                         {0, origins{"repo/page.txt": local}},
		"cp page.txt repo\nrm -r repo":                         {0, origins{"repo/page.txt": local}},
		`cp -r repo twin; cp local.txt twin`:                   {0, origins{"twin/code.txt": repoURL, "twin/local.txt": local}},
		"cp -r repo twin\ncp local.txt twin; cp -r twin third": {0, origins{"twin/code.txt": repoURL, "third/code.txt": repoURL, "third/local.txt": local}},
		`cp local.txt repo; cp -r repo twin`:                   {0, origins{"repo/local.txt": local, "twin/code.txt": repoURL, "twin/local.txt": local}},
		"cp local.txt repo\ncp -r repo twin":                   {0, origins{"repo/local.txt": local, "twin/code.txt": repoURL, "twin/local.txt": local}},
		"cp local.txt page.txt repo\nmv repo moved":            {0, origins{"repo/page.txt": local, "moved/code.txt": repoURL, "moved/page.txt": pageURL, "moved/local.txt": local}},
		"cp local.txt repo\nmv repo moved\nmv moved repo":      {0, origins{"moved/code.txt": local, "repo/code.txt": repoURL, "repo/local.txt": local}},
		`cp local.txt repo; mv repo moved; mv moved repo`:      {0, origins{"moved/code.txt": local, "repo/code.txt": repoURL, "repo/local.txt": local}},
		"mv repo shelf\nmv shelf rack":                         {0, origins{"repo/code.txt": local, "shelf/repo/code.txt": local, "rack/repo/code.txt": repoURL, "rack/new.txt": local}},
		`mv repo shelf; cp -r shelf rack`:                      {0, origins{"shelf/repo/code.txt": repoURL, "rack/repo/code.txt": repoURL, "rack/new.txt": local}},
		"cp -r sub repo\nmv repo rack":                         {0, origins{"rack/code.txt": repoURL, "rack/sub/page.txt": local, "rack/sub/new.txt": local}},
		`cp page.txt missing.txt shelf`:                        {1, origins{"shelf/page.txt": pageURL, "shelf/missing.txt": local}},
		`mv missing.txt page.txt shelf`:                        {1, origins{"page.txt": local, "shelf/page.txt": pageURL, "shelf/missing.txt": local}},
		`mv page.txt sub/page.txt/inside`:                      {1, origins{"page.txt": pageURL, "sub/page.txt": local}},
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			for line := range strings.SplitSeq(source, "\n") {
				raw, err := f.Call(t, t.Context(), line)
				testutil.FailErr(t, "run "+line, err)
				if out := decodeProgramOutcome(t, raw); (out.Status != 0) != (want.status != 0) {
					t.Fatalf("%s: status %d, stderr %q", line, out.Status, out.Stderr)
				}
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
		`gzip page.txt`:                                                                                           {"page.txt": "", "page.txt.gz": pageURL},
		`gzip page.txt; gunzip page.txt.gz`:                                                                       {"page.txt": pageURL, "page.txt.gz": ""},
		`tar cf a.tar local.txt; mkdir out; tar xf a.tar -C out`:                                                  {"a.tar": "", "out/local.txt": ""},
		`tar cf a.tar page.txt; tar cf a.tar local.txt`:                                                           {"a.tar": ""},
		`tar cf a.tar local.txt; mv page.txt local.txt; tar xf a.tar`:                                             {"local.txt": ""},
		`mkdir empty; tar cf page.txt empty`:                                                                      {"page.txt": ""},
		`tar cf page.txt local.txt; tar cf repo/code.txt local.txt`:                                               {"page.txt": "", "repo/code.txt": "", "repo/new.txt": repoURL},
		"mkdir empty; tar cf page.txt empty\ncp page.txt copy.txt":                                                {"copy.txt": ""},
		"tar cf a.tar page.txt local.txt; mkdir out\ntar xf a.tar -C out":                                         {"out/page.txt": pageURL, "out/local.txt": pageURL},
		"cp page.txt local.txt shelf; tar cf a.tar shelf; rm -r shelf\ntar xf a.tar\nmv shelf rack":               {"shelf/page.txt": "", "rack/page.txt": pageURL, "rack/local.txt": pageURL},
		`cp page.txt other.txt shelf; tar cf a.tar local.txt; tar xf a.tar -C repo; cp repo/local.txt copy.txt`:   {"shelf/page.txt": pageURL, "shelf/other.txt": otherURL, "repo/local.txt": "", "repo/code.txt": repoURL, "copy.txt": ""},
		`tar cf a.tar sub; tar xf a.tar -C repo; cp page.txt repo/sub`:                                            {"repo/sub/new.txt": "", "repo/sub/page.txt": pageURL, "repo/code.txt": repoURL},
		`zip -q a.zip page.txt; unzip -q a.zip -d out/deep; cp local.txt out`:                                     {"out/new.txt": pageURL, "out/deep/page.txt": pageURL, "out/local.txt": ""},
		`tar cf a.tar page.txt other.txt; head -c 1600 a.tar > cut.tar; mkdir out; tar xf cut.tar -C out || true`: {"cut.tar": both, "out/page.txt": both},
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			for line := range strings.SplitSeq(source, "\n") {
				raw, err := f.Call(t, t.Context(), line)
				testutil.FailErr(t, "run "+line, err)
				if out := decodeProgramOutcome(t, raw); out.Status != 0 {
					t.Fatalf("%s: status %d, stderr %q", line, out.Status, out.Stderr)
				}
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

// What stays when an operation stops half-way keeps its origin, and only what
// is gone or arrived changes.
func TestAFolderOperationThatStopsLeavesTheRightOrigins(t *testing.T) {
	const local = ""
	for source, want := range map[string]map[string]string{
		`rm -r repo`:      {"repo/keep/page.txt": pageURL, "repo/keep/new.txt": repoURL},
		`cp -r repo twin`: {"repo/code.txt": repoURL, "repo/keep/page.txt": pageURL, "twin/code.txt": repoURL, "twin/local.txt": local},
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), `mkdir repo/keep; cp page.txt repo/keep; cp local.txt repo`)
			testutil.FailErr(t, "fill the folder", err)
			if out := decodeProgramOutcome(t, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			keep := filepath.Join(f.Dir, "repo", "keep")
			unreadable := filepath.Join(f.Dir, "repo", "z.txt")
			testutil.FailErr(t, "write an unreadable file", os.WriteFile(unreadable, nil, 0))
			testutil.FailErr(t, "lock the folder", os.Chmod(keep, 0o500))
			t.Cleanup(func() { _ = os.Chmod(keep, 0o700) })
			raw, err = f.Call(t, t.Context(), source)
			if err == nil && decodeProgramOutcome(t, raw).Status == 0 {
				t.Fatal("the operation did not stop")
			}
			_, err = os.Stat(filepath.Join(keep, "page.txt"))
			testutil.FailErr(t, "find the file that stays", err)
			assertFileOrigins(t, f, want)
		})
	}
}

// A move reads nothing of what a folder holds, so neither its size nor a part
// that cannot be read stops it.
func TestAMovedFolderKeepsOriginsWithoutBeingRead(t *testing.T) {
	f := originFixture(t)
	raw, err := f.Call(t, t.Context(), `mkdir repo/keep; cp page.txt local.txt repo/keep`)
	testutil.FailErr(t, "fill the folder", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
	}
	testutil.FailErr(t, "close the folder", os.Chmod(filepath.Join(f.Dir, "repo", "keep"), 0))
	t.Cleanup(func() {
		for _, dir := range []string{"repo", "moved"} {
			_ = os.Chmod(filepath.Join(f.Dir, dir, "keep"), 0o700)
		}
	})
	raw, err = f.Call(t, t.Context(), `mv repo moved`)
	testutil.FailErr(t, "move the folder", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
	}
	assertFileOrigins(t, f, map[string]string{
		"repo/code.txt": "", "repo/keep/page.txt": "",
		"moved/code.txt": repoURL, "moved/keep/page.txt": pageURL, "moved/keep/local.txt": "", "moved/keep/new.txt": repoURL,
	})
}

// Git fills files from its store, whose content came from outside. That holds
// for the files it reached before it failed.
func TestARestoredFileHasTheOriginOfTheRepository(t *testing.T) {
	f := originFixture(t)
	raw, err := f.Call(t, t.Context(), `cp local.txt shelf; git init -q; git add local.txt sub/page.txt shelf/local.txt`)
	testutil.FailErr(t, "fill the store", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
	}
	recordOrigin(t, f, ".git", repoURL, true)
	for _, path := range []string{"local.txt", "sub/page.txt", "shelf/local.txt"} {
		testutil.FailErr(t, "edit "+path, os.WriteFile(filepath.Join(f.Dir, path), []byte("edited\n"), 0o600))
	}
	locked := filepath.Join(f.Dir, "shelf")
	testutil.FailErr(t, "lock the folder", os.Chmod(locked, 0o500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	for _, step := range []struct {
		source, path string
		fails        bool
	}{{`git restore sub/page.txt`, "sub/page.txt", false}, {`git restore local.txt shelf/local.txt`, "local.txt", true}} {
		raw, err := f.Call(t, t.Context(), step.source)
		if failed := err != nil || decodeProgramOutcome(t, raw).Status != 0; failed != step.fails {
			t.Fatalf("%s failed: %v, error %v, result %s", step.source, failed, err, raw)
		}
		content, err := os.ReadFile(filepath.Join(f.Dir, step.path))
		testutil.FailErr(t, "read "+step.path, err)
		if string(content) == "edited\n" {
			t.Fatalf("%s did not restore %s", step.source, step.path)
		}
		assertFileOrigins(t, f, map[string]string{step.path: repoURL})
	}
}

// unsettledEffects fails after each file change is made.
type unsettledEffects struct{ sourceeffect.Journal }

type unsettledEffect struct{ sourceeffect.Pending }

func (j unsettledEffects) PrepareEffect(ctx context.Context, plan sourceeffect.Plan) (sourceeffect.Pending, error) {
	pending, err := j.Journal.PrepareEffect(ctx, plan)
	return unsettledEffect{pending}, err
}

func (p unsettledEffect) Finish(ctx context.Context, err error) error {
	return errors.Join(p.Pending.Finish(ctx, err), errors.New("the change was not recorded"))
}

// An operation that fails after its file is in place has given it an origin.
func TestAFileThatIsThereHasItsOriginWhenTheOperationFails(t *testing.T) {
	for source, want := range map[string]map[string]string{
		`cp page.txt new.txt`:       {"page.txt": pageURL, "new.txt": pageURL},
		`mv page.txt new.txt`:       {"page.txt": "", "new.txt": pageURL},
		`cat page.txt > new.txt`:    {"new.txt": pageURL},
		`cat local.txt > page.txt`:  {"page.txt": ""},
		`cat page.txt >> local.txt`: {"local.txt": pageURL},
		`tar cf new.tar page.txt`:   {"new.tar": pageURL},
		`zip -q new.zip page.txt`:   {"new.zip": pageURL},
		`gzip page.txt`:             {"page.txt.gz": pageURL},
		`tar xf old.tar`:            {"old.txt": pageURL},
		`unzip -q old.zip -d out`:   {"out/old.txt": pageURL},
	} {
		t.Run(source, func(t *testing.T) {
			f, journal, _, _ := composedMutationEntry(t)
			for _, name := range []string{"page.txt", "local.txt"} {
				testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("words of "+name+"\n"), 0o600))
			}
			recordOrigin(t, f, "page.txt", pageURL, false)
			raw, err := f.Call(t, t.Context(), `cp page.txt old.txt; tar cf old.tar old.txt; zip -q old.zip old.txt; rm old.txt`)
			testutil.FailErr(t, "make the archives", err)
			if out := settledProgramOutcome(t, f, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			configure := f.Configure
			f.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				tc.Source.SourceMutations = unsettledEffects{journal}
			}
			raw, err = f.Call(t, t.Context(), source)
			if err == nil && settledProgramOutcome(t, f, raw).Status == 0 {
				t.Fatal("the operation did not fail")
			}
			assertFileOrigins(t, f, want)
		})
	}
}

type stoppedPublication struct{ command.ProgramProvenance }

func (stoppedPublication) CommitProgramPublication(context.Context, string, string) error {
	return errors.New("the host stopped")
}

// A command whose origins were staged when the host stopped has recorded them
// after the restart, for whole folders too.
func TestOriginsStagedBeforeARestartAreRecorded(t *testing.T) {
	f := originFixture(t)
	f.Runtime.Provenance = stoppedPublication{f.Runtime.Provenance}
	if _, err := f.Call(t, t.Context(), `mv repo moved; cp page.txt local.txt moved; mkdir repo; cp other.txt repo`); err == nil {
		t.Fatal("the host did not stop")
	}
	assertFileOrigins(t, f, map[string]string{"repo/code.txt": repoURL, "moved/code.txt": ""})
	f.Runtime.Provenance = sessionstore.NewSQL(f.Database).Evidence
	testutil.FailErr(t, "recover publications", f.Runtime.RecoverProgramPublications(t.Context(), func(context.Context, string) (string, error) { return f.OutputDir, nil }))
	want := map[string]string{"repo/new.txt": "", "repo/other.txt": otherURL, "moved/code.txt": repoURL, "moved/page.txt": pageURL, "moved/local.txt": ""}
	assertFileOrigins(t, f, want)
	raw, err := f.Call(t, t.Context(), `cat moved/code.txt > copy.txt`)
	testutil.FailErr(t, "read a moved file", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
	}
	assertFileOrigins(t, f, map[string]string{"copy.txt": repoURL})
}

func assertFileOrigins(t *testing.T, f *programtest.Fixture, want map[string]string) {
	t.Helper()
	custody, err := sessionstore.NewSQL(f.Database).Evidence.ExternalCustody(t.Context(), f.Session, f.Dir)
	testutil.FailErr(t, "read the origins", err)
	for path, origin := range want {
		if urls := slices.Sorted(slices.Values(custody.Of(path))); strings.Join(urls, " ") != origin {
			t.Errorf("origin of %s = %v, want %q", path, urls, origin)
		}
	}
}

type unreadableOrigins struct{ command.ProgramProvenance }

var errOriginsUnreadable = errors.New("origins cannot be read")

func (unreadableOrigins) ExternalCustody(context.Context, string, string) (evidence.RecordedOrigins, error) {
	return nil, errOriginsUnreadable
}

// Without the origin of the source, no file appears or changes.
func TestFilesOfUnreadableOriginStayAsTheyAre(t *testing.T) {
	for _, source := range []string{
		`cp page.txt copy.txt`, `mv page.txt copy.txt`, `tar cf other.txt page.txt`, `zip -q new.zip page.txt`, `gzip page.txt`,
		`tar xf a.tar -C shelf`, `unzip -q a.zip -d out`, `gunzip a.gz`, `git checkout -q -- page.txt`,
	} {
		t.Run(source, func(t *testing.T) {
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), `tar cf a.tar page.txt; zip -q a.zip page.txt; gzip -c page.txt > a.gz; git init -q; git add page.txt; cp local.txt page.txt`)
			testutil.FailErr(t, "make the archives", err)
			if out := decodeProgramOutcome(t, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			before := projectFiles(t, f.Dir)
			f.Runtime.Provenance = unreadableOrigins{f.Runtime.Provenance}
			if raw, err := f.Call(t, t.Context(), source); err == nil && decodeProgramOutcome(t, raw).Status == 0 {
				t.Error("the command went on")
			}
			if after := projectFiles(t, f.Dir); !maps.Equal(after, before) {
				t.Errorf("the project changed from %q to %q", before, after)
			}
		})
	}
}

// projectFiles is the content of every file by its path; a folder has none.
func projectFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	testutil.FailErr(t, "read the project", fs.WalkDir(os.DirFS(dir), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == ".git" {
			return fs.SkipDir
		}
		if entry.IsDir() {
			files[path] = ""
			return nil
		}
		content, err := os.ReadFile(filepath.Join(dir, path))
		files[path] = string(content)
		return err
	}))
	return files
}
