package git

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

const private = "only here\n"

// ignore makes Git ignore the names in the scene's repository.
func (s changeScene) ignore(t *testing.T, names ...string) {
	t.Helper()
	s.writeIn(t, ".git/info/exclude", strings.Join(names, "\n")+"\n")
}

func (s changeScene) writeIn(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(s.repo, path)), 0o755))
	s.write(t, path, content)
}

// An ignored file is in no commit and in no status, so no operation may take
// it from the folder: it is refused before it begins, or leaves the file alone.
func TestNoOperationTakesAnIgnoredFile(t *testing.T) {
	t.Parallel()
	names := []string{"shared.txt", "kept.txt", "feature.txt", "new.txt"}
	for _, change := range repositoryChanges {
		for _, shape := range []string{"file", "folder"} {
			t.Run(change.name+" with a "+shape+" in the way", func(t *testing.T) {
				t.Parallel()
				s := newChangeScene(t)
				if change.prepare != nil {
					change.prepare(t, s)
				}
				var planted []string
				for _, name := range names {
					full := filepath.Join(s.repo, name)
					_, err := os.Lstat(full)
					switch {
					case shape == "file" && errors.Is(err, os.ErrNotExist):
						planted = append(planted, name)
					case shape == "folder":
						testutil.FailErr(t, "make room", os.RemoveAll(full))
						planted = append(planted, name+"/private")
					}
				}
				s.ignore(t, planted...)
				for _, path := range planted {
					s.writeIn(t, path, private)
				}
				before := s.state(t)
				err := change.run(t.Context(), s)
				for _, path := range planted {
					if got, readErr := os.ReadFile(filepath.Join(s.repo, path)); readErr != nil || string(got) != private {
						t.Errorf("%s holds %q (%v) after %v", path, got, readErr, err)
					}
				}
				var refused *OperationError
				if errors.As(err, &refused) && refused.Reason == ReasonIgnoredFilesInTheWay && len(refused.Paths) == 0 {
					t.Error("the refusal names no file")
				}
				if after := s.state(t); err != nil && after != before {
					t.Errorf("a change that ended with %v left\n%s\nwant\n%s", err, after, before)
				}
			})
		}
	}
}

// Conflicts that already stand are not the result of a step Git refuses, so
// the step ends in its rehearsal.
func TestARefusedStepOfAnInterruptedOperationNeverStarts(t *testing.T) {
	t.Parallel()
	interrupted := map[string]string{"merge": "conflicting", "cherry-pick": "conflicting", "revert": "HEAD~1", "rebase": "conflicting"}
	for kind, actions := range operationActions {
		for _, action := range actions {
			req := OperationRequest{Kind: kind, Action: action}
			if !req.continuing() {
				continue
			}
			t.Run(kind+" "+action, func(t *testing.T) {
				t.Parallel()
				if interrupted[kind] == "" {
					t.Fatalf("no interrupted %s to try %s on", kind, action)
				}
				s := newChangeScene(t)
				conflicted(kind, interrupted[kind])(t, s)
				gittest.Run(t, s.repo, "rm", "--cached", "--ignore-unmatch", "--", "kept.txt")
				s.ignore(t, "kept.txt")
				s.write(t, "kept.txt", private)
				before := s.state(t)
				result, err := s.mgr.Operate(t.Context(), s.repo, req)
				if result.Attempted || err == nil && result.Status != OperationFailed {
					t.Errorf("attempted %v, status %q (%v), want a failure before it starts", result.Attempted, result.Status, err)
				}
				if after := s.state(t); after != before {
					t.Errorf("the repository is\n%s\nwant\n%s", after, before)
				}
			})
		}
	}
}

