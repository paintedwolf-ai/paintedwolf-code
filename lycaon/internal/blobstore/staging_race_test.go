package blobstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

const stagingRaceStdinEnv = "PW_STAGING_RACE_STDIN"

type stagingRaceFixture struct {
	ParentPID int    `json:"parent_pid"`
	Root      string `json:"root"`
	WorkerID  int    `json:"worker_id"`
	Iters     int    `json:"iters"`
}

func readParentStagingRaceFixture(r io.Reader, ppid int) (stagingRaceFixture, bool) {
	if r == nil || ppid <= 0 {
		return stagingRaceFixture{}, false
	}
	if f, ok := r.(*os.File); ok {
		fi, err := f.Stat()
		if err != nil {
			return stagingRaceFixture{}, false
		}
		mode := fi.Mode()
		if mode&os.ModeNamedPipe == 0 && !mode.IsRegular() {
			return stagingRaceFixture{}, false
		}
	}
	var fx stagingRaceFixture
	if err := json.NewDecoder(r).Decode(&fx); err != nil {
		return stagingRaceFixture{}, false
	}
	if fx.ParentPID <= 0 || fx.ParentPID != ppid || fx.Root == "" || fx.Iters <= 0 {
		return stagingRaceFixture{}, false
	}
	return fx, true
}

func TestConcurrentCrossProcessWritesShareStagingDir(t *testing.T) {
	root := t.TempDir()
	const workers = 4
	const iters = 80

	type workerResult struct {
		id     int
		output []byte
		err    error
	}

	results := make(chan workerResult, workers)
	var wg sync.WaitGroup
	for id := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			payload, err := json.Marshal(stagingRaceFixture{
				ParentPID: os.Getpid(),
				Root:      root,
				WorkerID:  workerID,
				Iters:     iters,
			})
			if err != nil {
				results <- workerResult{id: workerID, err: err}
				return
			}
			cmd := exec.CommandContext(
				t.Context(),
				os.Args[0],
				"-test.run=^TestStagingRaceWorkerHelper$",
			)
			cmd.Env = append(os.Environ(), stagingRaceStdinEnv+"=1")
			cmd.Stdin = bytes.NewReader(payload)
			out, err := cmd.CombinedOutput()
			results <- workerResult{id: workerID, output: out, err: err}
		}(id)
	}
	wg.Wait()
	close(results)

	for res := range results {
		if res.err != nil {
			t.Errorf("worker %d failed: %v\n%s", res.id, res.err, string(res.output))
		}
	}

	// Verify all four worker processes actually wrote every Put and PutAt entry.
	seenAttachments := map[string]bool{}
	attachmentsRoot := filepath.Join(root, "prompt-attachments")
	testutil.FailErr(t, "walk prompt-attachments", filepath.WalkDir(attachmentsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			seenAttachments[d.Name()] = true
		}
		return nil
	}))
	for id := range workers {
		for i := range iters {
			wantPayload := fmt.Sprintf("worker-%d-iter-%d-payload", id, i)
			wantName := fmt.Sprintf("w%d-%d.txt", id, i)
			if !seenAttachments[wantName] {
				t.Errorf("missing Put attachment %s from worker %d", wantName, id)
			}
			rel := filepath.Join(root, "model-content", fmt.Sprintf("w%d", id), fmt.Sprintf("%d.blob", i))
			raw, err := os.ReadFile(rel)
			testutil.FailErr(t, fmt.Sprintf("read PutAt worker %d iter %d", id, i), err)
			decoded, err := zstdcodec.Decompress(raw)
			testutil.FailErr(t, fmt.Sprintf("decompress PutAt worker %d iter %d", id, i), err)
			if string(decoded) != wantPayload {
				t.Fatalf("PutAt worker %d iter %d body = %q, want %q", id, i, string(decoded), wantPayload)
			}
		}
	}
	if len(seenAttachments) != workers*iters {
		t.Fatalf("Put attachments count = %d, want %d", len(seenAttachments), workers*iters)
	}
}

