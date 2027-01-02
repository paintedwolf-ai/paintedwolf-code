//go:build integration

package git

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func lockFile(t *testing.T, dir, path string) {
	t.Helper()
	testutil.FailErr(t, "lock "+path, os.Chmod(filepath.Join(dir, path), 0))
}

// Absence is an answer. A reference or object that is there and cannot be read is
// an error, whoever asks.
func TestResolveOptionalObjectTellsAbsentFromUnreadable(t *testing.T) {
	t.Parallel()
	const missing = "1111111111111111111111111111111111111111"
	tables := func(t *testing.T) string {
		dir := t.TempDir()
		gittest.Run(t, dir, "init", "--ref-format=reftable")
		operationWrite(t, dir, "shared.txt", "base\n")
		operationWrite(t, dir, "unrelated.txt", "original\n")
		gittest.CommitAll(t, dir, "Initial")
		return dir
	}
	object := func(t *testing.T, dir, selector string) string {
		oid := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", selector))
		return filepath.Join(".git", "objects", oid[:2], oid[2:])
	}
	cases := map[string]struct {
		repository func(t *testing.T) string
		prepare    func(t *testing.T, dir string)
		selector   string
		// want is a revision, "" for what is absent.
		want string
		fail bool
	}{
		"no stash": {selector: "refs/stash"},
		"packed branch": {selector: "refs/heads/main", want: "main", prepare: func(t *testing.T, dir string) {
			gittest.Run(t, dir, "pack-refs", "--all")
		}},
		"bare repository": {selector: "main", want: "main", repository: func(t *testing.T) string {
			dir := t.TempDir()
			gittest.Run(t, dir, "clone", "--bare", operationFixture(t), ".")
			return dir
		}},
		"unresolved common directory": {selector: "main", fail: true, prepare: func(t *testing.T, dir string) {
			operationWrite(t, dir, ".git/commondir", "missing-directory\n")
		}},
		"unreadable branch": {selector: "refs/heads/main", fail: true, prepare: func(t *testing.T, dir string) {
			lockFile(t, dir, ".git/refs/heads/main")
		}},
		"damaged branch": {selector: "refs/heads/main", fail: true, prepare: func(t *testing.T, dir string) {
			operationWrite(t, dir, ".git/refs/heads/main", "damaged\n")
		}},
		"damaged branch over a packed one": {selector: "refs/heads/main", fail: true, prepare: func(t *testing.T, dir string) {
			gittest.Run(t, dir, "pack-refs", "--all")
			operationWrite(t, dir, ".git/refs/heads/main", "damaged\n")
		}},
		"damaged packed references": {selector: "refs/heads/other", fail: true, prepare: func(t *testing.T, dir string) {
			gittest.Run(t, dir, "pack-refs", "--all")
			operationWrite(t, dir, ".git/packed-refs", "damaged\n")
		}},
		"revision of a reference": {selector: "refs/heads/main^{tree}", want: "main^{tree}"},
		"unreadable packed references": {selector: "refs/heads/main", fail: true, prepare: func(t *testing.T, dir string) {
			gittest.Run(t, dir, "pack-refs", "--all")
			lockFile(t, dir, ".git/packed-refs")
		}},
		"short name of a damaged branch": {selector: "main^{commit}", fail: true, prepare: func(t *testing.T, dir string) {
			operationWrite(t, dir, ".git/refs/heads/main", "damaged\n")
		}},
		"HEAD without a commit": {selector: "HEAD^{commit}", prepare: func(t *testing.T, dir string) {
			gittest.Run(t, dir, "symbolic-ref", "HEAD", "refs/heads/unborn")
		}},
		"HEAD on a damaged branch": {selector: "HEAD^{commit}", fail: true, prepare: func(t *testing.T, dir string) {
			operationWrite(t, dir, ".git/refs/heads/main", "damaged\n")
		}},
		"HEAD on an unreadable commit": {selector: "HEAD^{commit}", fail: true, prepare: func(t *testing.T, dir string) {
			lockFile(t, dir, object(t, dir, "HEAD"))
		}},
		"HEAD on a missing commit": {selector: "HEAD^{commit}", fail: true, prepare: func(t *testing.T, dir string) {
			operationWrite(t, dir, ".git/refs/heads/main", missing+"\n")
		}},
		"damaged autostash":             {selector: "MERGE_AUTOSTASH", fail: true, prepare: func(t *testing.T, dir string) { operationWrite(t, dir, ".git/MERGE_AUTOSTASH", "damaged\n") }},
		"no autostash":                  {selector: "MERGE_AUTOSTASH"},
		"missing object":                {selector: missing + "^{commit}"},
		"parent of a root commit":       {selector: "main^"},
		"word that names a file of Git": {selector: "config^{tree}"},
		"stash in tables": {repository: tables, selector: "refs/stash", want: "stash@{0}", prepare: func(t *testing.T, dir string) {
			stashPath(t, dir, "shared.txt", "stashed\n")
		}},
		"no stash in tables": {repository: tables, selector: "refs/stash"},
		"HEAD in tables":     {repository: tables, selector: "HEAD^{commit}", want: "HEAD"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if tc.repository == nil {
				tc.repository = operationFixture
			}
			dir := tc.repository(t)
			if tc.prepare != nil {
				tc.prepare(t, dir)
			}
			want := ""
			if tc.want != "" {
				want = strings.TrimSpace(gittest.Run(t, dir, "rev-parse", tc.want))
			}
			got, err := ResolveOptionalObject(t.Context(), dir, tc.selector)
			if (err != nil) != tc.fail || got != want {
				t.Fatalf("%s = %q, %v, want %q, failure %t", tc.selector, got, err, want, tc.fail)
			}
		})
	}
}

