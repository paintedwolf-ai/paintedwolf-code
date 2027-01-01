//go:build darwin || linux

package toolhost

import (
	"archive/zip"
	"bytes"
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
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/testdbseed"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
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
	attachDurableRoot(t, f)
	fillOriginFixture(t, f)
	return f
}

func fillOriginFixture(t *testing.T, f *programtest.Fixture) {
	t.Helper()
	for _, dir := range []string{"sub", "shelf", "repo"} {
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(f.Dir, dir), 0o700))
	}
	for _, name := range []string{"page.txt", "other.txt", "local.txt", "sub/page.txt", "repo/code.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("words of "+name+"\n"), 0o600))
	}
	recordOrigin(t, f, "page.txt", pageURL, false)
	recordOrigin(t, f, "other.txt", otherURL, false)
	recordOrigin(t, f, "repo", repoURL, true)
}

// startOriginRepository makes the project a repository that holds its local files.
func startOriginRepository(t *testing.T, f *programtest.Fixture) {
	t.Helper()
	gittest.Init(t, f.Dir)
	gittest.Run(t, f.Dir, "config", "user.name", "Test")
	gittest.Run(t, f.Dir, "config", "user.email", "test@example.com")
	gittest.Run(t, f.Dir, "add", "local.txt", "sub/page.txt")
	gittest.Run(t, f.Dir, "commit", "-q", "-m", "start")
}

// originFile names a file of the project's folder or of the session's own.
func originFile(f *programtest.Fixture, path string) evidence.OriginFile {
	if strings.HasPrefix(path, "@scratch") {
		return evidence.FileInSession(f.Session, path, "")
	}
	return evidence.FileInRoot("r1", path)
}

// recordOrigin leaves what an earlier download, or for a folder a clone, recorded.
func recordOrigin(t *testing.T, f *programtest.Fixture, path, url string, folder bool) {
	t.Helper()
	_, err := sessionstore.NewSQL(f.Database).Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{
		SessionID: f.Session, ChatSessionID: f.Session,
	}, evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: originFile(f, path), Folder: folder, URLs: []string{url}}}})
	testutil.FailErr(t, "record the origin of "+path, err)
}

