package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A session whose folders cannot be used is that session's failure. The engine
// starts, and what the other sessions left unfinished is recovered.
func TestEngineStartsBesideSessionsWithUnusableFolders(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "startup-item-failure-token")
	t.Setenv("LYCAON_TEST", "1")

	cfg := recoveryTestConfig(t)
	sink := newRecordingSink()
	cfg.Startup = sink
	stateRoot := filepath.Dir(cfg.DBPath)
	outputRoot := filepath.Join(stateRoot, enginepaths.SessionOutputDirName)
	scratchRoot := filepath.Join(stateRoot, enginepaths.ScratchDirName)

	database, err := db.Open(cfg.DBPath)
	testutil.FailErr(t, "open store", err)
	seed := func(id, name string) {
		testdbseed.InsertSession(t, database, id, "proj-rec")
		_, err := database.ExecContext(t.Context(), `UPDATE sessions SET scratch_name = ? WHERE id = ?`, name, id)
		testutil.FailErr(t, "name "+id, err)
	}
	const (
		pendingID = "11111111-1111-4111-8111-111111111111"
		fileID    = "22222222-2222-4222-8222-222222222222"
		healthyID = "33333333-3333-4333-8333-333333333333"
	)
	// The old work area cannot move: its destination is taken.
	seed(pendingID, "amber-pending")
	for _, dir := range []string{pendingID, "amber-pending"} {
		for _, root := range []string{outputRoot, scratchRoot} {
			testutil.FailErr(t, "make "+dir, os.MkdirAll(filepath.Join(root, dir, "kept"), 0o700))
		}
	}
	seed(fileID, "birch-file")
	for _, root := range []string{outputRoot, scratchRoot} {
		testutil.FailErr(t, "write a file where the folder belongs", os.WriteFile(filepath.Join(root, "birch-file"), []byte("not a folder"), 0o600))
	}

	healthy := &recoveryExportSession{id: healthyID, name: "cedar-healthy", interrupted: true}
	seed(healthy.id, healthy.name)
	healthy.dirs, err = scratch.New(stateRoot).Ensure(healthy.name)
	testutil.FailErr(t, "make healthy folders", err)
	seedInterruptedExport(t, database, healthy, []byte("fetched before the crash\n"))
	statusPath := filepath.Join(outputRoot, healthy.name, scratch.JobOutputsSubdir, "job-1", bgprocess.LiveStatusLeaf)
	live, err := json.Marshal(bgprocess.LiveOutputStatus{Handle: "job-1", State: "live", Running: true, Generation: 1})
	testutil.FailErr(t, "encode live status", err)
	testutil.FailErr(t, "make job folder", os.MkdirAll(filepath.Dir(statusPath), 0o700))
	testutil.FailErr(t, "write live status", os.WriteFile(statusPath, live, 0o600))
	testutil.FailErr(t, "close store", database.Close())

	engine, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build the engine", err)
	t.Cleanup(func() { _ = engine.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()
	<-sink.ready
	sink.mu.Lock()
	port, failed := sink.port, sink.failed
	sink.mu.Unlock()
	if failed != "" || port <= 0 {
		cancel()
		t.Fatalf("engine did not start: %q, port %d: %v", failed, port, <-done)
	}

	raw, err := os.ReadFile(statusPath)
	testutil.FailErr(t, "read the healthy session's job status", err)
	var status bgprocess.LiveOutputStatus
	testutil.FailErr(t, "decode job status", json.Unmarshal(raw, &status))
	if status.Running || !status.Interrupted {
		t.Fatalf("the healthy session's interrupted job was not settled: %+v", status)
	}
	outcomes := scratchexport.FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return healthy.dirs.ExportMeta, nil }}
	outcome, found, err := outcomes.LookupExportOutcome(t.Context(), healthy.id, healthy.invocation)
	testutil.FailErr(t, "look up the healthy session's export", err)
	if !found || !outcome.Succeeded {
		t.Fatalf("the healthy session's interrupted export was not settled: found=%t %+v", found, outcome)
	}
	for _, kept := range []string{filepath.Join(outputRoot, pendingID, "kept"), filepath.Join(outputRoot, "birch-file")} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("a failed session lost what the next start needs: %v", err)
		}
	}
	cancel()
	<-done
}
