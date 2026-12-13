package sourcecatalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

func generateIS01ScaleFiles(t *testing.T, rootDir string, dirs, filesPerDir int) int {
	t.Helper()
	testutil.FailErr(t, "mkdir root", os.MkdirAll(rootDir, 0o755))
	seq := 0
	for d := 0; d < dirs; d++ {
		dirRel := fmt.Sprintf("d%04d", d)
		dirAbs := filepath.Join(rootDir, dirRel)
		testutil.FailErr(t, "mkdir dir", os.MkdirAll(dirAbs, 0o755))
		for f := 0; f < filesPerDir; f++ {
			name := fmt.Sprintf("half_f%06d.go", seq)
			if f >= filesPerDir/2 {
				name = fmt.Sprintf("rest_f%06d.go", seq)
			}
			body := fmt.Sprintf("package %s\n\nfunc Sym%06d() int { return %d }\n", dirRel, seq, seq)
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dirAbs, name), []byte(body), 0o644))
			seq++
		}
	}
	return seq
}

func cpuTimeSeconds() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 + float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
}

// TestIS01CatalogStorageBaseline exercises the real persistent TreeStores SQLite
// index isolated under LYCAON_CONFIG_DIR, verifying confinement, pre-write WAL
// peak sampling, sqlite_master schema (zero path-trigram tables), cold + incremental
// build CPU/wall work, and linked-checkout storage.
func TestIS01CatalogStorageBaseline(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	dirs, filesPerDir := 20, 50
	if os.Getenv("PW_IS01_SCALE") == "100k" {
		dirs, filesPerDir = 1000, 100
	}
	rootDir := filepath.Join(t.TempDir(), "checkout")
	totalFiles := generateIS01ScaleFiles(t, rootDir, dirs, filesPerDir)

	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	root := Root{ID: "is01-r1", Path: rootDir}

	// Admit store metadata BEFORE starting writes so we sample the exact WAL path
	// and verify strict confinement under cfgDir.
	store, err := catalog.Trees.indexStore(t.Context(), "is01-baseline", root)
	testutil.FailErr(t, "admit index store", err)
	if !strings.HasPrefix(store.file, cfgDir+string(filepath.Separator)) {
		t.Fatalf("index DB %q escaped isolated LYCAON_CONFIG_DIR %q", store.file, cfgDir)
	}
	targetWAL := store.file + "-wal"

	var peakWAL, walSamples, walNonZero atomic.Int64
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
	cpuBefore := cpuTimeSeconds()
	coldStart := time.Now()

	var reader *IndexReader
	var status TreeStatus
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); {
		reader, status, err = catalog.Trees.OpenIndex(t.Context(), "is01-baseline", root, 500*time.Millisecond)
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
	coldCPU := cpuTimeSeconds() - cpuBefore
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
		t.Fatalf("expected >=1 completed catalog walk, got %d", walksDelta)
	}

	fileCount, err := reader.FileCount(t.Context(), FileScope{Audience: AgentAudience, IncludeHidden: true})
	testutil.FailErr(t, "indexed file count", err)
	if fileCount != totalFiles {
		_ = reader.Close()
		t.Fatalf("indexed file count=%d, want %d", fileCount, totalFiles)
	}

	rows, err := reader.tx.QueryContext(t.Context(), `SELECT type || ':' || name FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	testutil.FailErr(t, "query sqlite_master", err)
	var schemaObjs []string
	for rows.Next() {
		var obj string
		testutil.FailErr(t, "scan schema object", rows.Scan(&obj))
		schemaObjs = append(schemaObjs, obj)
	}
	testutil.FailErr(t, "schema rows err", rows.Err())
	testutil.FailErr(t, "close schema rows", rows.Close())
	testutil.FailErr(t, "close index reader", reader.Close())

	for _, obj := range schemaObjs {
		lower := strings.ToLower(obj)
		if strings.Contains(lower, "trigram") || strings.Contains(lower, "gram") {
			t.Fatalf("unexpected persistent trigram schema object: %s", obj)
		}
	}

	// Incremental update measurement: add one file and notify the catalog with structural path.
	incTarget := filepath.Join(rootDir, "d0000", "inc_added.go")
	testutil.FailErr(t, "add file for incremental build", os.WriteFile(incTarget, []byte("package d0000\n\nfunc IncAdded() int { return 999 }\n"), 0o644))
	incFullBefore := workcount.For("catalog_walks_full").Count(root.ID)
	incCPUBefore := cpuTimeSeconds()
	incStart := time.Now()
	catalog.InvalidateRootChange(rootDir, []string{"d0000/inc_added.go"}, repochange.StructuralPathSet{Paths: []string{"d0000/inc_added.go"}})
	var incReader *IndexReader
	var incStatus TreeStatus
	incAdvanced := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		incReader, incStatus, err = catalog.Trees.OpenIndex(t.Context(), "is01-baseline", root, 200*time.Millisecond)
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
	incCPU := cpuTimeSeconds() - incCPUBefore
	incFullDelta := workcount.For("catalog_walks_full").Count(root.ID) - incFullBefore
	if !incAdvanced {
		t.Fatalf("incremental update did not advance revision from %d", status.Revision)
	}
	if incFullDelta != 0 {
		t.Fatalf("expected 0 full walks on named incremental change, got %d", incFullDelta)
	}

	// Checkpoint and measure final DB bytes separately from peak WAL.
	preInfo, err := os.Stat(store.file)
	testutil.FailErr(t, "stat index db pre-checkpoint", err)
	dbConn, err := sql.Open("sqlite", store.file)
	testutil.FailErr(t, "open index db for checkpoint", err)
	var busy, logPages, checkpointed int
	testutil.FailErr(t, "wal_checkpoint(TRUNCATE)", dbConn.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed))
	testutil.FailErr(t, "close checkpoint conn", dbConn.Close())
	postInfo, err := os.Stat(store.file)
	testutil.FailErr(t, "stat index db post-checkpoint", err)

	var structBytes int64
	if sInfo, serr := os.Stat(store.structureFile); serr == nil {
		structBytes = sInfo.Size()
	}

	// Linked-checkout storage check (second attached root in the same isolated config dir).
	linkedDir := filepath.Join(t.TempDir(), "linked-checkout")
	linkedFiles := generateIS01ScaleFiles(t, linkedDir, 5, 20)
	linkedRoot := Root{ID: "is01-linked", Path: linkedDir}
	var linkedReader *IndexReader
	var linkedStatus TreeStatus
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		linkedReader, linkedStatus, err = catalog.Trees.OpenIndex(t.Context(), "is01-baseline", linkedRoot, 200*time.Millisecond)
		testutil.FailErr(t, "open linked checkout index", err)
		if linkedReader != nil {
			if linkedStatus.Complete {
				break
			}
			_ = linkedReader.Close()
			linkedReader = nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	if linkedReader == nil || !linkedStatus.Complete {
		t.Fatalf("linked checkout index did not complete: status=%+v", linkedStatus)
	}
	linkedCount, err := linkedReader.FileCount(t.Context(), FileScope{Audience: AgentAudience, IncludeHidden: true})
	testutil.FailErr(t, "linked file count", err)
	linkedStoreFile := linkedReader.store.file
	testutil.FailErr(t, "close linked reader", linkedReader.Close())
	if linkedCount != linkedFiles {
		t.Fatalf("linked checkout file count=%d, want %d", linkedCount, linkedFiles)
	}
	if !strings.HasPrefix(linkedStoreFile, cfgDir+string(filepath.Separator)) {
		t.Fatalf("linked index DB %q escaped isolated LYCAON_CONFIG_DIR %q", linkedStoreFile, cfgDir)
	}

	t.Logf("IS01 storage baseline (isolated): files=%d cold=%s cold_cpu=%.3fs inc=%s inc_cpu=%.3fs inc_full_delta=%d walks=%d full=%d pre_db=%d checkpointed_db=%d peak_wal=%d wal_samples=%d wal_nonzero=%d struct_bytes=%d linked_files=%d schema_objects=%d",
		fileCount, coldDur, coldCPU, incDur, incCPU, incFullDelta, walksDelta, fullDelta, preInfo.Size(), postInfo.Size(), peakWAL.Load(), walSamples.Load(), walNonZero.Load(), structBytes, linkedCount, len(schemaObjs))

	if receiptDir := os.Getenv("PW_IS01_RECEIPT_DIR"); receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
		payload, err := json.MarshalIndent(map[string]any{
			"isolated_config_dir":    cfgDir,
			"files":                  fileCount,
			"cold_build_ms":          float64(coldDur.Microseconds()) / 1000.0,
			"cold_cpu_s":             coldCPU,
			"incremental_ms":         float64(incDur.Microseconds()) / 1000.0,
			"incremental_cpu_s":      incCPU,
			"incremental_full_delta": incFullDelta,
			"walks_completed_delta":  walksDelta,
			"walks_full_delta":       fullDelta,
			"index_db_pre_bytes":     preInfo.Size(),
			"index_db_checked_bytes": postInfo.Size(),
			"peak_wal_bytes":         peakWAL.Load(),
			"wal_samples":            walSamples.Load(),
			"wal_nonzero_samples":    walNonZero.Load(),
			"structure_file_bytes":   structBytes,
			"linked_checkout_files":  linkedCount,
			"schema_objects":         schemaObjs,
		}, "", "  ")
		testutil.FailErr(t, "marshal storage baseline", err)
		testutil.FailErr(t, "write storage baseline", os.WriteFile(filepath.Join(receiptDir, "storage-baseline.json"), payload, 0o644))
	}
}
