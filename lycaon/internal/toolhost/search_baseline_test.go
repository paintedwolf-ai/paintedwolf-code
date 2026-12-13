package toolhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/workcount"
)

// TestIS01BaseBehaviorSnapshot exercises current (unaccelerated) portable rg --files
// and find over the adversarial corpus and decoy boundary through the production
// toolhost entry, verifying exact independent expectations and optionally persisting
// lossless raw-byte receipts when PW_IS01_RECEIPT_DIR is set.
func TestIS01BaseBehaviorSnapshot(t *testing.T) {
	f := newPerfFixture(t, nil)
	manifest := programtest.GenerateAdversarialCorpus(t, f.Dir)

	rgDeniedStatus := 0
	findDeniedStatus := 0
	var deniedStderr []string
	if manifest.DeniedDir != "" {
		rgDeniedStatus = 2
		findDeniedStatus = 1
		deniedStderr = []string{"denied_dir"}
	}

	cases := []struct {
		name           string
		program        string
		wantStatus     int
		mustContain    []string
		mustNotContain []string
		wantStderr     []string
		wantEmpty      bool
	}{
		{
			name:           "rg-files-all",
			program:        "rg --files",
			wantStatus:     rgDeniedStatus,
			mustContain:    []string{"kept.go", "a-b/x.go", "dir.go/nested.go", "demo.c"},
			mustNotContain: []string{"ignored.go", ".hidden.go", "build_ignored/skip.go"},
			wantStderr:     deniedStderr,
		},
		{
			name:           "rg-files-glob-go",
			program:        "rg --files -g '*.go'",
			wantStatus:     rgDeniedStatus,
			mustContain:    []string{"kept.go", "a-b/x.go", "a.b/x.go", "a_b/x.go", "dir.go/nested.go"},
			mustNotContain: []string{"demo.c", "ignored.go", ".hidden.go"},
			wantStderr:     deniedStderr,
		},
		{
			name:        "rg-files-subdir-clean",
			program:     "rg --files -g '*.go' a-b",
			wantStatus:  0,
			mustContain: []string{"a-b/x.go"},
		},
		{
			// Actual base behavior on 8cdd03dc667c: native rg --files returns
			// status 0 on no-match (upstream rg 16.0.0 oracle returns status 1).
			name:       "rg-files-nomatch",
			program:    "rg --files -g '*zzz_nomatch*' a-b",
			wantStatus: 0,
			wantEmpty:  true,
		},
		{
			name:           "rg-files-neg-glob",
			program:        "rg --files -g '!*.c'",
			wantStatus:     rgDeniedStatus,
			mustContain:    []string{"kept.go", "demo.py"},
			mustNotContain: []string{"demo.c"},
			wantStderr:     deniedStderr,
		},
		{
			name:        "find-all",
			program:     "find .",
			wantStatus:  findDeniedStatus,
			mustContain: []string{".", "./kept.go", "./.hidden.go", "./ignored.go", "./dir.go"},
			wantStderr:  deniedStderr,
		},
		{
			name:           "find-type-f",
			program:        "find . -type f",
			wantStatus:     findDeniedStatus,
			mustContain:    []string{"./kept.go", "./dir.go/nested.go", "./demo.c"},
			mustNotContain: []string{"./link_to_demo.c\n"},
			wantStderr:     deniedStderr,
		},
		{
			name:           "find-type-d",
			program:        "find . -type d",
			wantStatus:     findDeniedStatus,
			mustContain:    []string{".", "./dir.go", "./a-b"},
			mustNotContain: []string{"./kept.go"},
			wantStderr:     deniedStderr,
		},
		{
			name:       "find-nomatch",
			program:    "find a-b -name '*zzz_nomatch*'",
			wantStatus: 0,
			wantEmpty:  true,
		},
	}

	type baseRecord struct {
		Name         string                               `json:"name"`
		Program      string                               `json:"program"`
		Source       string                               `json:"source"`
		RawStdoutHex string                               `json:"raw_stdout_hex"`
		RawStderrHex string                               `json:"raw_stderr_hex"`
		StdoutSHA256 string                               `json:"stdout_sha256"`
		Outcome      programtest.NormalizedProgramOutcome `json:"outcome"`
		Duration     string                               `json:"duration"`
	}
	records := make([]baseRecord, 0, len(cases))
	for _, tc := range cases {
		start := time.Now()
		raw, err := f.Call(t, context.Background(), tc.program)
		testutil.FailErr(t, "call "+tc.name, err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "unmarshal "+tc.name, json.Unmarshal([]byte(raw), &out))

		if out.Status != tc.wantStatus {
			t.Fatalf("%s: status=%d, want %d (stderr=%q)", tc.name, out.Status, tc.wantStatus, out.Stderr)
		}
		if tc.wantEmpty && len(out.Stdout) != 0 {
			t.Fatalf("%s: expected empty stdout, got %q", tc.name, out.Stdout)
		}
		for _, want := range tc.mustContain {
			if !strings.Contains(out.Stdout, want) {
				t.Fatalf("%s: stdout missing expected %q\nstdout=%q", tc.name, want, out.Stdout)
			}
		}
		for _, forbid := range tc.mustNotContain {
			if strings.Contains(out.Stdout, forbid) {
				t.Fatalf("%s: stdout unexpectedly contained %q\nstdout=%q", tc.name, forbid, out.Stdout)
			}
		}
		for _, wantErr := range tc.wantStderr {
			if !strings.Contains(out.Stderr, wantErr) {
				t.Fatalf("%s: stderr missing expected %q\nstderr=%q", tc.name, wantErr, out.Stderr)
			}
		}
		rawBytes := []byte(out.Stdout)
		sum := sha256.Sum256(rawBytes)
		records = append(records, baseRecord{
			Name:         tc.name,
			Program:      tc.program,
			Source:       "actual_base",
			RawStdoutHex: hex.EncodeToString(rawBytes),
			RawStderrHex: hex.EncodeToString([]byte(out.Stderr)),
			StdoutSHA256: hex.EncodeToString(sum[:]),
			Outcome:      programtest.NormalizeProgramOutcome(out),
			Duration:     time.Since(start).String(),
		})
	}

	// Prove lossless raw stdout byte capture directly from the command's own
	// execution output (via OutputPublication redirection, bypassing JSON string
	// projection), and on Linux exercise a search-produced filename containing
	// invalid UTF-8 bytes.
	t.Run("lossless-invalid-utf8-raw-capture", func(t *testing.T) {
		rawFile := filepath.Join(f.Dir, "invalid_utf8.bin")
		wantBytes := []byte{0xff, 0xfe, 'a', 'b', 0x80, '\n'}
		testutil.FailErr(t, "write invalid utf8 fixture", os.WriteFile(rawFile, wantBytes, 0o644))
		outPath := filepath.Join(f.Dir, "captured_raw.out")
		_ = os.Remove(outPath)

		raw, err := f.Call(t, context.Background(), "cat invalid_utf8.bin > captured_raw.out")
		testutil.FailErr(t, "cat invalid_utf8.bin > captured_raw.out", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "unmarshal invalid_utf8 outcome", json.Unmarshal([]byte(raw), &out))
		if out.Status != 0 {
			t.Fatalf("cat invalid_utf8.bin status=%d stderr=%q", out.Status, out.Stderr)
		}
		gotBytes, err := os.ReadFile(outPath)
		testutil.FailErr(t, "read execution captured_raw.out", err)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("execution raw output mismatch: got %x, want %x", gotBytes, wantBytes)
		}

		// On Linux (non-APFS), also verify a search-produced filename with invalid UTF-8 bytes.
		if runtime.GOOS == "linux" {
			badDir := filepath.Join(f.Dir, "bad_utf8_dir")
			testutil.FailErr(t, "mkdir bad_utf8_dir", os.MkdirAll(badDir, 0o755))
			badName := string([]byte{'b', 'a', 'd', '_', 0xff, 0xfe, '.', 't', 'x', 't'})
			testutil.FailErr(t, "write invalid utf8 filename", os.WriteFile(filepath.Join(badDir, badName), []byte("x\n"), 0o644))
			searchOutPath := filepath.Join(f.Dir, "captured_search_raw.out")
			_ = os.Remove(searchOutPath)
			rawSearch, err := f.Call(t, context.Background(), "rg --files bad_utf8_dir > captured_search_raw.out")
			testutil.FailErr(t, "rg --files bad_utf8_dir", err)
			var searchOut command.ProgramOutcome
			testutil.FailErr(t, "unmarshal bad_utf8_dir outcome", json.Unmarshal([]byte(rawSearch), &searchOut))
			if searchOut.Status != 0 {
				t.Fatalf("rg --files bad_utf8_dir status=%d stderr=%q", searchOut.Status, searchOut.Stderr)
			}
			gotSearch, err := os.ReadFile(searchOutPath)
			testutil.FailErr(t, "read captured_search_raw.out", err)
			wantSearch := append([]byte("bad_utf8_dir/"), append([]byte(badName), '\n')...)
			if !bytes.Equal(gotSearch, wantSearch) {
				t.Fatalf("search invalid-UTF-8 filename bytes mismatch: got %x, want %x", gotSearch, wantSearch)
			}
		}
	})

	// Exercise scale-corpus exact 50%-match subset (without trusting generator counter)
	// and sibling/denied decoy boundaries.
	fScale := newPerfFixture(t, nil)
	const scaleDirs, scaleFilesPerDir = 10, 20
	scaleManifest := programtest.GenerateScaleCorpus(t, fScale.Dir, programtest.ScaleCorpusOptions{
		Dirs:             scaleDirs,
		FilesPerDir:      scaleFilesPerDir,
		TargetCount:      10,
		SharedPrefixDecl: 50,
		IncludeDecoys:    true,
	})
	wantHalf := (scaleDirs * scaleFilesPerDir) / 2
	if scaleManifest.HalfMatchCount != wantHalf {
		t.Fatalf("scaleManifest.HalfMatchCount=%d, want exact half %d", scaleManifest.HalfMatchCount, wantHalf)
	}
	rawHalf, err := fScale.Call(t, context.Background(), "rg --files -g '*half_*' checkout")
	testutil.FailErr(t, "rg half subset", err)
	var halfOut command.ProgramOutcome
	testutil.FailErr(t, "unmarshal half subset", json.Unmarshal([]byte(rawHalf), &halfOut))
	if halfOut.Status != 0 {
		t.Fatalf("half subset status=%d stderr=%q", halfOut.Status, halfOut.Stderr)
	}
	halfLines := strings.Split(strings.TrimSpace(halfOut.Stdout), "\n")
	if len(halfLines) != wantHalf {
		t.Fatalf("half subset count=%d, want exact half %d", len(halfLines), wantHalf)
	}
	for _, line := range halfLines {
		if strings.Contains(line, "sibling-checkout") || strings.Contains(line, "denied-root") {
			t.Fatalf("decoy leaked into checkout-scoped search: %s", line)
		}
	}

	if receiptDir := os.Getenv("PW_IS01_RECEIPT_DIR"); receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
		payload, err := json.MarshalIndent(map[string]any{
			"adversarial_hash": manifest.DeterministicHash,
			"platform_notes":   manifest.PlatformNotes,
			"records":          records,
		}, "", "  ")
		testutil.FailErr(t, "marshal base snapshot", err)
		testutil.FailErr(t, "write base snapshot", os.WriteFile(filepath.Join(receiptDir, "base-behavior-snapshot.json"), payload, 0o644))
	}
}

