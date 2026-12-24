package git

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// actorSample is one repository change an actor asks for.
type actorSample struct {
	prepare func(t *testing.T, dir string)
	request OperationRequest
	// lost is the text no commit holds and the change takes out of the tree.
	lost map[string]string
}

func editTree(t *testing.T, dir string) {
	writeActorFile(t, dir, "shared.txt", "edited\n")
	writeActorFile(t, dir, "notes/new.txt", "never committed\n")
}

func writeActorFile(t *testing.T, dir, path, body string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(path))
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(full), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(full, []byte(body), 0o644))
}

// ignoredTree holds an ignored file where the feature branch tracks one. Git
// replaces it without asking.
func ignoredTree(t *testing.T, dir string) {
	writeActorFile(t, dir, ".git/info/exclude", "feature.txt\n")
	writeActorFile(t, dir, "feature.txt", "private\n")
}

func stashTree(t *testing.T, dir string) {
	editTree(t, dir)
	gittest.Run(t, dir, "stash", "push", "--include-untracked", "--message", "kept")
}

func commitOnMain(t *testing.T, dir string) {
	writeActorFile(t, dir, "main.txt", "main\n")
	gittest.CommitAll(t, dir, "Main")
}

// actorSamples holds at least one sample for each kind Operate can make.
var actorSamples = map[string][]actorSample{
	"checkout": {
		{request: OperationRequest{Branch: "feature"}},
		{request: OperationRequest{Branch: "created", Create: true}},
		{request: OperationRequest{Action: "detach", Ref: "feature"}},
		{prepare: ignoredTree, request: OperationRequest{Branch: "feature"},
			lost: map[string]string{"feature.txt": "private\n"}},
		{prepare: editTree, request: OperationRequest{Action: "paths", Paths: []string{"shared.txt"}},
			lost: map[string]string{"shared.txt": "edited\n"}},
	},
	"merge": {
		{request: OperationRequest{Mode: "ff_only", Ref: "feature"}},
		{prepare: ignoredTree, request: OperationRequest{Mode: "ff_only", Ref: "feature"},
			lost: map[string]string{"feature.txt": "private\n"}},
		{prepare: commitOnMain, request: OperationRequest{Mode: "no_ff", Ref: "feature"}},
	},
	"stash": {
		{prepare: editTree, request: OperationRequest{Action: "save", Message: "saved", IncludeUntracked: true},
			lost: map[string]string{"shared.txt": "edited\n", "notes/new.txt": "never committed\n"}},
		{prepare: stashTree, request: OperationRequest{Action: "apply", Ref: "stash@{0}"}},
		{prepare: stashTree, request: OperationRequest{Action: "drop", Ref: "stash@{0}"}},
	},
	"add":   {{prepare: editTree, request: OperationRequest{Mode: "all", Paths: []string{"."}}}},
	"stage": {{request: OperationRequest{Entries: []IndexEntry{{Path: "staged.txt", Mode: "100644", Content: []byte("staged\n")}}}}},
	"reset": {
		{prepare: editTree, request: OperationRequest{Mode: "hard"},
			lost: map[string]string{"shared.txt": "edited\n"}},
		{prepare: editTree, request: OperationRequest{Mode: "hard", IncludeUntracked: true},
			lost: map[string]string{"shared.txt": "edited\n", "notes/new.txt": "never committed\n"}},
	},
	"clean": {{prepare: editTree, request: OperationRequest{Mode: "dirs"},
		lost: map[string]string{"notes/new.txt": "never committed\n"}}},
	"cherry-pick": {{prepare: commitOnMain, request: OperationRequest{Ref: "feature"}}},
	"revert":      {{prepare: commitOnMain, request: OperationRequest{Ref: "HEAD"}}},
	"rebase":      {{prepare: commitOnMain, request: OperationRequest{Ref: "feature"}}},
}