func TestStagingRaceWorkerHelper(t *testing.T) {
	if os.Getenv(stagingRaceStdinEnv) != "1" {
		return
	}
	fx, ok := readParentStagingRaceFixture(os.Stdin, os.Getppid())
	if !ok {
		t.Fatal("staging race worker helper did not receive valid parent fixture")
	}

	putStore := blobstore.Store{Root: fx.Root, Dir: "prompt-attachments"}
	putAtStore := blobstore.Store{Root: fx.Root}
	limit := bytebound.Materialization(1 << 20)

	for i := range fx.Iters {
		payload := fmt.Sprintf("worker-%d-iter-%d-payload", fx.WorkerID, i)
		name := fmt.Sprintf("w%d-%d.txt", fx.WorkerID, i)

		blob, err := putStore.Put(name, strings.NewReader(payload), limit)
		testutil.FailErr(t, fmt.Sprintf("worker %d put %d", fx.WorkerID, i), err)
		rc, err := putStore.Open(blob)
		testutil.FailErr(t, fmt.Sprintf("worker %d open %d", fx.WorkerID, i), err)
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		testutil.FailErr(t, fmt.Sprintf("worker %d read %d", fx.WorkerID, i), err)
		if string(got) != payload {
			t.Fatalf("worker %d put %d body = %q want %q", fx.WorkerID, i, string(got), payload)
		}

		rel := fmt.Sprintf("model-content/w%d/%d.blob", fx.WorkerID, i)
		_, err = putAtStore.PutAt(context.Background(), rel, bytes.NewBufferString(payload), limit)
		testutil.FailErr(t, fmt.Sprintf("worker %d putAt %d", fx.WorkerID, i), err)
		raw, err := os.ReadFile(filepath.Join(fx.Root, filepath.FromSlash(rel)))
		testutil.FailErr(t, fmt.Sprintf("worker %d read raw %d", fx.WorkerID, i), err)
		decoded, err := zstdcodec.Decompress(raw)
		testutil.FailErr(t, fmt.Sprintf("worker %d decompress %d", fx.WorkerID, i), err)
		if string(decoded) != payload {
			t.Fatalf("worker %d putAt %d body = %q want %q", fx.WorkerID, i, string(decoded), payload)
		}
	}
}

func TestStagingRaceWorkerRequiresParentFixtureAndIgnoresInheritedEnv(t *testing.T) {
	untouched := t.TempDir()
	t.Setenv("LYCAON_BLOBSTORE_STAGING_RACE_ROOT", untouched)
	t.Setenv("LYCAON_BLOBSTORE_STAGING_RACE_WORKER", "0")
	t.Setenv("LYCAON_BLOBSTORE_STAGING_RACE_ITERS", "5")

	if _, ok := readParentStagingRaceFixture(strings.NewReader(""), 1234); ok {
		t.Fatal("empty stdin must not activate staging race worker")
	}

	wrongParent, err := json.Marshal(stagingRaceFixture{
		ParentPID: 9999,
		Root:      untouched,
		WorkerID:  0,
		Iters:     5,
	})
	testutil.FailErr(t, "marshal wrong-parent fixture", err)
	if _, ok := readParentStagingRaceFixture(bytes.NewReader(wrongParent), 1234); ok {
		t.Fatal("fixture from mismatched parent pid must be rejected")
	}

	valid, err := json.Marshal(stagingRaceFixture{
		ParentPID: 1234,
		Root:      untouched,
		WorkerID:  2,
		Iters:     3,
	})
	testutil.FailErr(t, "marshal valid fixture", err)
	got, ok := readParentStagingRaceFixture(bytes.NewReader(valid), 1234)
	if !ok || got.Root != untouched || got.WorkerID != 2 || got.Iters != 3 {
		t.Fatalf("valid parent fixture = (%+v, %v), want accepted", got, ok)
	}

	// Confirm the helper does not write to an inherited env root when invoked normally,
	// and does not touch stdin unless the explicit stdin gate env var is set.
	TestStagingRaceWorkerHelper(t)
	entries, err := os.ReadDir(untouched)
	testutil.FailErr(t, "read untouched dir", err)
	if len(entries) != 0 {
		t.Fatalf("helper wrote %d entries into inherited env root %s", len(entries), untouched)
	}
}
