package consumer_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestScopedSearchIsCompleteOnlyWhenEverythingWasRead(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	for name, unreadable := range map[string]string{"complete": "", "file": "closed.txt", "folder": "closed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mount := t.TempDir()
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(mount, "closed"), 0o755))
			for _, rel := range []string{"open.txt", "closed.txt", "closed/deep.txt"} {
				testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(mount, rel), []byte("needle\n"), 0o644))
			}
			if unreadable != "" {
				path := filepath.Join(mount, unreadable)
				testutil.FailErr(t, "close "+unreadable, os.Chmod(path, 0))
				t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
			}
			eng, err := consumer.NewEngine(consumer.EngineConfig{
				ViewID:           "view-scoped-" + name,
				Roots:            []layeredfs.RootSpec{{ID: "code", Label: "code", TrunkPath: t.TempDir(), IsPrimary: true}},
				MountedRootPaths: map[string]string{"code": mount},
				BackingDir:       t.TempDir(),
			})
			testutil.FailErr(t, "NewEngine", err)

			res, err := eng.SearchWorkspace(t.Context(), consumer.SearchRequest{Query: "needle", AllowScopedTraversal: true})
			testutil.FailErr(t, "SearchWorkspace", err)
			wantMatches := 3
			if unreadable != "" {
				wantMatches = 2
			}
			if len(res.Matches) != wantMatches || res.IncompleteScope != (unreadable != "") ||
				(res.Coverage == consumer.CoverageComplete) != (unreadable == "") {
				t.Fatalf("matches = %d, incomplete = %v, coverage = %s", len(res.Matches), res.IncompleteScope, res.Coverage)
			}
		})
	}
}

func TestSearchMarksIncompleteScopeWhenCandidateReadFails(t *testing.T) {
	t.Parallel()
	trunk := t.TempDir()
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(trunk, "a.txt"), []byte("needle\n"), 0o644))

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-search-incomplete",
		BackingDir: t.TempDir(),
		Roots:      []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "layeredfs.New", err)
	defer func() { _ = core.ReleaseView() }()

	qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}
	_, err = core.WriteFile(qp, []byte("needle-updated\n"), 0o644)
	testutil.FailErr(t, "WriteFile a.txt", err)
	intact := layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}
	_, err = core.WriteFile(intact, []byte("needle-intact\n"), 0o644)
	testutil.FailErr(t, "WriteFile b.txt", err)

	cpStore, err := checkpoint.NewStore(filepath.Join(t.TempDir(), "cpstore"))
	testutil.FailErr(t, "NewStore", err)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             core,
		Store:            cpStore,
		WorkerID:         "w-search",
		TaskID:           "t-search",
		ProjectID:        "p-search",
		SourceGeneration: "gen-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "NewPublisher", err)
	pubRes, err := pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-search-1"})
	testutil.FailErr(t, "Publish", err)

	// Corrupt/remove the published blob so ReadCheckpointEntry fails with a non-NotExist error
	// (checksum mismatch) when Search inspects the candidate.
	var blobSHA string
	for _, entry := range pubRes.Manifest.Entries {
		if entry.Path == qp {
			blobSHA = entry.Final.SHA256
		}
	}
	blobPath := filepath.Join(cpStore.RootDir(), "blobs", blobSHA)
	testutil.FailErr(t, "chmod blob writable", os.Chmod(blobPath, 0o600))
	testutil.FailErr(t, "corrupt blob bytes", os.WriteFile(blobPath, []byte("corrupted-bytes"), 0o600))

	eng, err := consumer.NewEngine(consumer.EngineConfig{
		ViewID:           "view-search-incomplete",
		Core:             core,
		Roots:            []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
		LowerSourcePaths: map[string]string{"primary": trunk},
		CheckpointStore:  cpStore,
	})
	testutil.FailErr(t, "NewEngine", err)

	res, err := eng.SearchWorkspace(t.Context(), consumer.SearchRequest{
		CheckpointID: "cp-search-1",
		Query:        "needle",
	})
	testutil.FailErr(t, "SearchWorkspace", err)
	if !res.IncompleteScope {
		t.Fatalf("expected IncompleteScope=true when candidate read fails, got %+v", res)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != intact {
		t.Fatalf("matches = %+v, want only the undamaged file", res.Matches)
	}
}