// Landing writes what the session's branch brings, with or without a conflict.
func TestLandingKeepsAnIgnoredFileInTheProjectFolder(t *testing.T) {
	t.Parallel()
	for _, branch := range []string{"feature", "conflicting"} {
		t.Run(branch, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			linked(branch)(t, s)
			testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(s.worktree(), ".env"), []byte("theirs\n"), 0o644))
			gittest.CommitAll(t, s.worktree(), "Settings")
			s.ignore(t, ".env")
			s.write(t, ".env", private)
			before := s.state(t)

			err := land(branch)(t.Context(), s)
			var refused *OperationError
			var conflict *MergeConflictError
			switch branch {
			case "feature":
				if !errors.As(err, &refused) || refused.Reason != ReasonIgnoredFilesInTheWay || !slices.Equal(refused.Paths, []string{".env"}) {
					t.Errorf("land = %v, want a refusal that names .env", err)
				}
			case "conflicting":
				if !errors.As(err, &conflict) || !slices.Equal(conflict.Paths, []string{"shared.txt"}) {
					t.Errorf("land = %v, want the conflict in shared.txt", err)
				}
			}
			if after := s.state(t); after != before {
				t.Errorf("landing left\n%s\nwant\n%s", after, before)
			}
		})
	}
}

// The check asks where Git writes, not where names agree.
func TestIgnoredFilesStopOnlyWhatWouldReplaceThem(t *testing.T) {
	t.Parallel()
	untrack := func(t *testing.T, s changeScene, name string) {
		t.Helper()
		gittest.Run(t, s.repo, "rm", "--cached", name)
		s.ignore(t, name)
		s.write(t, name, private)
	}
	own := func(t *testing.T, s changeScene, content string) {
		t.Helper()
		s.ignore(t, "feature.txt")
		s.write(t, "feature.txt", content)
	}
	for name, tc := range map[string]struct {
		file    string
		content string
		prepare func(*testing.T, changeScene)
		run     func(*testing.T, changeScene) error
		refused bool
	}{
		"switching leaves a file it does not change": {file: "kept.txt",
			prepare: func(t *testing.T, s changeScene) { untrack(t, s, "kept.txt") },
			run:     func(t *testing.T, s changeScene) error { return s.mgr.Checkout(t.Context(), s.repo, "feature") }},
		"merging leaves a file only this side stopped tracking": {file: "kept.txt",
			prepare: func(t *testing.T, s changeScene) {
				linked("feature")(t, s)
				untrack(t, s, "kept.txt")
				gittest.Run(t, s.repo, "commit", "-m", "Untrack")
			},
			run: func(t *testing.T, s changeScene) error { return land("feature")(t.Context(), s) }},
		"a rebase writes it and removes it again": {file: "kept.txt", refused: true,
			prepare: func(t *testing.T, s changeScene) {
				untrack(t, s, "kept.txt")
				gittest.Run(t, s.repo, "commit", "-m", "Untrack")
			},
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "rebase", Ref: "feature"})
				return err
			}},
		"the person's stash puts back a file the index no longer has": {file: "kept.txt", refused: true,
			prepare: func(t *testing.T, s changeScene) { untrack(t, s, "kept.txt") },
			run:     func(t *testing.T, s changeScene) error { return s.mgr.Stash(t.Context(), s.repo, "Work") }},
		"the agent's stash puts back a file the index no longer has": {file: "kept.txt", refused: true,
			prepare: func(t *testing.T, s changeScene) { untrack(t, s, "kept.txt") },
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "stash", Action: "save", Paths: []string{"kept.txt"}})
				return err
			}},
		"applying a stash that holds it as a new file": {file: "new.txt", refused: true,
			prepare: func(t *testing.T, s changeScene) {
				stashed(t, s)
				s.ignore(t, "new.txt")
				s.write(t, "new.txt", private)
			},
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "stash", Action: "apply", Ref: "stash@{0}"})
				return err
			}},
		"resetting a folder whose place it took": {file: "folder", refused: true,
			prepare: func(t *testing.T, s changeScene) {
				s.writeIn(t, "folder/tracked.txt", "tracked\n")
				gittest.CommitAll(t, s.repo, "Folder")
				testutil.FailErr(t, "make room", os.RemoveAll(filepath.Join(s.repo, "folder")))
				s.ignore(t, "/folder")
				s.write(t, "folder", private)
			},
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "reset", Mode: "hard", Ref: "HEAD"})
				return err
			}},
		"resetting a tracked file that matches an ignore rule": {file: "kept.txt", content: "kept\n",
			prepare: func(t *testing.T, s changeScene) {
				s.ignore(t, "kept.txt")
				s.write(t, "kept.txt", private)
			},
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "reset", Mode: "hard", Ref: "HEAD"})
				return err
			}},
		"a branch that only a remote has": {file: "feature.txt", refused: true,
			prepare: func(t *testing.T, s changeScene) {
				gittest.Run(t, s.repo, "update-ref", "refs/remotes/origin/feature", "feature")
				gittest.Run(t, s.repo, "config", "remote.origin.url", s.repo)
				gittest.Run(t, s.repo, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
				gittest.Run(t, s.repo, "branch", "-D", "feature")
				s.ignore(t, "feature.txt")
				s.write(t, "feature.txt", private)
			},
			run: func(t *testing.T, s changeScene) error { return s.mgr.Checkout(t.Context(), s.repo, "feature") }},
		"the same content by a merge": {file: "feature.txt", content: "feature\n",
			prepare: func(t *testing.T, s changeScene) { linked("feature")(t, s); own(t, s, "feature\n") },
			run:     func(t *testing.T, s changeScene) error { return land("feature")(t.Context(), s) }},
		"the same content by the agent's checkout": {file: "feature.txt", content: "feature\n",
			prepare: func(t *testing.T, s changeScene) { own(t, s, "feature\n") },
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "checkout", Branch: "feature"})
				return err
			}},
		"the same content by a merge that conflicts and can be taken back": {file: "feature.txt", content: "feature\n", refused: true,
			prepare: func(t *testing.T, s changeScene) {
				own(t, s, "feature\n")
				gittest.Run(t, s.repo, "branch", "both", "conflicting")
				gittest.Run(t, s.repo, "worktree", "add", s.worktree(), "both")
				gittest.Run(t, s.worktree(), "merge", "--no-edit", "feature")
			},
			run: func(t *testing.T, s changeScene) error {
				_, err := s.mgr.Operate(t.Context(), s.repo, OperationRequest{Kind: "merge", Ref: "both"})
				return err
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			tc.prepare(t, s)
			err := tc.run(t, s)
			var refused *OperationError
			if tc.refused != errors.As(err, &refused) || !tc.refused && err != nil {
				t.Errorf("ended with %v, want refused: %v", err, tc.refused)
			}
			if got, err := os.ReadFile(filepath.Join(s.repo, tc.file)); err != nil || string(got) != cmp.Or(tc.content, private) {
				t.Errorf("%s holds %q (%v)", tc.file, got, err)
			}
		})
	}
}