// Whatever a healthy repository looks like, the answer is that of Git.
func TestReferencesAreReadAsGitReadsThem(t *testing.T) {
	t.Parallel()
	branches := []string{"docs", "wide\u3000name", "end\u3000"}
	move := func(t *testing.T, dir, commit string) {
		for _, branch := range branches {
			gittest.Run(t, dir, "branch", "--force", branch, commit)
		}
	}
	older := func(t *testing.T, dir string) string {
		return strings.TrimSpace(gittest.Run(t, dir, "commit-tree", "-m", "Older", "HEAD^{tree}"))
	}
	storages := []struct {
		name    string
		prepare func(t *testing.T, dir string)
	}{
		{"packed", func(t *testing.T, dir string) {
			move(t, dir, "main")
			gittest.Run(t, dir, "pack-refs", "--all")
		}},
		{"loose", func(t *testing.T, dir string) { move(t, dir, "main") }},
		{"loose over packed", func(t *testing.T, dir string) {
			move(t, dir, older(t, dir))
			gittest.Run(t, dir, "pack-refs", "--all")
			move(t, dir, "main")
		}},
		{"none", func(*testing.T, string) {}},
	}
	heads := []struct {
		name    string
		prepare func(t *testing.T, dir string)
	}{
		// Its name is part of the name docs.
		{"without commits", func(t *testing.T, dir string) { gittest.Run(t, dir, "symbolic-ref", "HEAD", "refs/heads/doc") }},
		{"with commits", func(*testing.T, string) {}},
		{"detached", func(t *testing.T, dir string) { gittest.Run(t, dir, "checkout", "--detach") }},
		{"symbolic", func(t *testing.T, dir string) {
			gittest.Run(t, dir, "symbolic-ref", "refs/heads/alias", "refs/heads/main")
			gittest.Run(t, dir, "symbolic-ref", "HEAD", "refs/heads/alias")
		}},
		// With core.preferSymlinkRefs, Git writes the name as the text of a link.
		{"written as links", func(t *testing.T, dir string) {
			for name, target := range map[string]string{"HEAD": "refs/heads/alias", "refs/heads/alias": "refs/heads/main"} {
				file := filepath.Join(dir, ".git", filepath.FromSlash(name))
				testutil.FailErr(t, "remove reference", os.RemoveAll(file))
				testutil.FailErr(t, "write reference as a link", os.Symlink(target, file))
			}
		}},
	}
	references := []string{
		"refs/heads/main", "refs/heads/docs", "refs/heads/doc", "refs/heads/docs/a.md", "refs/heads/docs/",
		"refs/heads/wide\u3000name", "refs/heads/wide", "refs/heads/end\u3000", "refs/heads/end", "refs/heads/zebra",
		// A file system can take these for docs; packed names are compared exactly.
		"refs/heads/Docs", "refs/heads/Docs/a.md",
		"refs/remotes/origin/docs", "refs/bisect/bad", "refs/stash",
	}
	selectors := append([]string{
		"HEAD", "HEAD^{commit}", "docs^{commit}", "Docs^{commit}", "docs/a.md^{tree}", "docs/^{tree}", "wide\u3000name^{tree}", "main:absent.txt",
	}, references...)
	for _, storage := range storages {
		for _, head := range heads {
			t.Run(storage.name+", current branch "+head.name, func(t *testing.T) {
				t.Parallel()
				dir := operationFixture(t)
				storage.prepare(t, dir)
				head.prepare(t, dir)
				git := func(selector string) string {
					t.Helper()
					out, code, err := gitexec.Run(t.Context(), dir, []string{"rev-parse", "--verify", "--quiet", "--end-of-options", selector}, hermeticOpts(0))
					if err != nil || code != 0 && code != 1 {
						t.Fatalf("git rev-parse %q = %d, %v", selector, code, err)
					}
					return strings.TrimSpace(string(out))
				}
				plan := lyexec.HostLaunch("git")
				plan.RecordStart = func(osprocess.Incarnation) error {
					t.Error("a look at the state or at a full reference started Git")
					return nil
				}
				fromFiles := gitexec.WithAgentLaunch(t.Context(), gitexec.AgentLaunch{Plan: plan})
				state, err := readRepositoryMetadata(fromFiles, dir)
				if want := git("HEAD"); err != nil || state.Head != want {
					t.Errorf("commit of the repository = %q, %v, want %q", state.Head, err, want)
				}
				oid, err := ReadHeadSHA(dir)
				if want := git("HEAD"); oid != want || want == "" && !errors.Is(err, ErrRefNotFound) || want != "" && err != nil {
					t.Errorf("commit read without Git = %q, %v, want %q", oid, err, want)
				}
				for _, selector := range selectors {
					oid, err := ResolveOptionalObject(t.Context(), dir, selector)
					if want := git(selector); err != nil || oid != want {
						t.Errorf("object of %q = %q, %v, want %q", selector, oid, err, want)
					}
				}
				for _, reference := range append([]string{"HEAD"}, references...) {
					oid, exists, err := ResolveFullRef(fromFiles, dir, reference)
					if want := git(reference); err != nil || oid != want || exists != (want != "") {
						t.Errorf("reference %q = %q, %t, %v, want %q", reference, oid, exists, err, want)
					}
				}
			})
		}
	}
}