// TestIS01CatalogStorageBaseline builds the real persistent sourcecatalog SQLite
// index, locates its backing DB through IndexReader, measures peak WAL during
// writes and checkpointed DB bytes separately, verifies the actual sqlite_master
// schema has zero path-trigram tables/postings, and records build work counters.
func TestIS01CatalogStorageBaseline(t *testing.T) {
	parent := t.TempDir()
	dirs := 20
	filesPerDir := 50
	if os.Getenv("PW_IS01_SCALE") == "100k" {
		dirs = 1000
		filesPerDir = 100
	}
	manifest := programtest.GenerateScaleCorpus(t, parent, programtest.ScaleCorpusOptions{
		Dirs:             dirs,
		FilesPerDir:      filesPerDir,
		TargetCount:      10,
		SharedPrefixDecl: 50,
		IncludeDecoys:    true,
	})

	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	catalog := sourcecatalog.New()
	root := sourcecatalog.Root{ID: "r1", Path: manifest.RootDir}

	// Resolve the exact backing SQLite DB path BEFORE starting writes so WAL
	// instrumentation covers the entire cold build with guaranteed cleanup.
	preIndexDBPath, _, err := catalog.Trees.IndexStoragePaths(t.Context(), "is01-baseline", root)
	testutil.FailErr(t, "resolve backing index db path", err)
	if preIndexDBPath == "" {
		t.Fatal("IndexStoragePaths returned empty indexDB path")
	}
	targetWAL := preIndexDBPath + "-wal"

	var peakWAL atomic.Int64
	var walSamples atomic.Int64
	var walNonZeroSamples atomic.Int64
	var walStatErr atomic.Value
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	var stopOnce sync.Once
	stopWALPoll := func() {
		stopOnce.Do(func() {
			close(stopPoll)
			<-pollDone
		})
	}
	t.Cleanup(stopWALPoll)

	go func() {
		defer close(pollDone)
		sample := func() {
			walSamples.Add(1)
			info, serr := os.Stat(targetWAL)
			if serr == nil {
				sz := info.Size()
				if sz > 0 {
					walNonZeroSamples.Add(1)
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
	coldStart := time.Now()
	// OpenIndex triggers the persistent TreeStores SQLite build.
	var reader *sourcecatalog.IndexReader
	var status sourcecatalog.TreeStatus
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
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
	stopWALPoll()
	if verr, ok := walStatErr.Load().(error); ok && verr != nil {
		t.Fatalf("stat specific WAL %s failed: %v", targetWAL, verr)
	}
	if walSamples.Load() == 0 {
		t.Fatalf("WAL sampler recorded zero samples for %s", targetWAL)
	}

	if reader == nil || !status.Complete {
		t.Fatalf("persistent index did not reach Complete state: status=%+v", status)
	}
	afterWalks := workcount.For("catalog_walks_completed").Count(root.ID)
	if afterWalks-beforeWalks < 1 {
		t.Fatalf("expected at least 1 completed catalog walk for root %s, got delta=%d", root.ID, afterWalks-beforeWalks)
	}

	indexDBPath, structureFile := reader.StorageFiles()
	if indexDBPath == "" {
		_ = reader.Close()
		t.Fatal("IndexReader.StorageFiles returned empty indexDB path")
	}
	schemaObjs, err := reader.SchemaObjects(t.Context())
	testutil.FailErr(t, "read sqlite_master schema objects", err)
	fileCount, err := reader.FileCount(t.Context(), sourcecatalog.FileScope{Audience: sourcecatalog.AgentAudience, IncludeHidden: true})
	testutil.FailErr(t, "read indexed file count", err)
	testutil.FailErr(t, "close index reader", reader.Close())

	if fileCount != manifest.Files {
		t.Fatalf("indexed file count=%d, want %d", fileCount, manifest.Files)
	}
	for _, obj := range schemaObjs {
		lower := strings.ToLower(obj)
		if strings.Contains(lower, "trigram") || strings.Contains(lower, "gram") {
			t.Fatalf("unexpected persistent trigram schema object found: %s", obj)
		}
	}

	// Verify backing DB exists on disk, checkpoint WAL, and measure checkpointed DB size.
	preInfo, err := os.Stat(indexDBPath)
	testutil.FailErr(t, "stat index db", err)
	if walInfo, werr := os.Stat(indexDBPath + "-wal"); werr == nil {
		if sz := walInfo.Size(); sz > peakWAL.Load() {
			peakWAL.Store(sz)
		}
	}
	dbConn, err := sql.Open("sqlite", indexDBPath)
	testutil.FailErr(t, "open index db for checkpoint", err)
	var busy, logPages, checkpointed int
	testutil.FailErr(t, "wal_checkpoint(TRUNCATE)", dbConn.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed))
	testutil.FailErr(t, "close checkpoint conn", dbConn.Close())

	postInfo, err := os.Stat(indexDBPath)
	testutil.FailErr(t, "stat checkpointed index db", err)
	var structBytes int64
	if sInfo, serr := os.Stat(structureFile); serr == nil {
		structBytes = sInfo.Size()
	}

	t.Logf("IS01 storage baseline: files=%d walks_delta=%d cold=%s pre_db=%d checkpointed_db=%d peak_wal=%d wal_samples=%d wal_nonzero=%d struct_bytes=%d schema_objects=%d",
		fileCount, afterWalks-beforeWalks, coldDur, preInfo.Size(), postInfo.Size(), peakWAL.Load(), walSamples.Load(), walNonZeroSamples.Load(), structBytes, len(schemaObjs))

	if receiptDir := os.Getenv("PW_IS01_RECEIPT_DIR"); receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
		payload, err := json.MarshalIndent(map[string]any{
			"fixture_sha256":         manifest.FixtureSHA256,
			"files":                  fileCount,
			"cold_build_ms":          float64(coldDur.Microseconds()) / 1000.0,
			"walks_completed_delta":  afterWalks - beforeWalks,
			"index_db_path":          indexDBPath,
			"index_db_pre_bytes":     preInfo.Size(),
			"index_db_checked_bytes": postInfo.Size(),
			"peak_wal_bytes":         peakWAL.Load(),
			"wal_samples":            walSamples.Load(),
			"wal_nonzero_samples":    walNonZeroSamples.Load(),
			"structure_file_bytes":   structBytes,
			"schema_objects":         schemaObjs,
		}, "", "  ")
		testutil.FailErr(t, "marshal storage baseline", err)
		testutil.FailErr(t, "write storage baseline", os.WriteFile(filepath.Join(receiptDir, "storage-baseline.json"), payload, 0o644))
	}
}

// BenchmarkIS01CommandSearchBaseline records pre-optimization base latency on
// the deterministic seed-701 scale corpus (10k files default; 100k via PW_IS01_SCALE=100k).
func BenchmarkIS01CommandSearchBaseline(b *testing.B) {
	dirs := 100
	if os.Getenv("PW_IS01_SCALE") == "100k" {
		dirs = 1000
	}
	for _, indexed := range []bool{false, true} {
		b.Run(fmt.Sprintf("scale=%dk/indexed=%v", dirs/10, indexed), func(b *testing.B) {
			var catalog *sourcecatalog.Catalog
			if indexed {
				catalog = sourcecatalog.New()
			}
			f := newPerfFixture(b, catalog)
			manifest := programtest.GenerateScaleCorpus(b, f.Dir, programtest.ScaleCorpusOptions{
				Dirs:             dirs,
				FilesPerDir:      100,
				TargetCount:      10,
				SharedPrefixDecl: 250,
				IncludeDecoys:    true,
			})
			if indexed {
				root := sourcecatalog.Root{ID: "r1", Path: f.Dir}
				for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); {
					reader, status, err := catalog.Trees.OpenIndex(b.Context(), "project", root, 500*time.Millisecond)
					testutil.FailErr(b, "warm persistent index", err)
					if reader != nil {
						_ = reader.Close()
						if status.Complete {
							break
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			shapes := []struct {
				name    string
				program string
			}{
				{"rg-files-selective", "rg --files -g '*crossbar_target*' checkout"},
				{"rg-files-nomatch", "rg --files -g '*zzz_nomatch*' checkout"},
				{"rg-files-half", "rg --files -g '*half_*' checkout"},
				{"find-name-selective", "find checkout -name '*crossbar_target*'"},
				{"find-type-f-selective", "find checkout -type f -name '*crossbar_target*'"},
			}
			b.Logf("fixture=%s files=%d half=%d", manifest.FixtureSHA256[:12], manifest.Files, manifest.HalfMatchCount)
			for _, s := range shapes {
				b.Run(s.name, func(b *testing.B) {
					f.run(b, s.program)
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						f.run(b, s.program)
					}
				})
			}
		})
	}
}