// Every repository change has the same effect and the same record whoever asks
// for it; only the actor differs. What it takes out of the tree stays readable.
func TestOperationsDifferOnlyInTheirActor(t *testing.T) {
	allow := func(context.Context, []RestoreFile) error { return nil }
	for _, kind := range slices.Sorted(maps.Keys(operationKinds)) {
		if len(actorSamples[kind]) == 0 {
			t.Errorf("%s has no sample", kind)
		}
		for i, sample := range actorSamples[kind] {
			t.Run(fmt.Sprintf("%s/%d", kind, i), func(t *testing.T) {
				t.Parallel()
				sample.request.Kind = kind
				person := operateAs(t, sample, sourceledger.Contributor{Origin: api.SourceChangeOriginUser})
				sample.request.Review = allow
				agent := operateAs(t, sample, sourceledger.Contributor{Origin: api.SourceChangeOriginAgent})
				if !reflect.DeepEqual(person, agent) {
					t.Fatalf("person:\n%+v\nagent:\n%+v", person, agent)
				}
			})
		}
	}
}

// swappedTree holds an ignored file where a branch tracks a folder, and an
// ignored folder where it tracks a file.
func swappedTree(t *testing.T, dir string) {
	gittest.Run(t, dir, "checkout", "-b", "swapped")
	writeActorFile(t, dir, "one/tracked.txt", "tracked\n")
	writeActorFile(t, dir, "two", "tracked\n")
	gittest.CommitAll(t, dir, "Swapped")
	gittest.Run(t, dir, "checkout", "main")
	writeActorFile(t, dir, ".git/info/exclude", "one\ntwo\n")
	testutil.FailErr(t, "remove the empty folder", os.RemoveAll(filepath.Join(dir, "one")))
	writeActorFile(t, dir, "one", "file\n")
	writeActorFile(t, dir, "two/private.txt", "folder\n")
}

// Git replaces both without asking. A person's switch keeps their text; the
// agent's has no review for such a trade and is refused.
func TestIgnoredFilesGiveWayToAnotherKindOfPath(t *testing.T) {
	t.Parallel()
	sample := actorSample{prepare: swappedTree, request: OperationRequest{Kind: "checkout", Branch: "swapped"},
		lost: map[string]string{"one": "file\n", "two/private.txt": "folder\n"}}
	operateAs(t, sample, sourceledger.Contributor{Origin: api.SourceChangeOriginUser})

	dir := actorRepository(t)
	swappedTree(t, dir)
	before := actorFiles(t, dir)
	sample.request.Review = func(context.Context, []RestoreFile) error { return nil }
	if _, err := NewManager().Operate(t.Context(), dir, sample.request); err == nil {
		t.Error("the agent's switch was not refused")
	}
	if after := actorFiles(t, dir); !maps.Equal(before, after) {
		t.Errorf("a refused switch changed %v to %v", before, after)
	}
}

// actorOutcome is what a change did and what history holds of it, apart from
// who asked.
type actorOutcome struct {
	Status, Branch, Tree, Index, Local, Stashes string
	Files                                       map[string]string
	Effects, Movements                          []string
}

