package sourcecatalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// generateIS01CanonicalScaleTree matches programtest.GenerateScaleCorpus (seed 701)
// identically so storage and command baselines share the exact same fixture & SHA-256.
func generateIS01CanonicalScaleTree(t testing.TB, rootDir string, dirs, filesPerDir int) (int, string) {
	t.Helper()
	const seed uint64 = 701
	targetCount := min(10, dirs)
	sharedDecl := min(250, dirs*filesPerDir)
	testutil.FailErr(t, "mkdir root", os.MkdirAll(rootDir, 0o755))

	type dirRank struct {
		dir  int
		rank [32]byte
	}
	ranks := make([]dirRank, dirs)
	for d := 0; d < dirs; d++ {
		ranks[d] = dirRank{dir: d, rank: sha256.Sum256([]byte(fmt.Sprintf("%d:%04d", seed, d)))}
	}
	sort.Slice(ranks, func(i, j int) bool {
		for k := range 32 {
			if ranks[i].rank[k] != ranks[j].rank[k] {
				return ranks[i].rank[k] < ranks[j].rank[k]
			}
		}
		return ranks[i].dir < ranks[j].dir
	})
	targetDirs := make(map[int]int, targetCount)
	for i := 0; i < targetCount && i < len(ranks); i++ {
		targetDirs[ranks[i].dir] = i
	}

	hasher := sha256.New()
	halfPerDir := filesPerDir / 2
	seq := 0
	for d := 0; d < dirs; d++ {
		dirRel := fmt.Sprintf("d%04d", d)
		dirAbs := filepath.Join(rootDir, dirRel)
		testutil.FailErr(t, "mkdir dir", os.MkdirAll(dirAbs, 0o755))
		targetIdx, isTargetDir := targetDirs[d]
		for f := 0; f < filesPerDir; f++ {
			var name string
			if isTargetDir {
				switch {
				case f == 0:
					name = fmt.Sprintf("crossbar_target_%02d.go", targetIdx)
				case f <= halfPerDir:
					name = fmt.Sprintf("half_f%06d.go", seq)
				default:
					name = fmt.Sprintf("rest_f%06d.go", seq)
				}
			} else if f < halfPerDir {
				name = fmt.Sprintf("half_f%06d.go", seq)
			} else {
				name = fmt.Sprintf("rest_f%06d.go", seq)
			}
			rel := dirRel + "/" + name
			declName := fmt.Sprintf("Sym%06d", seq)
			if seq < sharedDecl {
				declName = fmt.Sprintf("SearchSourceItem%03d", seq)
			}
			body := fmt.Sprintf("package %s\n\nfunc %s() int { return %d }\n", dirRel, declName, seq)
			if isTargetDir && f == 0 {
				body += "// xqztarget marker\n"
			}
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dirAbs, name), []byte(body), 0o644))
			_, _ = fmt.Fprintf(hasher, "%s\x00%s\x00", rel, body)
			seq++
		}
	}
	return seq, hex.EncodeToString(hasher.Sum(nil))
}

// awaitStorageReader returns a settled, complete pinned generation. Waiting for
// Refreshing to clear ensures publishFinal has incremented the completed walk
// counter and settled the observed epoch. After an invalidation, the old
// complete revision is not evidence of fresh work.
func awaitStorageReader(t testing.TB, catalog *Catalog, projectID string, root Root, previous *TreeStatus) (*IndexReader, TreeStatus) {
	t.Helper()
	step := "complete index for " + projectID
	if previous != nil {
		step += fmt.Sprintf(" after revision %d", previous.Revision)
	}
	var ready *IndexReader
	var last TreeStatus
	testutil.WaitFor(t, step, func() bool {
		reader, status, err := catalog.Trees.OpenIndex(t.Context(), projectID, root, 0)
		if err != nil {
			t.Fatalf("%s: %v (last status %+v)", step, err, last)
		}
		if status.State != last.State || status.Complete != last.Complete ||
			status.Refreshing != last.Refreshing || status.Error != last.Error {
			t.Logf("%s catalog transition: %+v", projectID, status)
		}
		last = status
		if reader != nil {
			if status.Complete && !status.Refreshing && (previous == nil || status.Revision > previous.Revision) {
				ready = reader
				return true
			}
			testutil.FailErr(t, "close intermediate storage reader", reader.Close())
		}
		if status.State == StateFailed {
			t.Fatalf("%s: %+v", step, status)
		}
		return false
	})
	return ready, last
}

