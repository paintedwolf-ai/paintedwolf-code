//go:build integration

package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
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

// Git packs a reference and then removes its file. A reader that looks into the
// packed ones first can miss it in both places.
func TestReferenceIsSeenWhileGitPacksIt(t *testing.T) {
	t.Parallel()
	dir := operationFixture(t)
	want := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "main"))
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		t.Fatal("no repository")
	}
	for range 2 {
		got, known := looseThenPacked(repo, "refs/heads/main", func(commonDir, ref string) (string, error) {
			oid, err := resolvePackedRef(commonDir, ref)
			gittest.Run(t, dir, "pack-refs", "--all")
			return oid, err
		})
		if got != want || !known {
			t.Fatalf("main = %q, known %t, want %q", got, known, want)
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