// A file's origin follows the file however the command names its place and
// whichever tool moves it, as far as an operation comes. A file that appears in
// a folder from outside has the folder's origin, and one that appears where such
// a folder was has none. Each line of a source is a command of its own.
func TestCopiedMovedAndRemovedFilesHaveTheRightOrigin(t *testing.T) {
	type origins map[string]string
	const local = ""
	for source, want := range map[string]struct {
		status  int
		origins origins
	}{
		`cp page.txt shelf; cd shelf; cp page.txt copy.txt`:  {0, origins{"shelf/copy.txt": pageURL, "copy.txt": local}},
		`cd sub; mv page.txt other.txt`:                      {0, origins{"page.txt": pageURL, "sub/other.txt": local, "other.txt": otherURL}},
		`cd sub; rm page.txt`:                                {0, origins{"page.txt": pageURL}},
		`ln -s page.txt link; cp link copy.txt`:              {0, origins{"copy.txt": pageURL}},
		`git init -q; git add .; git mv page.txt moved.txt`:  {0, origins{"page.txt": local, "moved.txt": pageURL}},
		`cp -n local.txt page.txt`:                           {0, origins{"page.txt": pageURL}},
		`rm -r repo`:                                         {0, origins{"repo": local, "repo/code.txt": local, "repo/new.txt": local}},
		`rm repo/code.txt`:                                   {0, origins{"repo/code.txt": local, "repo/new.txt": repoURL}},
		`mv repo moved`:                                      {0, origins{"repo/new.txt": local, "moved/code.txt": repoURL}},
		"rm -r repo\nmkdir repo; cp page.txt local.txt repo": {0, origins{"repo/page.txt": pageURL, "repo/local.txt": local, "repo/new.txt": local}},
		"mv repo shelf\nmv shelf rack":                       {0, origins{"repo/code.txt": local, "shelf/repo/code.txt": local, "rack/repo/code.txt": repoURL, "rack/new.txt": local}},
		"cp -r sub repo\nmv repo rack":                       {0, origins{"rack/code.txt": repoURL, "rack/sub/page.txt": local, "rack/sub/new.txt": local}},
		`cp page.txt missing.txt shelf`:                      {1, origins{"shelf/page.txt": pageURL, "shelf/missing.txt": local}},
		`mv missing.txt page.txt shelf`:                      {1, origins{"page.txt": local, "shelf/page.txt": pageURL, "shelf/missing.txt": local}},
		`mv page.txt sub/page.txt/inside`:                    {1, origins{"page.txt": pageURL, "sub/page.txt": local}},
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

func TestNativeWritersPreserveOriginsAcrossTheirPublicationPaths(t *testing.T) {
	for script, want := range map[string]map[string]string{
		`tee new.txt < page.txt`:                   {"new.txt": pageURL},
		`cat page.txt | tee a.txt b.txt`:           {"a.txt": pageURL, "b.txt": pageURL},
		`tee -a other.txt < page.txt`:              {"other.txt": otherURL + " " + pageURL},
		`tee page.txt < local.txt`:                 {"page.txt": ""},
		`sort -o sorted.txt page.txt`:              {"sorted.txt": pageURL},
		`uniq page.txt unique.txt`:                 {"unique.txt": pageURL},
		`cp page.txt repo/extra; cp -r repo shelf`: {"shelf/repo/extra": pageURL, "shelf/repo/code.txt": repoURL},
	} {
		t.Run(script, func(t *testing.T) {
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), script)
			testutil.FailErr(t, "write native destinations", err)
			if out := decodeProgramOutcome(t, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			for path := range want {
				if data, err := os.ReadFile(filepath.Join(f.Dir, path)); err != nil || len(data) == 0 {
					t.Fatalf("read %s: %d bytes, %v", path, len(data), err)
				}
			}
			assertFileOrigins(t, f, want)
		})
	}
}

// What an archive is made from gives it its origin, and what is unpacked has
// the origin of the archive, also when the archive breaks off.
func TestArchivesCarryTheOriginOfTheirFiles(t *testing.T) {
	const both = otherURL + " " + pageURL
	for source, want := range map[string]map[string]string{
		`tar -cf a.tar page.txt local.txt; mkdir out; tar -xf a.tar -C out`: {"a.tar": pageURL, "out/page.txt": pageURL, "out/local.txt": pageURL},
		`zip -q a.zip page.txt other.txt; unzip -q a.zip -d out`:            {"a.zip": both, "out/page.txt": both},
		`gzip page.txt`:                                                                                             {"page.txt": "", "page.txt.gz": pageURL},
		`gzip page.txt; gunzip page.txt.gz`:                                                                         {"page.txt": pageURL, "page.txt.gz": ""},
		`tar -cf a.tar local.txt; mkdir out; tar -xf a.tar -C out`:                                                  {"a.tar": "", "out/local.txt": ""},
		`tar -cf a.tar page.txt; tar -cf a.tar local.txt`:                                                           {"a.tar": ""},
		`tar -cf a.tar local.txt; mv page.txt local.txt; tar -xf a.tar`:                                             {"local.txt": ""},
		`mkdir empty; tar -cf page.txt empty`:                                                                       {"page.txt": ""},
		`tar -cf page.txt local.txt; tar -cf repo/code.txt local.txt`:                                               {"page.txt": "", "repo/code.txt": "", "repo/new.txt": repoURL},
		"mkdir empty; tar -cf page.txt empty\ncp page.txt copy.txt":                                                 {"copy.txt": ""},
		"tar -cf a.tar page.txt local.txt; mkdir out\ntar -xf a.tar -C out":                                         {"out/page.txt": pageURL, "out/local.txt": pageURL},
		"cp page.txt local.txt shelf; tar -cf a.tar shelf; rm -r shelf\ntar -xf a.tar\nmv shelf rack":               {"shelf/page.txt": "", "rack/page.txt": pageURL, "rack/local.txt": pageURL, "rack/new.txt": ""},
		`cp page.txt other.txt shelf; tar -cf a.tar local.txt; tar -xf a.tar -C repo; cp repo/local.txt copy.txt`:   {"shelf/page.txt": pageURL, "shelf/other.txt": otherURL, "repo/local.txt": "", "repo/code.txt": repoURL, "copy.txt": ""},
		`tar -cf a.tar sub; tar -xf a.tar -C repo; cp page.txt repo/sub`:                                            {"repo/sub/new.txt": repoURL, "repo/sub/page.txt": pageURL, "repo/code.txt": repoURL},
		`zip -q a.zip page.txt; unzip -q a.zip -d out/deep; cp local.txt out`:                                       {"out/new.txt": "", "out/deep/new.txt": "", "out/deep/page.txt": pageURL, "out/local.txt": ""},
		`mkdir empty; tar -cf e.tar empty; rm -r empty; tar -xf e.tar`:                                              {"empty/new.txt": ""},
		`tar -cf a.tar page.txt other.txt; head -c 1600 a.tar > cut.tar; mkdir out; tar -xf cut.tar -C out || true`: {"cut.tar": both, "out/page.txt": both},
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

func TestEmptyDownloadedArchiveLeavesDestinationLocal(t *testing.T) {
	f := originFixture(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	testutil.FailErr(t, "close empty zip", zw.Close())
	testutil.FailErr(t, "write empty.zip", os.WriteFile(filepath.Join(f.Dir, "empty.zip"), buf.Bytes(), 0o600))
	recordOrigin(t, f, "empty.zip", pageURL, false)

	raw, err := f.Call(t, t.Context(), `unzip -q empty.zip -d out/deep`)
	testutil.FailErr(t, "unzip empty.zip", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("unzip empty.zip: status %d, stderr %q", out.Status, out.Stderr)
	}
	assertFileOrigins(t, f, map[string]string{
		"out/notes.txt":      "",
		"out/deep/notes.txt": "",
	})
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

// What a copy brought before it stopped has its origin, and what it did not
// touch keeps one.
func TestACopyThatStopsLeavesTheRightOrigins(t *testing.T) {
	f := originFixture(t)
	runOriginCommand(t, f, `mkdir repo/keep; cp page.txt repo/keep; cp local.txt repo`, false)
	testutil.FailErr(t, "write an unreadable file", os.WriteFile(filepath.Join(f.Dir, "repo", "closed.txt"), nil, 0))
	runOriginCommand(t, f, `cp -r repo twin`, true)
	want := map[string]string{"repo/code.txt": repoURL, "repo/local.txt": "", "repo/keep/page.txt": pageURL}
	for path, origin := range maps.Clone(want) {
		copied := "twin" + strings.TrimPrefix(path, "repo")
		if _, err := os.Stat(filepath.Join(f.Dir, copied)); err == nil {
			want[copied] = origin
		}
	}
	assertFileOrigins(t, f, want)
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

// The project itself can be the folder that a clone filled.
func TestAProjectFilledFromOutsideGivesItsFilesTheirOrigin(t *testing.T) {
	f := originFixture(t)
	recordOrigin(t, f, ".", repoURL, true)
	runOriginCommand(t, f, `cp sub/page.txt "$scratch"; echo own > sub/own.txt; echo own > "$scratch/own.txt"`, false)
	assertFileOrigins(t, f, map[string]string{
		"local.txt": repoURL, "sub/page.txt": repoURL, "@scratch/page.txt": repoURL, "sub/own.txt": "", "@scratch/own.txt": "",
	})
}

// The object store has the origins of every file whose content was put in it,
// and what Git takes from it has these. That holds for each work tree of the
// repository, and in a later command.
func TestContentKeepsItsOriginThroughTheObjectStore(t *testing.T) {
	t.Parallel()
	const local = ""
	for source, want := range map[string]map[string]string{
		`git add page.txt; echo edited > page.txt; git restore page.txt`:                       {"page.txt": pageURL},
		"git add page.txt\necho edited > page.txt\ngit restore page.txt":                       {"page.txt": pageURL},
		"git add other.txt; echo edited >> local.txt\ngit restore local.txt":                   {"local.txt": otherURL},
		"cat page.txt >> local.txt\ngit restore local.txt":                                     {"local.txt": local},
		"cat page.txt >> local.txt; git commit -qa -m page\ngit show HEAD:local.txt > new.txt": {"new.txt": pageURL},
		"cat page.txt >> local.txt; git stash -q\ngit stash pop -q":                            {"local.txt": pageURL},
		"cat page.txt >> local.txt; git commit -qa -m page; git worktree add \"$scratch/new\"\necho edited > \"$scratch/new/local.txt\"; git -C \"$scratch/new\" restore local.txt": {"@scratch/new/local.txt": pageURL, "@scratch/new/sub/page.txt": pageURL},
		"cat page.txt >> local.txt; git commit -qa -m page; git checkout -q --detach HEAD^":                                                                                         {"local.txt": pageURL},
		`git worktree add "$scratch/new"`: {"@scratch/new/local.txt": local},
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := originFixture(t)
			startOriginRepository(t, f)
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

// A file that Git filled before it failed has the store's origin too.
func TestAFileRestoredBeforeAFailureHasTheOriginOfTheStore(t *testing.T) {
	f := originFixture(t)
	raw, err := f.Call(t, t.Context(), `cp local.txt shelf; git init -q; git add local.txt shelf/local.txt`)
	testutil.FailErr(t, "fill the store", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
	}
	recordOrigin(t, f, ".git", repoURL, true)
	for _, path := range []string{"local.txt", "shelf/local.txt"} {
		testutil.FailErr(t, "edit "+path, os.WriteFile(filepath.Join(f.Dir, path), []byte("edited\n"), 0o600))
	}
	locked := filepath.Join(f.Dir, "shelf")
	testutil.FailErr(t, "lock the folder", os.Chmod(locked, 0o500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	raw, err = f.Call(t, t.Context(), `git restore local.txt shelf/local.txt`)
	if err == nil && decodeProgramOutcome(t, raw).Status == 0 {
		t.Fatal("the operation did not fail")
	}
	content, err := os.ReadFile(filepath.Join(f.Dir, "local.txt"))
	testutil.FailErr(t, "read the restored file", err)
	if string(content) == "edited\n" {
		t.Fatal("no file was restored before the failure")
	}
	assertFileOrigins(t, f, map[string]string{"local.txt": repoURL, "shelf/local.txt": ""})
}

// unsettledEffects fails after each file change is made.
type unsettledEffects struct{ sourceeffect.Journal }

type unsettledEffect struct{ sourceeffect.Pending }

func (j unsettledEffects) PrepareEffect(ctx context.Context, plan sourceeffect.Plan) (sourceeffect.Pending, error) {
	pending, err := j.Journal.PrepareEffect(ctx, plan)
	return unsettledEffect{pending}, err
}

func (p unsettledEffect) Finish(ctx context.Context, pub *fseffect.PublicationState, err error) error {
	return errors.Join(p.Pending.Finish(ctx, pub, err), errors.New("the change was not recorded"))
}

// An operation that fails after its file is in place has given it an origin.
func TestAFileThatIsThereHasItsOriginWhenTheOperationFails(t *testing.T) {
	for source, want := range map[string]map[string]string{
		`cp page.txt new.txt`:       {"page.txt": pageURL, "new.txt": pageURL},
		`mv page.txt new.txt`:       {"page.txt": "", "new.txt": pageURL},
		`cat page.txt > new.txt`:    {"new.txt": pageURL},
		`cat local.txt > page.txt`:  {"page.txt": ""},
		`cat page.txt >> local.txt`: {"local.txt": pageURL},
		`tar -cf new.tar page.txt`:  {"new.tar": pageURL},
		`zip -q new.zip page.txt`:   {"new.zip": pageURL},
		`gzip page.txt`:             {"page.txt.gz": pageURL},
		`tar -xf old.tar`:           {"old.txt": pageURL},
		`unzip -q old.zip -d out`:   {"out/old.txt": pageURL},
	} {
		t.Run(source, func(t *testing.T) {
			f, journal, _, _ := composedMutationEntry(t)
			for _, name := range []string{"page.txt", "local.txt"} {
				testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("words of "+name+"\n"), 0o600))
			}
			recordOrigin(t, f, "page.txt", pageURL, false)
			raw, err := f.Call(t, t.Context(), `cp page.txt old.txt; tar -cf old.tar old.txt; zip -q old.zip old.txt; rm old.txt; mkdir out`)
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

// refusedEffects refuses each file change, while somebody else removes a file.
type refusedEffects struct {
	sourceeffect.Journal
	removed string
}

func (j refusedEffects) PrepareEffect(context.Context, sourceeffect.Plan) (sourceeffect.Pending, error) {
	return nil, errors.Join(errors.New("not approved"), os.Remove(j.removed))
}

// A move that is refused has moved nothing, also when its source is gone.
func TestARefusedMoveChangesNoOrigin(t *testing.T) {
	f, journal, _, _ := composedMutationEntry(t)
	fillOriginFixture(t, f)
	source := filepath.Join(f.Dir, "page.txt")
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.SourceMutations = refusedEffects{journal, source}
	}
	raw, err := f.Call(t, t.Context(), `mv page.txt new.txt`)
	if err == nil && settledProgramOutcome(t, f, raw).Status == 0 {
		t.Fatal("the move was not refused")
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the source is still there: %v", err)
	}
	assertFileOrigins(t, f, map[string]string{"page.txt": pageURL, "new.txt": ""})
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
	// Other programs see both the committed source and the pending destination.
	assertFileOrigins(t, f, map[string]string{"repo/code.txt": repoURL, "moved/code.txt": repoURL})
	keys, err := f.Runtime.Provenance.ListRecoverableProgramPublications(t.Context(), "", 2)
	testutil.FailErr(t, "find interrupted publication", err)
	if len(keys) != 1 || keys[0].State != "staged" {
		t.Fatalf("pending publications = %v, want one staged move", keys)
	}
	before, err := f.Runtime.Provenance.ExternalCustody(t.Context(), f.Session, keys[0].ProgramID)
	testutil.FailErr(t, "read origins excluding pending move", err)
	if before.Of(originFile(f, "moved/code.txt"), nil).Held || !slices.Equal(before.Of(originFile(f, "repo/code.txt"), nil).URLs, []string{repoURL}) {
		t.Fatal("move already visible without the staged publication")
	}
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

// Stopping in staging after unpacking an archive leaves a durable pre-extraction
// fallback so reopening with only the database and files still knows the origin.
func TestArchiveStopInStagingReopensWithDatabaseAndFilesOnly(t *testing.T) {
	ctx := t.Context()
	f := originFixture(t)
	raw, err := f.Call(t, ctx, `tar -cf bundle.tar page.txt`)
	testutil.FailErr(t, "pack downloaded archive", err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("pack archive status %d, stderr %q", out.Status, out.Stderr)
	}

	_, err = f.Database.ExecContext(ctx, `CREATE TRIGGER stop_in_staging BEFORE UPDATE ON invocation_program_publications
		WHEN NEW.state = 'staged'
		BEGIN SELECT RAISE(ABORT, 'stopped in staging'); END`)
	testutil.FailErr(t, "install staging stop trigger", err)

	if _, err := f.Call(t, ctx, `tar -xf bundle.tar -C out`); err == nil {
		t.Fatal("unpack did not stop in staging")
	}
	if _, err := os.Stat(filepath.Join(f.Dir, "out", "page.txt")); err != nil {
		t.Fatalf("unpacked file missing on disk after staging stop: %v", err)
	}

	_, err = f.Database.ExecContext(ctx, `DROP TRIGGER stop_in_staging`)
	testutil.FailErr(t, "drop trigger", err)

	// Reopen with only the database and the files on disk (fresh runtime, no in-memory origin list).
	restarted := &command.ProgramRuntime{
		Recorder:   f.Recorder,
		Provenance: sessionstore.NewSQL(f.Database).Evidence,
		Blobs:      f.Runtime.Blobs,
	}
	testutil.FailErr(t, "recover after stop in staging", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
		return f.OutputDir, nil
	}))
	assertFileOrigins(t, f, map[string]string{"out/page.txt": pageURL})
}

func assertFileOrigins(t *testing.T, f *programtest.Fixture, want map[string]string) {
	t.Helper()
	custody, err := sessionstore.NewSQL(f.Database).Evidence.ExternalCustody(t.Context(), f.Session, "")
	testutil.FailErr(t, "read the origins", err)
	for path, origin := range want {
		if urls := slices.Sorted(slices.Values(custody.Of(originFile(f, path), nil).URLs)); strings.Join(urls, " ") != origin {
			t.Errorf("origin of %s = %v, want %q", path, urls, origin)
		}
	}
}

type unreadableOrigins struct{ command.ProgramProvenance }

var errOriginsUnreadable = errors.New("origins cannot be read")

func (unreadableOrigins) ExternalCustody(context.Context, string, string) (evidence.RecordedOrigins, error) {
	return nil, errOriginsUnreadable
}

func (unreadableOrigins) EvidenceVersion(context.Context, string, string) (evidence.CustodyVersion, error) {
	return evidence.CustodyVersion{}, errOriginsUnreadable
}

func TestFilesOfUnreadableOriginCanStillBeRead(t *testing.T) {
	f := originFixture(t)
	spy := &provenanceCapture{ProgramProvenance: unreadableOrigins{f.Runtime.Provenance}}
	f.Runtime.Provenance = spy
	for _, tc := range []struct {
		script, want string
		outside      bool
	}{
		{"cat local.txt", "words of local.txt\n", true},
		{"cat < page.txt | cat", "words of page.txt\n", true},
		{"printf local", "local", false},
	} {
		spy.staged = nil
		out := callComposedProgram(t, f, tc.script)
		if out.Status != 0 || out.Stdout != tc.want {
			t.Fatalf("%s: status %d stdout %q stderr %q", tc.script, out.Status, out.Stdout, out.Stderr)
		}
		if len(spy.staged) != 1 || spy.staged[0].UntrustedContent != tc.outside || len(spy.staged[0].ObservedURLs) != 0 {
			t.Fatalf("%s: recorded %+v, want outside=%t without a known address", tc.script, spy.staged, tc.outside)
		}
	}
}

// Without the origin of the source, no file appears or changes, and the agent
// reads why.
func TestFilesOfUnreadableOriginStayAsTheyAre(t *testing.T) {
	t.Parallel()
	for _, source := range []string{
		`tee other.txt < page.txt`, `sort -o other.txt page.txt`, `cat page.txt > other.txt`,
		`cp page.txt copy.txt`, `mv page.txt copy.txt`, `tar -cf other.txt page.txt`, `zip -q new.zip page.txt`, `gzip page.txt`,
		`tar -xf a.tar -C shelf`, `unzip -q a.zip -d out`, `gunzip a.gz`, `git checkout -q -- page.txt`,
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := originFixture(t)
			raw, err := f.Call(t, t.Context(), `tar -cf a.tar page.txt; zip -q a.zip page.txt; gzip -c page.txt > a.gz; git init -q; git add page.txt; cp local.txt page.txt`)
			testutil.FailErr(t, "make the archives", err)
			if out := decodeProgramOutcome(t, raw); out.Status != 0 {
				t.Fatalf("status %d, stderr %q", out.Status, out.Stderr)
			}
			before := projectFiles(t, f.Dir)
			f.Runtime.Provenance = unreadableOrigins{f.Runtime.Provenance}
			raw, err = f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run the command", err)
			if refusal := decodeProgramOutcome(t, raw).Refusal; refusal == nil || refusal.Code != policycode.FileOriginUnreadable.String() {
				t.Errorf("not refused for the unreadable origin: %+v", refusal)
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

func assertFileExternalContent(t *testing.T, f *programtest.Fixture, want map[string]evidence.ExternalContent) {
	t.Helper()
	custody, err := sessionstore.NewSQL(f.Database).Evidence.ExternalCustody(t.Context(), f.Session, "")
	testutil.FailErr(t, "read the origins", err)
	for path, expected := range want {
		got := custody.Of(originFile(f, path), nil)
		gotURLs := slices.Sorted(slices.Values(got.URLs))
		wantURLs := slices.Sorted(slices.Values(expected.URLs))
		if got.Held != expected.Held || !slices.Equal(gotURLs, wantURLs) {
			t.Errorf("external content of %s = %+v, want %+v", path, got, expected)
		}
	}
}

// Through the real operands of mv and cp, files and folders carrying outside
// content keep their mark both with a known address and without one, including
// files written before a later operand fails.
func TestMoveAndCopyRealOperandsPreserveExternalContentWithAndWithoutURL(t *testing.T) {
	for _, variant := range []struct {
		name    string
		content evidence.ExternalContent
	}{
		{name: "with_url", content: evidence.ExternalContent{Held: true, URLs: []string{pageURL}}},
		{name: "without_url", content: evidence.ExternalContent{Held: true}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			seed := func(t *testing.T) *programtest.Fixture {
				t.Helper()
				f := originFixture(t)
				testutil.FailErr(t, "mkdir marked", os.Mkdir(filepath.Join(f.Dir, "marked"), 0o700))
				testutil.FailErr(t, "write marked/ext.txt", os.WriteFile(filepath.Join(f.Dir, "marked", "ext.txt"), []byte("ext\n"), 0o600))
				testutil.FailErr(t, "write marked/clean.txt", os.WriteFile(filepath.Join(f.Dir, "marked", "clean.txt"), []byte("clean\n"), 0o600))
				testutil.FailErr(t, "write src.txt", os.WriteFile(filepath.Join(f.Dir, "src.txt"), []byte("src\n"), 0o600))
				_, err := sessionstore.NewSQL(f.Database).Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{
					SessionID: f.Session, ChatSessionID: f.Session,
				}, evidence.ProgramHTTPProvenance{
					Origins: []evidence.FileOrigin{
						{File: originFile(f, "src.txt"), External: variant.content.Held, URLs: variant.content.URLs},
						{File: originFile(f, "marked/ext.txt"), External: variant.content.Held, URLs: variant.content.URLs},
					},
				})
				testutil.FailErr(t, "record origins", err)
				return f
			}

			local := evidence.ExternalContent{}
			marked := variant.content

			for _, tc := range []struct {
				name       string
				command    string
				wantStatus int
				want       map[string]evidence.ExternalContent
			}{
				{
					name:    "mv_file_to_file",
					command: `mv src.txt moved.txt`,
					want:    map[string]evidence.ExternalContent{"moved.txt": marked, "src.txt": local},
				},
				{
					name:    "cp_file_to_file",
					command: `cp src.txt copied.txt`,
					want:    map[string]evidence.ExternalContent{"copied.txt": marked, "src.txt": marked},
				},
				{
					name:    "mv_file_into_folder",
					command: `mv src.txt shelf`,
					want:    map[string]evidence.ExternalContent{"shelf/src.txt": marked, "src.txt": local, "shelf": local},
				},
				{
					name:    "cp_file_into_folder",
					command: `cp src.txt shelf`,
					want:    map[string]evidence.ExternalContent{"shelf/src.txt": marked, "src.txt": marked, "shelf": local},
				},
				{
					name:    "mv_folder_with_marked_files",
					command: `mv marked moved_dir`,
					want: map[string]evidence.ExternalContent{
						"moved_dir/ext.txt":   marked,
						"moved_dir/clean.txt": local,
						"marked/ext.txt":      local,
					},
				},
				{
					name:    "cp_folder_with_marked_files",
					command: `cp -r marked copied_dir`,
					want: map[string]evidence.ExternalContent{
						"copied_dir/ext.txt":   marked,
						"copied_dir/clean.txt": local,
						"marked/ext.txt":       marked,
					},
				},
				{
					name:       "mv_multi_operand_partial_failure",
					command:    `mv src.txt missing.txt shelf`,
					wantStatus: 1,
					want:       map[string]evidence.ExternalContent{"shelf/src.txt": marked, "src.txt": local},
				},
				{
					name:       "cp_multi_operand_partial_failure",
					command:    `cp src.txt missing.txt shelf`,
					wantStatus: 1,
					want:       map[string]evidence.ExternalContent{"shelf/src.txt": marked, "src.txt": marked},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := seed(t)
					raw, err := f.Call(t, t.Context(), tc.command)
					testutil.FailErr(t, "run "+tc.command, err)
					out := decodeProgramOutcome(t, raw)
					if out.Status != tc.wantStatus {
						t.Fatalf("%s: status = %d, want %d (stderr=%q)", tc.command, out.Status, tc.wantStatus, out.Stderr)
					}
					assertFileExternalContent(t, f, tc.want)
				})
			}
		})
	}
}

// A worker in one folder of the project and its chat in another hold the same
// files under other names, also when both work in a linked checkout. What the
// worker writes is external for the chat where it was written, and what the chat
// recorded is found by the worker where it is.
func TestAWorkerAndItsChatNameTheSameFileInEveryFolder(t *testing.T) {
	for _, linked := range []bool{false, true} {
		name := map[bool]string{false: "project", true: "linked checkout"}[linked]
		t.Run(name, func(t *testing.T) {
			gittestsetup.Enable()
			f := newComposedProgramFixture(t)
			base, err := filepath.EvalSymlinks(f.Dir)
			testutil.FailErr(t, "resolve the project", err)
			repo := filepath.Join(base, "repo")
			var refs []projectroot.RootRef
			for _, folder := range []string{"app", "vendor"} {
				dir := filepath.Join(repo, folder)
				testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o700))
				for _, file := range []string{"page.txt", "notes.txt"} {
					testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, file), []byte("words of "+folder+"\n"), 0o600))
				}
				id := testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, folder, dir)
				refs = append(refs, projectroot.RootRef{ID: id, Label: folder, Path: dir, IsPrimary: folder == "app"})
			}
			gittest.Init(t, repo)
			gittest.Run(t, repo, "config", "user.name", "Test")
			gittest.Run(t, repo, "config", "user.email", "test@example.com")
			gittest.Run(t, repo, "add", ".")
			gittest.Run(t, repo, "commit", "-q", "-m", "start")
			if linked {
				tree := filepath.Join(base, "linked")
				gittest.Run(t, repo, "worktree", "add", "-q", "-b", "linked", tree)
				refs = project.SubstituteWorktreeRoots(refs, project.Binding{Toplevel: repo, WorktreePath: tree})
				if len(refs) != 2 || refs[1].Path != filepath.Join(tree, "vendor") {
					t.Fatalf("folders in the linked checkout = %+v", refs)
				}
			}
			vendor := refs[1].Path

			sessions := sessionstore.NewSQL(f.Database)
			chat, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create chat", err)
			worker, err := sessions.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "create worker", err)
			_, err = f.Database.ExecContext(t.Context(), `UPDATE sessions SET workspace_root_id = 'vendor' WHERE id = ?`, worker.ID)
			testutil.FailErr(t, "move the worker to its folder", err)
			for session, file := range map[string]evidence.OriginFile{worker.ID: evidence.FileInRoot("vendor", "page.txt"), chat.ID: evidence.FileInRoot("app", "notes.txt")} {
				_, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: session}, evidence.ProgramHTTPProvenance{
					Origins: []evidence.FileOrigin{{File: file, External: true, URLs: []string{pageURL}}},
				})
				testutil.FailErr(t, "record a download", err)
			}

			f.Session = worker.ID
			testdbseed.InsertWorkflowRun(t, f.Database, "worker-run", worker.ID, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "give the worker its progress", f.ReplaceProgress(progress.RowSpec{Label: "Save the pages", State: progress.ProgressStatePending}))
			f.Configure = func(tc *tools.ToolContext) {
				tc.Source.Roots, tc.Source.ActiveRootID = refs, "vendor"
				tc.Identity.ParentSessionID, tc.Identity.RootSessionID = chat.ID, chat.ID
			}
			runOriginCommand(t, f, `cp page.txt fetched.txt; cp notes.txt own.txt; cp ../app/notes.txt chats.txt`, false)
			for _, file := range []string{"fetched.txt", "own.txt", "chats.txt"} {
				_, err := os.Stat(filepath.Join(vendor, file))
				testutil.FailErr(t, "find what the worker wrote", err)
			}

			held, err := sessions.Evidence.ExternalCustody(t.Context(), chat.ID, "")
			testutil.FailErr(t, "read the chat's record", err)
			for _, file := range []string{"fetched.txt", "chats.txt", "own.txt"} {
				for _, folder := range []string{"app", "vendor"} {
					want := folder == "vendor" && file != "own.txt"
					if got := held.Of(evidence.FileInRoot(folder, file), nil).Held; got != want {
						t.Errorf("the chat finds %s in %s external: %v, want %v", file, folder, got, want)
					}
				}
			}
		})
	}
}