// A link could lead to a file that nobody but the host may read, and Git prints
// lines of what it cannot read as its own.
func TestLinkedReferencesAreRefusedAndNotShown(t *testing.T) {
	t.Parallel()
	const secret = "text of another file"
	for name, tc := range map[string]struct {
		link      string
		directory bool
		selectors []string
	}{
		"packed references": {link: "packed-refs", selectors: []string{"refs/heads/other", "other^{tree}"}},
		"branch":            {link: "refs/heads/other", selectors: []string{"refs/heads/other", "other^{tree}"}},
		"folder of branches": {link: "refs/heads/group", directory: true,
			selectors: []string{"refs/heads/group/other", "group/other^{tree}"}},
		"HEAD":      {link: "HEAD", selectors: []string{"HEAD", "HEAD^{tree}", "@^{tree}"}},
		"autostash": {link: "MERGE_AUTOSTASH", selectors: []string{"MERGE_AUTOSTASH"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			outside := filepath.Join(t.TempDir(), "outside")
			file := outside
			if tc.directory {
				testutil.FailErr(t, "create folder outside", os.Mkdir(outside, 0o755))
				file = filepath.Join(outside, "other")
			}
			testutil.FailErr(t, "write file outside", os.WriteFile(file, []byte("first line\n"+secret+"\n"), 0o600))
			link := filepath.Join(dir, ".git", filepath.FromSlash(tc.link))
			testutil.FailErr(t, "remove what is linked", os.RemoveAll(link))
			testutil.FailErr(t, "link", os.Symlink(outside, link))
			for _, selector := range tc.selectors {
				if oid, err := ResolveOptionalObject(t.Context(), dir, selector); !errors.Is(err, ErrUnsafeGitStorage) || strings.Contains(err.Error(), secret) {
					t.Errorf("object of %q = %q, %v", selector, oid, err)
				}
				if FullReference(selector) || selector == "HEAD" {
					if oid, _, err := ResolveFullRef(t.Context(), dir, selector); !errors.Is(err, ErrUnsafeGitStorage) || strings.Contains(err.Error(), secret) {
						t.Errorf("reference %q = %q, %v", selector, oid, err)
					}
				}
			}
		})
	}
}

