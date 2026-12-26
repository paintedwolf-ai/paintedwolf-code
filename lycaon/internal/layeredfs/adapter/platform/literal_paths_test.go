//go:build darwin || linux

package platform_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkerNamesSurvivePublicationAndRemoval(t *testing.T) {
	for _, kind := range []string{"copy", "mount"} {
		t.Run(kind, func(t *testing.T) {
			t.Run("neighbors", func(t *testing.T) {
				checkNames(t, kind, []string{" z", "z ", " z ", "d /x"})
			})
			t.Run("single space and backslash", func(t *testing.T) {
				checkNames(t, kind, []string{" ", `d\x`})
			})
		})
	}
}

func checkNames(t *testing.T, kind string, changes []string) {
	trunk, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(trunk, "base"), []byte("base"), 0o644))
	open := func(t *testing.T) (*adapter.PreparedView, adapter.Adapter) {
		t.Helper()
		if kind == "mount" {
			mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: t.TempDir()})
			testutil.FailErr(t, "open private Git", err)
			return mountedHostView(t, trunk, mgr)
		}
		copy := adapter.NewEagerCopyAdapter()
		view, err := copy.Prepare(t.Context(), adapter.PrepareRequest{
			ViewID: "literal", WorkerID: "worker", RuntimeDir: t.TempDir(),
			Grants: []adapter.RootGrant{{RootID: "primary", SourcePath: trunk, IsPrimary: true}},
		})
		testutil.FailErr(t, "prepare copy", err)
		t.Cleanup(func() { _, _ = copy.Release(context.Background(), view.ViewID) })
		return view, copy
	}

	names := append([]string{"z", "d/x"}, changes...)
	check := func(t *testing.T, root string, removed bool) {
		t.Helper()
		for _, name := range names {
			got, err := os.ReadFile(filepath.Join(root, name))
			if removed && name != "z" && name != "d/x" {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("removed %q returned %q and %v", name, got, err)
				}
			} else if err != nil || string(got) != "body:"+name {
				t.Fatalf("read %q as %q, error %v", name, got, err)
			}
		}
	}
	if !t.Run("publish", func(t *testing.T) {
		view, adp := open(t)
		for _, name := range names {
			file := filepath.Join(view.PrimaryWorkPath, name)
			testutil.FailErr(t, "make parent", os.MkdirAll(filepath.Dir(file), 0o755))
			testutil.FailErr(t, "write file", os.WriteFile(file, []byte("body:"+name), 0o644))
		}
		check(t, view.PrimaryWorkPath, false)
		store := landNames(t, trunk, view, adp)
		check(t, trunk, false)
		if slices.Contains(changes, "d /x") {
			checkPublishedPaths(t, view, store)
		}
	}) {
		return
	}
	t.Run("reopen and remove", func(t *testing.T) {
		view, adp := open(t)
		check(t, view.PrimaryWorkPath, false)
		for _, name := range changes {
			testutil.FailErr(t, "remove "+name, os.Remove(filepath.Join(view.PrimaryWorkPath, name)))
		}
		if slices.Contains(changes, "d /x") {
			testutil.FailErr(t, "remove empty folder", os.Remove(filepath.Join(view.PrimaryWorkPath, "d ")))
		}
		check(t, view.PrimaryWorkPath, true)
		landNames(t, trunk, view, adp)
		check(t, trunk, true)
		if _, err := os.Stat(filepath.Join(trunk, "d ")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("removed folder returned %v", err)
		}
	})
}

func landNames(t *testing.T, trunk string, view *adapter.PreparedView, adp adapter.Adapter) *checkpoint.Store {
	t.Helper()
	dir := t.TempDir()
	store, err := checkpoint.NewStore(dir)
	testutil.FailErr(t, "create store", err)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: view.Core, Store: store, WorkerID: "worker", TaskID: "task", ProjectID: "project", SourceGeneration: "one",
		SelectedRoots: []layeredfs.RootSpec{{ID: "primary", TrunkPath: trunk, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			AcquireAdapterBarrier: func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
				receipt, release, err := adp.CheckpointBarrier(ctx, view.ViewID)
				return receipt.Token, release, err
			},
		},
	})
	testutil.FailErr(t, "prepare publication", err)
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "published"})
	testutil.FailErr(t, "publish", err)
	store, err = checkpoint.NewStore(dir)
	testutil.FailErr(t, "reopen store", err)
	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store: store, PrimaryRoot: "primary", TargetRoots: map[string]string{"primary": trunk},
	})
	testutil.FailErr(t, "create promoter", err)
	preview, err := promoter.Preview(t.Context(), checkpoint.PreviewRequest{CheckpointID: "published"})
	testutil.FailErr(t, "preview", err)
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "apply"})
	testutil.FailErr(t, "begin application", err)
	_, err = txn.ApplyCheckpoint(t.Context(), promoter, checkpoint.ApplyRequest{Preview: preview})
	testutil.FailErr(t, "apply checkpoint", err)
	testutil.FailErr(t, "commit", txn.Commit())
	return store
}

func checkPublishedPaths(t *testing.T, view *adapter.PreparedView, store *checkpoint.Store) {
	t.Helper()
	eng, err := consumer.NewEngine(consumer.EngineConfig{PreparedView: view, CheckpointStore: store})
	testutil.FailErr(t, "open checkpoint reader", err)
	defer consumer.UnregisterEngine(eng)
	for _, invalid := range []string{"../z", "/z", "d//x", "d/../z", "z\x00"} {
		if _, _, _, ok := consumer.ResolveBranchEnginePath(view.PrimaryWorkPath, invalid); ok {
			t.Fatalf("resolved unsafe path %q", invalid)
		}
	}
	resolved, root, rel, ok := consumer.ResolveBranchEnginePath(view.PrimaryWorkPath, " z ")
	if !ok || resolved != eng || root != "primary" || rel != " z " {
		t.Fatalf("resolved spaced name as root %q, path %q, found %v", root, rel, ok)
	}
	q := layeredfs.QualifiedPath{RootID: root, Rel: rel}
	ev, err := eng.ReadCheckpointEntry(t.Context(), "published", q, false)
	testutil.FailErr(t, "read spaced name", err)
	if ev.Path != q || string(ev.Content) != "body: z " {
		t.Fatalf("checkpoint returned %q as %q", ev.Path.Rel, ev.Content)
	}
	survey, err := eng.SurveyBranch(t.Context(), consumer.SurveyOptions{PathPrefix: "d ", CheckpointID: "published"})
	testutil.FailErr(t, "list spaced directory", err)
	found := false
	for _, entry := range survey.Entries {
		switch entry.Path.Rel {
		case "d ":
		case "d /x":
			found = true
		default:
			t.Fatalf("inventory included %q from another directory", entry.Path.Rel)
		}
	}
	if !found {
		t.Fatal("inventory missed the file under the spaced directory")
	}
	result, err := eng.SearchWorkspace(t.Context(), consumer.SearchRequest{
		Query: "body:", PathPrefix: "d ", CheckpointID: "published",
	})
	testutil.FailErr(t, "search spaced directory", err)
	if len(result.Matches) != 1 || result.Matches[0].Path.Rel != "d /x" {
		t.Fatalf("search under spaced directory returned %+v", result.Matches)
	}
}