// Where the disk ignores case, Git writes .ENV over .env. The file is asked
// about, and named, as it is called on disk.
func TestAnIgnoredFileIsFoundUnderItsOwnName(t *testing.T) {
	t.Parallel()
	s := newChangeScene(t)
	gittest.Run(t, s.repo, "checkout", "-b", "upper")
	s.writeIn(t, "Conf/.ENV", "theirs\n")
	gittest.CommitAll(t, s.repo, "Upper")
	gittest.Run(t, s.repo, "checkout", "main")
	gittest.Run(t, s.repo, "config", "core.ignorecase", "false")
	testutil.FailErr(t, "drop the empty folder", os.RemoveAll(filepath.Join(s.repo, "Conf")))
	s.ignore(t, "conf/.env")
	s.writeIn(t, "conf/.env", private)
	_, statErr := os.Lstat(filepath.Join(s.repo, "Conf", ".ENV"))

	err := s.mgr.Checkout(t.Context(), s.repo, "upper")
	var refused *OperationError
	if statErr == nil && (!errors.As(err, &refused) || !slices.Equal(refused.Paths, []string{"conf/.env"})) {
		t.Errorf("checkout = %v, want a refusal that names conf/.env", err)
	}
	if statErr != nil && err != nil {
		t.Errorf("checkout beside a file of another name: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(s.repo, "conf", ".env")); err != nil || string(got) != private {
		t.Errorf("conf/.env holds %q (%v)", got, err)
	}
}