func measureRootStorage(t testing.TB, observe storageObserver, cfgDir, projectID string, root Root) (map[string]any, *Catalog, *indexStore, TreeStatus) {
	t.Helper()
	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })

	store, err := catalog.Trees.indexStore(t.Context(), projectID, root)
	testutil.FailErr(t, "admit index store", err)
	if !strings.HasPrefix(store.file, cfgDir+string(filepath.Separator)) {
		t.Fatalf("index DB %q escaped isolated LYCAON_CONFIG_DIR %q", store.file, cfgDir)
	}
	beforeWalks := workcount.For("catalog_walks_completed").Count(root.ID)
	beforeFull := workcount.For("catalog_walks_full").Count(root.ID)
	metrics := make(map[string]any)
	finish := observe("cold", store)

	reader, status := awaitStorageReader(t, catalog, projectID, root, nil)
	finish(metrics)

	walksDelta := workcount.For("catalog_walks_completed").Count(root.ID) - beforeWalks
	fullDelta := workcount.For("catalog_walks_full").Count(root.ID) - beforeFull
	if walksDelta < 1 {
		_ = reader.Close()
		t.Fatalf("expected >=1 completed catalog walk, got %d", walksDelta)
	}

	fileCount, err := reader.FileCount(t.Context(), FileScope{Audience: AgentAudience, IncludeHidden: true})
	testutil.FailErr(t, "indexed file count", err)

	schemaObjs := readCatalogSchemaObjects(t, reader)
	testutil.FailErr(t, "close index reader", reader.Close())

	for _, obj := range schemaObjs {
		lower := strings.ToLower(obj)
		if strings.Contains(lower, "trigram") || strings.Contains(lower, "gram") {
			t.Fatalf("unexpected persistent trigram schema object: %s", obj)
		}
	}

	preInfo, err := os.Stat(store.file)
	testutil.FailErr(t, "stat index db pre-checkpoint", err)

	metrics["isolated_config_dir"] = cfgDir
	metrics["files"] = fileCount
	metrics["walks_completed_delta"] = walksDelta
	metrics["walks_full_delta"] = fullDelta
	metrics["index_db_pre_bytes"] = preInfo.Size()
	metrics["schema_objects"] = schemaObjs
	return metrics, catalog, store, status
}

