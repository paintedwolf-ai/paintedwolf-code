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
	blobSHA := pubRes.Manifest.Entries[0].Final.SHA256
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
}