func TestDamagedReferencesAreNotQuoted(t *testing.T) {
	t.Parallel()
	const damaged = "text that is no reference"
	dir := operationFixture(t)
	operationWrite(t, dir, ".git/packed-refs", damaged+"\n")
	if _, _, err := ResolveFullRef(t.Context(), dir, "refs/heads/other"); err == nil || strings.Contains(err.Error(), damaged) {
		t.Fatalf("reference in damaged packed-refs: %v", err)
	}
}

// Git ends a name or a path with a line end. Any other space belongs to it.
func TestNamesEndAsGitWritesThem(t *testing.T) {
	t.Parallel()
	const branch = "end\u3000"
	dir := filepath.Join(t.TempDir(), "folder\u3000")
	testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o755))
	gittest.Init(t, dir)
	operationWrite(t, dir, "shared.txt", "base\n")
	gittest.CommitAll(t, dir, "Initial")
	gittest.Run(t, dir, "checkout", "-b", branch)
	m := NewManager()

	start, err := BisectStart(t.Context(), dir)
	if err != nil || start != branch {
		t.Errorf("start of a bisection = %q, %v", start, err)
	}
	current, err := currentBranchRef(t.Context(), dir)
	if err != nil || current != branchRefPrefix+branch {
		t.Errorf("current branch = %q, %v", current, err)
	}
	if _, exists, err := localBranchTip(t.Context(), dir, branch); err != nil || !exists {
		t.Errorf("branch exists = %t, %v", exists, err)
	}
	status, err := m.Status(t.Context(), dir)
	if err != nil || status.Branch != branch {
		t.Errorf("branch in the status = %+v, %v", status, err)
	}
	branches, err := m.Branches(t.Context(), dir, 10)
	if err != nil || !slices.Contains(branches, GitBranchEntry{Name: branch, Current: true}) {
		t.Errorf("branches = %+v, %v", branches, err)
	}
	log, err := m.RefLogHead(t.Context(), dir, 1)
	if err != nil || len(log) != 1 || !strings.HasSuffix(log[0].Subject, " to "+branch) || log[0].When.IsZero() {
		t.Errorf("last movement of HEAD = %+v, %v", log, err)
	}
	top, ok, _ := probeToplevel(t.Context(), dir)
	if !ok || filepath.Base(top) != filepath.Base(dir) {
		t.Errorf("folder of the repository = %q, %t", top, ok)
	}
}