func operateAs(t *testing.T, sample actorSample, actor sourceledger.Contributor) actorOutcome {
	t.Helper()
	dir := actorRepository(t)
	if sample.prepare != nil {
		sample.prepare(t, dir)
	}
	manager := NewManager()
	ledger := actorLedger(t, manager, dir)
	actor.SessionID, actor.Turn = "s1", 1
	roots := []sourceledger.RootSpec{{ID: "r1", Path: dir}}
	_, err := ledger.Git.ObserveGitState(t.Context(), "p1", roots)
	testutil.FailErr(t, "observe the repository before the change", err)
	ctx := ledger.Git.GitMutationContext(t.Context(), "p1", roots, actor)
	result, err := manager.Operate(ctx, dir, sample.request)
	testutil.FailErr(t, "operate", err)
	testutil.FailErr(t, "finish the operation", result.Failure())
	page, err := ledger.Walk.QueryWalk(t.Context(), "p1", sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "s1"}, 100, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "read history", err)
	out := actorOutcome{
		Status: string(result.Status), Branch: result.After.Branch,
		Tree:    gittest.Run(t, dir, "rev-parse", "HEAD^{tree}"),
		Index:   gittest.Run(t, dir, "write-tree"),
		Local:   gittest.Run(t, dir, "status", "--porcelain", "--untracked-files=all"),
		Stashes: gittest.Run(t, dir, "stash", "list", "--format=%gs"),
		Files:   actorFiles(t, dir),
	}
	kept := map[string]string{}
	for _, file := range page.Files {
		for _, effect := range file.Effects {
			if effect.Origin != actor.Origin {
				t.Errorf("%s of %s is recorded as %s, want %s", effect.Op, effect.Path, effect.Origin, actor.Origin)
			}
			out.Effects = append(out.Effects, fmt.Sprint(effect.Op, effect.Path, effect.FromPath, effect.Cause, effect.GitTransitionID != ""))
			if effect.BeforeVersionID != "" {
				before, err := ledger.History.ReadRestorableVersion(t.Context(), "p1", effect.BeforeVersionID)
				if kept[effect.Path] = string(before.Content); err != nil {
					kept[effect.Path] = err.Error()
				}
			}
		}
	}
	for _, change := range page.GitChanges {
		if change.Origin != actor.Origin || (change.PersonID != "") != (actor.Origin == api.SourceChangeOriginUser) {
			t.Errorf("%s is recorded as %s by %q, want %s", change.Kind, change.Origin, change.PersonID, actor.Origin)
		}
		out.Movements = append(out.Movements, fmt.Sprint(change.Kind, change.FromRef, change.ToRef))
	}
	slices.SortFunc(out.Effects, cmp.Compare[string])
	for path, text := range sample.lost {
		if kept[path] != text {
			t.Errorf("history holds %q for %s, want %q", kept[path], path, text)
		}
	}
	return out
}

// actorRepository has main and a feature branch that changes one file and adds
// another.
func actorRepository(t *testing.T) string {
	t.Helper()
	return CloneFixtureRepo(t, "actor-repository", func(dir string) {
		gittest.Init(t, dir)
		gittest.Run(t, dir, "config", "user.name", "Test")
		gittest.Run(t, dir, "config", "user.email", "test@example.com")
		writeActorFile(t, dir, "shared.txt", "base\n")
		gittest.CommitAll(t, dir, "Initial")
		gittest.Run(t, dir, "branch", "-M", "main")
		gittest.Run(t, dir, "checkout", "-b", "feature")
		writeActorFile(t, dir, "shared.txt", "feature\n")
		writeActorFile(t, dir, "feature.txt", "feature\n")
		gittest.CommitAll(t, dir, "Feature")
		gittest.Run(t, dir, "checkout", "main")
	})
}

func actorLedger(t *testing.T, manager *Manager, dir string) *sourceledger.Store {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	testdbseed.InsertSession(t, sqlDB, "s1", "p1")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots
 (id, project_id, path, label, is_primary, added_at, kind)
 VALUES ('r1','p1',?,'Repository',1,?,'attached')`, dir, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "seed source root", err)
	ledger := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
	ledger.Git.SetGitReader(actorGitReader{manager})
	return ledger
}

type actorGitReader struct{ manager *Manager }

func (r actorGitReader) HeadState(_ context.Context, path string) gitstate.State {
	head, _ := ReadHeadSHA(path)
	branch, _ := ReadBranch(path)
	return gitstate.State{Repo: gitstate.RepoPresent, HeadCommit: head, HeadRef: branch}
}

func (r actorGitReader) RefLogHead(ctx context.Context, path string, limit int) ([]gitstate.RefLogEntry, error) {
	rows, err := r.manager.RefLogHead(ctx, path, limit)
	out := make([]gitstate.RefLogEntry, len(rows))
	for i, row := range rows {
		out[i] = gitstate.RefLogEntry{Commit: row.Commit, Subject: row.Subject}
	}
	return out, err
}

func actorFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	testutil.FailErr(t, "read the tree", filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		body, err := os.ReadFile(path)
		files[strings.TrimPrefix(path, dir)] = string(body)
		return err
	}))
	return files
}