func readCatalogSchemaObjects(t testing.TB, reader *IndexReader) []string {
	t.Helper()
	rows, err := reader.tx.QueryContext(t.Context(), `SELECT type || ':' || name FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	testutil.FailErr(t, "query sqlite_master", err)
	defer func() { testutil.FailErr(t, "close schema rows", rows.Close()) }()
	var schemaObjs []string
	for rows.Next() {
		var obj string
		testutil.FailErr(t, "scan schema object", rows.Scan(&obj))
		schemaObjs = append(schemaObjs, obj)
	}
	testutil.FailErr(t, "schema rows err", rows.Err())
	return schemaObjs
}

func checkpointAfterDrain(t testing.TB, catalog *Catalog, store *indexStore, metrics map[string]any) {
	t.Helper()
	testutil.FailErr(t, "drain catalog before checkpoint", catalog.Drain(t.Context()))
	dbConn, err := sql.Open("sqlite", store.file)
	testutil.FailErr(t, "open index db for checkpoint", err)
	var busy, logPages, checkpointed int
	testutil.FailErr(t, "wal_checkpoint(TRUNCATE)", dbConn.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed))
	testutil.FailErr(t, "close checkpoint conn", dbConn.Close())
	if busy != 0 {
		t.Fatalf("wal_checkpoint(TRUNCATE) reported busy=%d (log=%d checkpointed=%d)", busy, logPages, checkpointed)
	}
	postInfo, err := os.Stat(store.file)
	testutil.FailErr(t, "stat index db post-checkpoint", err)
	var structBytes int64
	if sInfo, serr := os.Stat(store.structureFile); serr == nil {
		structBytes = sInfo.Size()
	}
	metrics["index_db_checked_bytes"] = postInfo.Size()
	metrics["checkpoint_busy"] = busy
	metrics["checkpoint_log_pages"] = logPages
	metrics["checkpointed_pages"] = checkpointed
	metrics["structure_file_bytes"] = structBytes
}

// TestIS01CatalogStorageBaseline exercises the real persistent TreeStores SQLite
// index isolated under LYCAON_CONFIG_DIR over the canonical seed-701 corpus
// (plus an optional real clean linked Painted Wolf checkout when PW_IS01_LINKED_CHECKOUT is set).
func TestIS01CatalogStorageBaseline(t *testing.T) {
	runStorageBaseline(t, func(string, *indexStore) func(map[string]any) {
		return func(map[string]any) {}
	})
}

func TestAwaitStorageReaderWaitsForFinalPublish(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	rootDir := filepath.Join(t.TempDir(), "checkout")
	generateIS01CanonicalScaleTree(t, rootDir, 2, 4)

	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })

	root := Root{ID: "is01-final-publish-barrier", Path: rootDir}
	store, err := catalog.Trees.indexStore(t.Context(), "is01-barrier", root)
	testutil.FailErr(t, "admit index store", err)

	initialReader, initialStatus := awaitStorageReader(t, catalog, "is01-barrier", root, nil)
	testutil.FailErr(t, "close initial reader", initialReader.Close())

	beforeWalks := workcount.For("catalog_walks_completed").Count(root.ID)
	reached := make(chan struct{})
	release := make(chan struct{})
	var reachOnce sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	store.mu.Lock()
	store.walkBeforePublishFinal = func() {
		reachOnce.Do(func() {
			close(reached)
			<-release
		})
	}
	store.mu.Unlock()

	incTarget := filepath.Join(rootDir, "d0000", "barrier_added.go")
	testutil.FailErr(t, "write incremental file", os.WriteFile(incTarget, []byte("package d0000\n\nfunc BarrierAdded() int { return 1 }\n"), 0o644))
	catalog.InvalidateRootChange(rootDir, []string{"d0000/barrier_added.go"}, repochange.StructuralPathSet{Paths: []string{"d0000/barrier_added.go"}})

	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for walk to reach final-publish barrier")
	}

	probeReader, probeStatus, err := catalog.Trees.OpenIndex(t.Context(), "is01-barrier", root, 0)
	testutil.FailErr(t, "probe index at barrier", err)
	if probeReader == nil {
		t.Fatalf("expected readable generation at barrier, got nil (status=%+v)", probeStatus)
	}
	testutil.FailErr(t, "close probe reader", probeReader.Close())
	if !probeStatus.Complete || !probeStatus.Refreshing || probeStatus.Revision <= initialStatus.Revision {
		t.Fatalf("expected Complete=true, Refreshing=true, Revision>%d at barrier; got %+v", initialStatus.Revision, probeStatus)
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - beforeWalks; got != 0 {
		t.Fatalf("expected 0 completed walks before publishFinal, got %d", got)
	}

	type waitResult struct {
		reader *IndexReader
		status TreeStatus
	}
	done := make(chan waitResult, 1)
	go func() {
		r, st := awaitStorageReader(t, catalog, "is01-barrier", root, &initialStatus)
		done <- waitResult{reader: r, status: st}
	}()

	select {
	case res := <-done:
		_ = res.reader.Close()
		walksDelta := workcount.For("catalog_walks_completed").Count(root.ID) - beforeWalks
		t.Fatalf("awaitStorageReader returned before publishFinal while barrier held (status=%+v, walks_delta=%d)", res.status, walksDelta)
	case <-time.After(100 * time.Millisecond):
	}

	unblock()

	var res waitResult
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for awaitStorageReader after releasing barrier")
	}
	testutil.FailErr(t, "close final reader", res.reader.Close())
	if !res.status.Complete || res.status.Refreshing || res.status.Revision <= initialStatus.Revision {
		t.Fatalf("expected settled complete status after barrier release, got %+v", res.status)
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - beforeWalks; got < 1 {
		t.Fatalf("expected >=1 completed catalog walk after publishFinal, got %d", got)
	}
}

type storageObserver func(phase string, store *indexStore) func(map[string]any)

func BenchmarkIS01CatalogStorageBaseline(b *testing.B) {
	for range b.N {
		runStorageBaseline(b, func(phase string, store *indexStore) func(map[string]any) {
			var finishWAL func(map[string]any)
			if store != nil {
				finishWAL = sampleWAL(b, store)
			}
			before := sampleProcessUsage()
			start := time.Now()
			return func(metrics map[string]any) {
				elapsed := time.Since(start)
				after := sampleProcessUsage()
				if finishWAL != nil {
					finishWAL(metrics)
				}
				key := phase + "_ms"
				if phase == "cold" {
					key = "cold_build_ms"
				}
				metrics[key] = float64(elapsed.Microseconds()) / 1000
				metrics[phase+"_cpu_s"] = after.CPUSec - before.CPUSec
				metrics[phase+"_io_in_blocks"] = after.InBlocks - before.InBlocks
				metrics[phase+"_io_out_blocks"] = after.OutBlocks - before.OutBlocks
				metrics[phase+"_io_read_bytes"] = after.ReadBytes - before.ReadBytes
				metrics[phase+"_io_write_bytes"] = after.WriteBytes - before.WriteBytes
				b.Logf("%s elapsed=%v cpu_s=%.3f", phase, elapsed, after.CPUSec-before.CPUSec)
			}
		})
	}
}

func runStorageBaseline(t testing.TB, observe storageObserver) {
	t.Helper()
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	dirs, filesPerDir := 20, 50
	if os.Getenv("PW_IS01_SCALE") == "100k" {
		dirs, filesPerDir = 1000, 100
	}
	rootDir := filepath.Join(t.TempDir(), "checkout")
	totalFiles, fixtureHash := generateIS01CanonicalScaleTree(t, rootDir, dirs, filesPerDir)

	root := Root{ID: "is01-r1", Path: rootDir}
	metrics, catalog, store, status := measureRootStorage(t, observe, cfgDir, "is01-baseline", root)
	if metrics["files"].(int) != totalFiles {
		t.Fatalf("indexed file count=%d, want %d", metrics["files"].(int), totalFiles)
	}
	metrics["fixture_sha256"] = fixtureHash

	// Incremental update measurement: add one file and notify the catalog with structural path.
	incTarget := filepath.Join(rootDir, "d0000", "inc_added.go")
	testutil.FailErr(t, "add file for incremental build", os.WriteFile(incTarget, []byte("package d0000\n\nfunc IncAdded() int { return 999 }\n"), 0o644))
	incFullBefore := workcount.For("catalog_walks_full").Count(root.ID)
	finish := observe("incremental", nil)
	catalog.InvalidateRootChange(rootDir, []string{"d0000/inc_added.go"}, repochange.StructuralPathSet{Paths: []string{"d0000/inc_added.go"}})
	incReader, _ := awaitStorageReader(t, catalog, "is01-baseline", root, &status)
	testutil.FailErr(t, "close incremental reader", incReader.Close())
	finish(metrics)
	incFullDelta := workcount.For("catalog_walks_full").Count(root.ID) - incFullBefore
	if incFullDelta != 0 {
		t.Fatalf("expected 0 full walks on named incremental change, got %d", incFullDelta)
	}
	metrics["incremental_full_delta"] = incFullDelta
	checkpointAfterDrain(t, catalog, store, metrics)

	// Opt-in real clean linked Painted Wolf checkout measurement (zero source mutation,
	// including git worktree identity and named-path incremental invalidation).
	if linkedPath := os.Getenv("PW_IS01_LINKED_CHECKOUT"); linkedPath != "" {
		linkedCfg := t.TempDir()
		t.Setenv("LYCAON_CONFIG_DIR", linkedCfg)
		linkedRoot := Root{ID: "is01-linked-real", Path: linkedPath}
		linkedMetrics, linkedCatalog, linkedStore, linkedStatus := measureRootStorage(t, observe, linkedCfg, "is01-linked-real", linkedRoot)

		// Exercise named incremental invalidation on a tracked path without editing the checkout.
		lIncFullBefore := workcount.For("catalog_walks_full").Count(linkedRoot.ID)
		finishLinked := observe("incremental", nil)
		linkedCatalog.InvalidateRootChange(linkedPath, []string{"README.md"}, repochange.StructuralPathSet{Paths: []string{"README.md"}})
		linkedReader, _ := awaitStorageReader(t, linkedCatalog, "is01-linked-real", linkedRoot, &linkedStatus)
		testutil.FailErr(t, "close linked checkout reader", linkedReader.Close())
		finishLinked(linkedMetrics)
		linkedMetrics["incremental_full_delta"] = workcount.For("catalog_walks_full").Count(linkedRoot.ID) - lIncFullBefore

		checkpointAfterDrain(t, linkedCatalog, linkedStore, linkedMetrics)
		linkedMetrics["checkout_path"] = linkedPath
		if gi, gerr := os.Lstat(filepath.Join(linkedPath, ".git")); gerr == nil {
			linkedMetrics["is_linked_worktree"] = !gi.IsDir()
		}
		if out, gerr := exec.Command("git", "-C", linkedPath, "rev-parse", "HEAD").Output(); gerr == nil {
			linkedMetrics["git_head"] = strings.TrimSpace(string(out))
		}
		if out, gerr := exec.Command("git", "-C", linkedPath, "rev-parse", "HEAD^{tree}").Output(); gerr == nil {
			linkedMetrics["git_tree"] = strings.TrimSpace(string(out))
		}
		if out, gerr := exec.Command("git", "-C", linkedPath, "status", "--porcelain").Output(); gerr == nil {
			linkedMetrics["git_clean"] = len(strings.TrimSpace(string(out))) == 0
		}
		metrics["real_linked_checkout"] = linkedMetrics
	}

	t.Logf("fixture=%s files=%d incremental_full_walks=%d checkpointed_bytes=%d", fixtureHash[:12], totalFiles, incFullDelta, metrics["index_db_checked_bytes"])

	if receiptDir := os.Getenv("PW_IS01_RECEIPT_DIR"); receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
		payload, err := json.MarshalIndent(metrics, "", "  ")
		testutil.FailErr(t, "marshal storage baseline", err)
		testutil.FailErr(t, "write storage baseline", os.WriteFile(filepath.Join(receiptDir, "storage-baseline.json"), payload, 0o644))
	}
}

func sampleWAL(b *testing.B, store *indexStore) func(map[string]any) {
	targetWAL := store.file + "-wal"

	var peakWAL, peakTemp, walSamples, walNonZero atomic.Int64
	var walStatErr atomic.Value
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	var stopOnce sync.Once
	stopWAL := func() {
		stopOnce.Do(func() {
			close(stopPoll)
			<-pollDone
		})
	}
	b.Cleanup(stopWAL)

	storeDir := filepath.Dir(store.file)
	go func() {
		defer close(pollDone)
		sample := func() {
			walSamples.Add(1)
			info, serr := os.Stat(targetWAL)
			if serr == nil {
				sz := info.Size()
				if sz > 0 {
					walNonZero.Add(1)
				}
				for {
					cur := peakWAL.Load()
					if sz <= cur || peakWAL.CompareAndSwap(cur, sz) {
						break
					}
				}
			} else if !os.IsNotExist(serr) {
				walStatErr.Store(serr)
			}
			// Measure non-DB, non-WAL temporary storage (e.g. -shm, -journal, staging .tmp) separately.
			if entries, derr := os.ReadDir(storeDir); derr == nil {
				var tempBytes int64
				for _, e := range entries {
					full := filepath.Join(storeDir, e.Name())
					if full == store.file || full == targetWAL || full == store.structureFile {
						continue
					}
					if fi, ierr := e.Info(); ierr == nil && !fi.IsDir() {
						tempBytes += fi.Size()
					}
				}
				for {
					cur := peakTemp.Load()
					if tempBytes <= cur || peakTemp.CompareAndSwap(cur, tempBytes) {
						break
					}
				}
			}
		}
		sample()
		ticker := time.NewTicker(1 * time.Millisecond)
		defer ticker.Stop()
		for {
			sample()
			select {
			case <-stopPoll:
				return
			case <-ticker.C:
			}
		}
	}()

	return func(metrics map[string]any) {
		stopWAL()
		if err, ok := walStatErr.Load().(error); ok {
			b.Fatalf("stat WAL %s failed: %v", targetWAL, err)
		}
		metrics["peak_wal_bytes"] = peakWAL.Load()
		metrics["peak_temp_bytes"] = peakTemp.Load()
		metrics["wal_samples"] = walSamples.Load()
		metrics["wal_nonzero_samples"] = walNonZero.Load()
	}
}