// Git packs a reference and then removes its file. A reader that looks into the
// packed ones first can miss it in both places.
func TestReferenceIsSeenWhileGitPacksIt(t *testing.T) {
	t.Parallel()
	dir := operationFixture(t)
	want := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "main"))
	repo, err := gitrepo.Discover(dir)
	testutil.FailErr(t, "discover repository", err)
	for range 2 {
		got, err := looseThenPacked(repo, "refs/heads/main", func(commonDir, ref string) (string, error) {
			oid, err := resolvePackedRef(commonDir, ref)
			gittest.Run(t, dir, "pack-refs", "--all")
			return oid, err
		})
		if got != want || err != nil {
			t.Fatalf("main = %q, %v, want %q", got, err, want)
		}
		gittest.Run(t, dir, "pack-refs", "--all")
	}
}

// stashDamage makes the list of stashes unreadable in every way Git can meet.
var stashDamage = map[string]func(t *testing.T, dir string){
	"unreadable reference": func(t *testing.T, dir string) { lockFile(t, dir, ".git/refs/stash") },
	"damaged reference":    func(t *testing.T, dir string) { operationWrite(t, dir, ".git/refs/stash", "damaged\n") },
	"unreadable log":       func(t *testing.T, dir string) { lockFile(t, dir, ".git/logs/refs/stash") },
	"damaged log":          func(t *testing.T, dir string) { operationWrite(t, dir, ".git/logs/refs/stash", "damaged\n") },
}

func TestStashListIsNeverEmptyBecauseItCannotBeRead(t *testing.T) {
	t.Parallel()
	for name, damage := range stashDamage {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			stashPath(t, dir, "shared.txt", "stashed\n")
			if page, err := NewManager().ListStashes(t.Context(), dir, 1, 10); err != nil || len(page) != 0 {
				t.Fatalf("page behind the last entry = %+v, %v", page, err)
			}
			damage(t, dir)
			for _, offset := range []int{0, 1} {
				if page, err := NewManager().ListStashes(t.Context(), dir, offset, 10); err == nil {
					t.Fatalf("page from %d = %+v, want an error", offset, page)
				}
			}
		})
	}
}

func TestStashOperationDoesNotTakeAnUnreadableListForAnEmptyOne(t *testing.T) {
	t.Parallel()
	for name, damage := range stashDamage {
		for command, step := range map[string]StashStep{"stash apply": StashApplied, "stash drop": StashDropUnknown} {
			t.Run(name+" after "+command, func(t *testing.T) {
				t.Parallel()
				dir := operationFixture(t)
				stashPath(t, dir, "unrelated.txt", "older\n")
				stashPath(t, dir, "shared.txt", "stashed\n")
				result, err := operateWithSteps(t.Context(), t, dir, OperationRequest{Kind: "stash", Action: "pop", Ref: "stash@{0}"},
					gitStep{before: command},
					gitStep{before: "reflog show", act: func() error {
						damage(t, dir)
						return nil
					}})
				if err == nil && result.Status != OperationFailed || result.Stash.Step != step || len(result.Stash.Lost) != 0 {
					t.Fatalf("result = %+v, %v, want %q", result, err, step)
				}
				requireFile(t, dir, "shared.txt", "stashed\n")
			})
		}
	}
}

func TestStashListIsReadFromTables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "--ref-format=reftable")
	operationWrite(t, dir, "shared.txt", "base\n")
	gittest.CommitAll(t, dir, "Initial")
	own := stashPath(t, dir, "shared.txt", "stashed\n")
	page, err := NewManager().ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes", err)
	if len(page) != 1 || page[0].OID != own {
		t.Fatalf("stashes = %+v, want %s", page, own)
	}
}
