package toolhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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

// BenchmarkIS01CommandSearchBaseline records pre-optimization base latency,
// verified stdout digests, and hit counts on the deterministic seed-701 scale
// corpus (10k files default; 100k via PW_IS01_SCALE=100k).
func BenchmarkIS01CommandSearchBaseline(b *testing.B) {
	b.Setenv("LYCAON_CONFIG_DIR", b.TempDir())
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
				completed := false
				for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); {
					reader, status, err := catalog.Trees.OpenIndex(b.Context(), "project", root, 500*time.Millisecond)
					testutil.FailErr(b, "warm persistent index", err)
					if reader != nil {
						_ = reader.Close()
						if status.Complete {
							completed = true
							break
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !completed {
					b.Fatalf("persistent index warmup timed out before reaching Complete state")
				}
			}
			wantHalf := manifest.Files / 2
			shapes := []struct {
				name      string
				program   string
				wantLines int
			}{
				{"rg-files-selective", "rg --files -g '*crossbar_target*' checkout", 10},
				{"rg-files-nomatch", "rg --files -g '*zzz_nomatch*' checkout", 0},
				{"rg-files-half", "rg --files -g '*half_*' checkout", wantHalf},
				{"find-name-selective", "find checkout -name '*crossbar_target*'", 10},
				{"find-type-f-selective", "find checkout -type f -name '*crossbar_target*'", 10},
			}
			b.Logf("fixture=%s files=%d half=%d", manifest.FixtureSHA256[:12], manifest.Files, wantHalf)
			for _, s := range shapes {
				b.Run(s.name, func(b *testing.B) {
					// Verify exact full-stream count before the timed loop (handles shapes
					// whose full stdout exceeds the inline ProgramOutcome projection cap).
					countRaw := f.run(b, s.program+" | wc -l")
					var countOut command.ProgramOutcome
					testutil.FailErr(b, "unmarshal count "+s.name, json.Unmarshal([]byte(countRaw), &countOut))
					var gotCount int
					if _, err := fmt.Sscanf(strings.TrimSpace(countOut.Stdout), "%d", &gotCount); err != nil {
						b.Fatalf("%s: parse wc -l output %q: %v", s.name, countOut.Stdout, err)
					}
					if gotCount != s.wantLines {
						b.Fatalf("%s: full stream line count=%d, want %d", s.name, gotCount, s.wantLines)
					}

					verify := func(raw string) string {
						var out command.ProgramOutcome
						testutil.FailErr(b, "unmarshal "+s.name, json.Unmarshal([]byte(raw), &out))
						if out.Status != 0 {
							b.Fatalf("%s: status=%d stderr=%q", s.name, out.Status, out.Stderr)
						}
						if !out.Truncated {
							trimmed := strings.TrimSpace(out.Stdout)
							gotLines := 0
							if trimmed != "" {
								gotLines = len(strings.Split(trimmed, "\n"))
							}
							if gotLines != s.wantLines {
								b.Fatalf("%s: inline line count=%d, want %d", s.name, gotLines, s.wantLines)
							}
						}
						payload := []byte(out.Stdout)
						if out.Truncated && len(payload) > 4096 {
							// Truncated inline previews append a per-call output ref footer;
							// hash the deterministic leading path prefix for loop stability.
							payload = payload[:4096]
						}
						sum := sha256.Sum256(payload)
						return hex.EncodeToString(sum[:8])
					}
					digest := verify(f.run(b, s.program))
					b.Logf("shape=%s lines=%d stdout_sha256_prefix=%s", s.name, gotCount, digest)
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						gotDigest := verify(f.run(b, s.program))
						if gotDigest != digest {
							b.Fatalf("%s: stdout digest drifted %s != %s", s.name, gotDigest, digest)
						}
					}
				})
			}
		})
	}
}
