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
func generateIS01CanonicalScaleTree(t *testing.T, rootDir string, dirs, filesPerDir int) (int, string) {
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

func measureRootStorage(t *testing.T, cfgDir, projectID string, root Root) (map[string]any, *Catalog, *indexStore, TreeStatus) {
	t.Helper()
	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })

	store, err := catalog.Trees.indexStore(t.Context(), projectID, root)
	testutil.FailErr(t, "admit index store", err)
	if !strings.HasPrefix(store.file, cfgDir+string(filepath.Separator)) {
		t.Fatalf("index DB %q escaped isolated LYCAON_CONFIG_DIR %q", store.file, cfgDir)
	}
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
	t.Cleanup(stopWAL)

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

	beforeWalks := workcount.For("catalog_walks_completed").Count(root.ID)
	beforeFull := workcount.For("catalog_walks_full").Count(root.ID)
	usageBefore := sampleProcessUsage()
	coldStart := time.Now()

	var reader *IndexReader
	var status TreeStatus
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); {
		reader, status, err = catalog.Trees.OpenIndex(t.Context(), projectID, root, 500*time.Millisecond)
		testutil.FailErr(t, "open persistent index", err)
		if reader != nil {
			if status.Complete {
				break
			}
			_ = reader.Close()
			reader = nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	coldDur := time.Since(coldStart)
	usageAfter := sampleProcessUsage()
	coldCPU := usageAfter.CPUSec - usageBefore.CPUSec
	stopWAL()

	if verr, ok := walStatErr.Load().(error); ok && verr != nil {
		t.Fatalf("stat WAL %s failed: %v", targetWAL, verr)
	}
	if walSamples.Load() == 0 {
		t.Fatalf("WAL sampler recorded zero samples for %s", targetWAL)
	}
	if reader == nil || !status.Complete {
		t.Fatalf("persistent index did not complete: status=%+v", status)
	}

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

	metrics := map[string]any{
		"isolated_config_dir":   cfgDir,
		"files":                 fileCount,
		"cold_build_ms":         float64(coldDur.Microseconds()) / 1000.0,
		"cold_cpu_s":            coldCPU,
		"cold_io_in_blocks":     usageAfter.InBlocks - usageBefore.InBlocks,
		"cold_io_out_blocks":    usageAfter.OutBlocks - usageBefore.OutBlocks,
		"cold_io_read_bytes":    usageAfter.ReadBytes - usageBefore.ReadBytes,
		"cold_io_write_bytes":   usageAfter.WriteBytes - usageBefore.WriteBytes,
		"walks_completed_delta": walksDelta,
		"walks_full_delta":      fullDelta,
		"index_db_pre_bytes":    preInfo.Size(),
		"peak_wal_bytes":        peakWAL.Load(),
		"peak_temp_bytes":       peakTemp.Load(),
		"wal_samples":           walSamples.Load(),
		"wal_nonzero_samples":   walNonZero.Load(),
		"schema_objects":        schemaObjs,
	}
	return metrics, catalog, store, status
}

func readCatalogSchemaObjects(t *testing.T, reader *IndexReader) []string {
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

func checkpointAfterDrain(t *testing.T, catalog *Catalog, store *indexStore, metrics map[string]any) {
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
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	dirs, filesPerDir := 20, 50
	if os.Getenv("PW_IS01_SCALE") == "100k" {
		dirs, filesPerDir = 1000, 100
	}
	rootDir := filepath.Join(t.TempDir(), "checkout")
	totalFiles, fixtureHash := generateIS01CanonicalScaleTree(t, rootDir, dirs, filesPerDir)

	root := Root{ID: "is01-r1", Path: rootDir}
	metrics, catalog, store, status := measureRootStorage(t, cfgDir, "is01-baseline", root)
	if metrics["files"].(int) != totalFiles {
		t.Fatalf("indexed file count=%d, want %d", metrics["files"].(int), totalFiles)
	}
	metrics["fixture_sha256"] = fixtureHash

	// Incremental update measurement: add one file and notify the catalog with structural path.
	incTarget := filepath.Join(rootDir, "d0000", "inc_added.go")
	testutil.FailErr(t, "add file for incremental build", os.WriteFile(incTarget, []byte("package d0000\n\nfunc IncAdded() int { return 999 }\n"), 0o644))
	incFullBefore := workcount.For("catalog_walks_full").Count(root.ID)
	incUsageBefore := sampleProcessUsage()
	incStart := time.Now()
	catalog.InvalidateRootChange(rootDir, []string{"d0000/inc_added.go"}, repochange.StructuralPathSet{Paths: []string{"d0000/inc_added.go"}})
	incAdvanced := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		incReader, incStatus, err := catalog.Trees.OpenIndex(t.Context(), "is01-baseline", root, 200*time.Millisecond)
		testutil.FailErr(t, "reopen after incremental change", err)
		if incReader != nil {
			_ = incReader.Close()
			if incStatus.Complete && incStatus.Revision > status.Revision {
				incAdvanced = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	incDur := time.Since(incStart)
	incUsageAfter := sampleProcessUsage()
	incCPU := incUsageAfter.CPUSec - incUsageBefore.CPUSec
	incFullDelta := workcount.For("catalog_walks_full").Count(root.ID) - incFullBefore
	if !incAdvanced {
		t.Fatalf("incremental update did not advance revision from %d", status.Revision)
	}
	if incFullDelta != 0 {
		t.Fatalf("expected 0 full walks on named incremental change, got %d", incFullDelta)
	}
	metrics["incremental_ms"] = float64(incDur.Microseconds()) / 1000.0
	metrics["incremental_cpu_s"] = incCPU
	metrics["incremental_io_in_blocks"] = incUsageAfter.InBlocks - incUsageBefore.InBlocks
	metrics["incremental_io_out_blocks"] = incUsageAfter.OutBlocks - incUsageBefore.OutBlocks
	metrics["incremental_io_read_bytes"] = incUsageAfter.ReadBytes - incUsageBefore.ReadBytes
	metrics["incremental_io_write_bytes"] = incUsageAfter.WriteBytes - incUsageBefore.WriteBytes
	metrics["incremental_full_delta"] = incFullDelta
	checkpointAfterDrain(t, catalog, store, metrics)

	// Opt-in real clean linked Painted Wolf checkout measurement (zero source mutation,
	// including git worktree identity and named-path incremental invalidation).
	if linkedPath := os.Getenv("PW_IS01_LINKED_CHECKOUT"); linkedPath != "" {
		linkedCfg := t.TempDir()
		t.Setenv("LYCAON_CONFIG_DIR", linkedCfg)
		linkedRoot := Root{ID: "is01-linked-real", Path: linkedPath}
		linkedMetrics, linkedCatalog, linkedStore, linkedStatus := measureRootStorage(t, linkedCfg, "is01-linked-real", linkedRoot)

		// Exercise named incremental invalidation on a tracked path without editing the checkout.
		lIncFullBefore := workcount.For("catalog_walks_full").Count(linkedRoot.ID)
		lIncUsageBefore := sampleProcessUsage()
		lIncStart := time.Now()
		linkedCatalog.InvalidateRootChange(linkedPath, []string{"README.md"}, repochange.StructuralPathSet{Paths: []string{"README.md"}})
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
			r, st, err := linkedCatalog.Trees.OpenIndex(t.Context(), "is01-linked-real", linkedRoot, 200*time.Millisecond)
			testutil.FailErr(t, "reopen linked checkout after named invalidation", err)
			if r != nil {
				_ = r.Close()
				if st.Complete && st.Revision > linkedStatus.Revision {
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		lIncDur := time.Since(lIncStart)
		lIncUsageAfter := sampleProcessUsage()
		linkedMetrics["incremental_ms"] = float64(lIncDur.Microseconds()) / 1000.0
		linkedMetrics["incremental_cpu_s"] = lIncUsageAfter.CPUSec - lIncUsageBefore.CPUSec
		linkedMetrics["incremental_io_in_blocks"] = lIncUsageAfter.InBlocks - lIncUsageBefore.InBlocks
		linkedMetrics["incremental_io_out_blocks"] = lIncUsageAfter.OutBlocks - lIncUsageBefore.OutBlocks
		linkedMetrics["incremental_io_read_bytes"] = lIncUsageAfter.ReadBytes - lIncUsageBefore.ReadBytes
		linkedMetrics["incremental_io_write_bytes"] = lIncUsageAfter.WriteBytes - lIncUsageBefore.WriteBytes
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

	t.Logf("IS01 storage baseline (canonical seed-701): hash=%s files=%d cold=%.1fms cold_cpu=%.3fs inc=%.2fms inc_cpu=%.3fs inc_full_delta=%d checkpointed_db=%d peak_wal=%d wal_samples=%d",
		fixtureHash[:12], metrics["files"].(int), metrics["cold_build_ms"].(float64), metrics["cold_cpu_s"].(float64),
		metrics["incremental_ms"].(float64), incCPU, incFullDelta, metrics["index_db_checked_bytes"].(int64), metrics["peak_wal_bytes"].(int64), metrics["wal_samples"].(int64))

	if receiptDir := os.Getenv("PW_IS01_RECEIPT_DIR"); receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
		payload, err := json.MarshalIndent(metrics, "", "  ")
		testutil.FailErr(t, "marshal storage baseline", err)
		testutil.FailErr(t, "write storage baseline", os.WriteFile(filepath.Join(receiptDir, "storage-baseline.json"), payload, 0o644))
	}
}
