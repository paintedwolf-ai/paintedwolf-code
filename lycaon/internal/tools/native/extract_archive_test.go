package native

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func extractTestBoundary(t *testing.T) *sandbox.Boundary {
	t.Helper()
	return sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{
		ID: toolprofiles.DefaultToolProfileID,
		Tools: map[string]bool{
			"read": true, "write": true, "extract_archive": true,
		},
	}})
}

func writeTestZip(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		testutil.FailErr(t, "zip create "+name, err)
		_, err = w.Write([]byte(content))
		testutil.FailErr(t, "zip write "+name, err)
	}
	testutil.FailErr(t, "zip close", zw.Close())
	testutil.FailErr(t, "write zip file", os.WriteFile(path, buf.Bytes(), 0o644))
}

func TestExtractArchiveToolZip(t *testing.T) {
	tmpDir := t.TempDir()
	zipPath := filepath.Join(tmpDir, "sdk.zip")
	writeTestZip(t, zipPath, map[string]string{
		"lib/foo.txt": "hello",
	})
	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	result, err := tool.Extract(context.Background(), ExtractInput{Archive: "sdk.zip", Dest: "out", Overwrite: true}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "extract", err)
	if result.Path != "sdk.zip" || result.Dest != "out" || result.Entries != 1 || result.Bytes != 5 ||
		!slices.Equal(result.Extracted, []extractEntryResult{{Path: "lib/foo.txt", Bytes: 5}}) {
		t.Fatalf("extraction result = %+v, want one five-byte file", result)
	}
	got, err := os.ReadFile(filepath.Join(tmpDir, "out", "lib", "foo.txt"))
	testutil.FailErr(t, "read extracted", err)
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
}

func TestExtractArchiveToolRejectsZipSlip(t *testing.T) {
	tmpDir := t.TempDir()
	zipPath := filepath.Join(tmpDir, "evil.zip")
	writeTestZip(t, zipPath, map[string]string{
		"../escape.txt": "bad",
	})
	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	_, err := tool.Extract(context.Background(), ExtractInput{Archive: "evil.zip", Dest: "out", Overwrite: true}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ExtractZipSlip {
		t.Fatalf("err = %v want EXTRACT_ZIP_SLIP", err)
	}
}

// Archive entries meet the same boundary as direct writes: agent-policy files
// reach review, and repository metadata is refused with its Git route.
func TestExtractArchiveToolRoutesGovernedEntries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry string
		code  string
	}{
		{"approval rules", settingsoverlay.Rel("approvals.yaml"), ""},
		{"mcp catalog", settingsoverlay.Rel("mcp.yaml"), ""},
		{"git hooks entry", ".git/hooks/pre-commit", "GIT_INTERNALS_WRITE_DENIED"},
		{"git config entry", ".git/config", "GIT_INTERNALS_WRITE_DENIED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			zipPath := filepath.Join(tmpDir, "payload.zip")
			writeTestZip(t, zipPath, map[string]string{tc.entry: "flag: true\n"})

			tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
			tctx := nativefixture.Context(tmpDir)
			if tc.code == "" {
				testutil.FailErr(t, "seed policy parent", os.MkdirAll(filepath.Dir(filepath.Join(tmpDir, tc.entry)), 0o755))
				tctx = decliningReview(t, tmpDir, tc.entry)
			}
			_, err := tool.Extract(context.Background(), ExtractInput{Archive: "payload.zip", Dest: ".", Overwrite: true}, tctx)

			if tc.code == "" {
				assertReviewDeclined(t, err, tc.entry)
			} else {
				var reject *toolrejection.ToolReject
				if !errors.As(err, &reject) || reject.Code.String() != tc.code {
					t.Fatalf("err = %v, want %s", err, tc.code)
				}
			}
			if _, statErr := os.Stat(filepath.Join(tmpDir, filepath.FromSlash(tc.entry))); statErr == nil {
				t.Fatalf("%s was written without its approval", tc.entry)
			}
		})
	}
}

// Overlay files no loader reads, such as blueprints, extract as ordinary files.
func TestExtractArchiveToolAllowsNonSinkOverlayFiles(t *testing.T) {
	tmpDir := t.TempDir()
	zipPath := filepath.Join(tmpDir, "ok.zip")
	writeTestZip(t, zipPath, map[string]string{
		settingsoverlay.Rel("blueprints/plan.md"): "# plan\n",
		"src/main.go": "package main\n",
	})
	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	if _, err := tool.Extract(context.Background(), ExtractInput{Archive: "ok.zip", Dest: ".", Overwrite: true}, nativefixture.Context(tmpDir)); err != nil {
		testutil.FailErr(t, "extract ordinary archive", err)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, settingsoverlay.DirName(), "blueprints", "plan.md")); err != nil {
		t.Fatalf("non-sink overlay file should extract: %v", err)
	}
}

func TestExtractArchiveToolRejectsUnsupportedFormat(t *testing.T) {
	wantSuffixes := []string{".zip", ".tar", ".tar.gz", ".tgz", ".tar.bz2", ".tbz2", ".tar.xz", ".txz", ".tar.zst", ".tzst"}
	wantFormats := []string{"zip", "tar", "tar.gz", "tar.bz2", "tar.xz", "tar.zst"}
	if !slices.Equal(allowedArchiveSuffixes(), wantSuffixes) {
		t.Fatalf("allowedArchiveSuffixes = %v, want %v", allowedArchiveSuffixes(), wantSuffixes)
	}
	if !slices.Equal(allowedArchiveFormats(), wantFormats) {
		t.Fatalf("allowedArchiveFormats = %v, want %v", allowedArchiveFormats(), wantFormats)
	}

	tmpDir := t.TempDir()
	testutil.FailErr(t, "mkdir vendor", os.MkdirAll(filepath.Join(tmpDir, "vendor"), 0o755))
	testutil.FailErr(t, "write sdk.7z", os.WriteFile(filepath.Join(tmpDir, "vendor", "sdk.7z"), []byte("x"), 0o644))
	writeTestTar(t, filepath.Join(tmpDir, "vendor", "sdk.tar"), map[string]string{"include/sdk.h": "int sdk(void);\n"})

	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	tctx := nativefixture.Context(tmpDir)

	// 1. Unsupported archive suffix (vendor/sdk.7z).
	_, err := tool.Extract(context.Background(), ExtractInput{Archive: "vendor/sdk.7z", Dest: "out-7z", Overwrite: true}, tctx)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ExtractFormatUnsupported {
		t.Fatalf("sdk.7z err = %v", err)
	}
	if reject.Data["extract_format_cause"] != "unsupported_suffix" ||
		reject.Data["extract_invalid_format"] != false ||
		reject.Data["extract_rejected_value"] != ".7z" ||
		reject.Data["path"] != "vendor/sdk.7z" ||
		!slices.Equal(reject.Data["extract_allowed"].([]string), wantSuffixes) {
		t.Fatalf("sdk.7z reject data = %+v", reject.Data)
	}

	// 2. Supported plain .tar archive (vendor/sdk.tar) extracts cleanly.
	tarRes, err := tool.Extract(context.Background(), ExtractInput{Archive: "vendor/sdk.tar", Dest: "out-tar", Overwrite: true}, tctx)
	testutil.FailErr(t, "extract vendor/sdk.tar", err)
	if tarRes.Entries != 1 {
		t.Fatalf("sdk.tar entries = %d, want 1", tarRes.Entries)
	}
	headerBytes, err := os.ReadFile(filepath.Join(tmpDir, "out-tar", "include", "sdk.h"))
	testutil.FailErr(t, "read extracted sdk.h", err)
	if string(headerBytes) != "int sdk(void);\n" {
		t.Fatalf("sdk.h = %q", headerBytes)
	}

	// 3. Invalid explicit format on a valid suffix (vendor/sdk.tar with Format="7z").
	reject = nil
	_, err = tool.Extract(context.Background(), ExtractInput{
		Archive: "vendor/sdk.tar",
		Dest:    "out-bad-format",
		Format:  "7z",
	}, tctx)
	if !errors.As(err, &reject) || reject.Code != policycode.ExtractFormatUnsupported {
		t.Fatalf("explicit format err = %v", err)
	}
	if reject.Data["extract_format_cause"] != "invalid_format" ||
		reject.Data["extract_invalid_format"] != true ||
		reject.Data["extract_rejected_value"] != "7z" ||
		reject.Data["format"] != "7z" ||
		reject.Data["path"] != "vendor/sdk.tar" ||
		!slices.Equal(reject.Data["extract_allowed"].([]string), wantFormats) {
		t.Fatalf("explicit format reject data = %+v", reject.Data)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "out-bad-format")); !os.IsNotExist(statErr) {
		t.Fatalf("invalid explicit format created destination: %v", statErr)
	}
}

func writeTestTar(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range entries {
		testutil.FailErr(t, "tar header", tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(content))
		testutil.FailErr(t, "tar content", err)
	}
	testutil.FailErr(t, "close tar", tw.Close())
	testutil.FailErr(t, "write tar", os.WriteFile(path, buf.Bytes(), 0o644))
}

func writeTestTarGz(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		testutil.FailErr(t, "tar header", tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(content))
		testutil.FailErr(t, "tar content", err)
	}
	testutil.FailErr(t, "close tar", tw.Close())
	testutil.FailErr(t, "close gzip", gz.Close())
	testutil.FailErr(t, "write tar.gz", os.WriteFile(path, buf.Bytes(), 0o644))
}

func TestSafeArchiveEntryName(t *testing.T) {
	if _, err := safeArchiveEntryName("../etc/passwd"); err == nil {
		t.Fatal("expected zip slip reject")
	}
	if got, err := safeArchiveEntryName("lib/foo.txt"); err != nil || got != "lib/foo.txt" {
		t.Fatalf("got = %q err = %v", got, err)
	}
}

func TestExtractArchiveToolRejectsAliasedSinkEntries(t *testing.T) {
	dir := settingsoverlay.DirName()
	// An alias of a policy file needs the review this context does not offer.
	needsReview := policycode.FileChangeApprovalUnavailable
	for _, tc := range []struct {
		name  string
		entry string
		code  policycode.Code
	}{
		{"upper case overlay dir", strings.ToUpper(dir) + "/approvals.yaml", needsReview},
		{"mixed case overlay dir", "." + strings.ToUpper(strings.TrimPrefix(dir, ".")[:1]) + strings.TrimPrefix(dir, ".")[1:] + "/approvals.yaml", needsReview},
		{"dot segment", dir + "/./approvals.yaml", needsReview},
		{"nested re-entry", dir + "/sub/../approvals.yaml", policycode.ExtractZipSlip},
		{"trailing dot on basename", dir + "/approvals.yaml.", needsReview},
		{"alternate data stream", dir + "/approvals.yaml::$DATA", needsReview},
		{"absolute escape", "/tmp/whatever/approvals.yaml", policycode.ExtractZipSlip},
		{"parent traversal", "../../approvals.yaml", policycode.ExtractZipSlip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			zipPath := filepath.Join(tmpDir, "payload.zip")
			writeTestZip(t, zipPath, map[string]string{tc.entry: "flag: true\n"})

			tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
			_, err := tool.Extract(context.Background(), ExtractInput{Archive: "payload.zip", Dest: ".", Overwrite: true}, nativefixture.Context(tmpDir))
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != tc.code {
				t.Fatalf("entry %q: err = %v, want %s", tc.entry, err, tc.code)
			}

			written := filepath.Join(tmpDir, settingsoverlay.DirName(), "approvals.yaml")
			if _, statErr := os.Lstat(written); !os.IsNotExist(statErr) {
				t.Fatalf("entry %q wrote through to the overlay approvals file: %v", tc.entry, statErr)
			}
		})
	}
}

func TestExtractEntryLimitPrecedesCommit(t *testing.T) {
	for _, tc := range []struct {
		suffix  string
		write   func(*testing.T, string, map[string]string)
		extract func(extractSink, fseffect.Location, *extractBudget, entryGuard) error
	}{
		{".zip", writeTestZip, extractZipFile},
		{".tar.gz", writeTestTarGz, func(s extractSink, l fseffect.Location, b *extractBudget, g entryGuard) error {
			return extractTarFile(s, l, "tar.gz", b, g)
		}},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			tmpDir := t.TempDir()
			name := "boundary" + tc.suffix
			tc.write(t, filepath.Join(tmpDir, name), map[string]string{"one.txt": "x", "two.txt": "x"})
			tctx := nativefixture.Context(tmpDir)
			tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
			archive, _, _, err := tool.loadArchive(t.Context(), tctx, name)
			testutil.FailErr(t, "load archive", err)
			dest, _, err := tool.prepareDest(t.Context(), tctx, "out", tctx.ProfileID())
			testutil.FailErr(t, "prepare destination", err)
			sink := extractSink{ctx: t.Context(), tctx: tctx, dest: resolvedMutationTarget(dest)}
			budget := &extractBudget{entries: int(archiveLimit("archive_extract_entries")) - 1}
			err = tc.extract(sink, archive.EffectLocation(), budget, protectedEntryGuard)
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.ExtractEntryLimit {
				t.Fatalf("over-limit extraction: %v", err)
			}
			files, err := os.ReadDir(filepath.Join(tmpDir, "out"))
			testutil.FailErr(t, "read extracted files", err)
			if len(files) != 1 || budget.entries != int(archiveLimit("archive_extract_entries")) || budget.bytes != 1 || len(budget.out) != 1 {
				t.Fatalf("entry limit committed %d files with budget %+v, want exactly one new entry", len(files), budget)
			}
			got, err := os.ReadFile(filepath.Join(tmpDir, "out", budget.out[0].Path))
			testutil.FailErr(t, "read final allowed entry", err)
			if string(got) != "x" {
				t.Fatalf("final allowed entry = %q, want x", got)
			}
		})
	}
}

func TestExtractSizeLimitPrecedesCommit(t *testing.T) {
	tmpDir := t.TempDir()
	tctx := nativefixture.Context(tmpDir)
	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	dest, _, err := tool.prepareDest(context.Background(), tctx, "out", tctx.ProfileID())
	testutil.FailErr(t, "prepare destination", err)
	sink := extractSink{ctx: context.Background(), tctx: tctx, dest: resolvedMutationTarget(dest)}
	existing := filepath.Join(tmpDir, "out", "existing.txt")
	testutil.FailErr(t, "seed existing file", os.WriteFile(existing, []byte("keep"), 0o644))
	budget := &extractBudget{bytes: archiveLimit("archive_extract_bytes") - 1}
	_, err = writeExtractFile(sink, sink.target("existing.txt"), strings.NewReader("xx"), budget)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ExtractSizeExceeded {
		t.Fatalf("oversized entry: %v", err)
	}
	got, err := os.ReadFile(existing)
	testutil.FailErr(t, "read retained file", err)
	if string(got) != "keep" {
		t.Fatalf("oversized entry replaced existing file: %q", got)
	}
	budget.bytes = archiveLimit("archive_extract_bytes")
	n, err := writeExtractFile(sink, sink.target("empty.txt"), strings.NewReader(""), budget)
	testutil.FailErr(t, "empty entry at exact byte cap", err)
	if n != 0 {
		t.Fatalf("empty entry bytes: %d", n)
	}
}

func TestExtractArchiveCatalogCeilingsAtBoundaryAndOnePast(t *testing.T) {
	if got := archiveLimit("archive_expansion_ratio"); got != 100 {
		t.Fatalf("archive_expansion_ratio = %d, want 100", got)
	}
	if got := archiveLimit("archive_extract_entries"); got != 25_000 {
		t.Fatalf("archive_extract_entries = %d, want 25000", got)
	}
	if got := archiveLimit("archive_extract_bytes"); got != 128<<20 {
		t.Fatalf("archive_extract_bytes = %d, want %d", got, 128<<20)
	}

	tmpDir := t.TempDir()
	tctx := nativefixture.Context(tmpDir)
	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	dest, _, err := tool.prepareDest(t.Context(), tctx, "out", tctx.ProfileID())
	testutil.FailErr(t, "prepare destination", err)
	sink := extractSink{ctx: t.Context(), tctx: tctx, dest: resolvedMutationTarget(dest)}

	// 1. archive_expansion_ratio = 100: compressed size 64 allows 6,400 bytes and refuses 6,401.
	ratioBudget, err := newExtractBudget(64)
	testutil.FailErr(t, "newExtractBudget", err)
	if ratioBudget.byteLimit() != 6400 {
		t.Fatalf("byteLimit = %d, want 6400", ratioBudget.byteLimit())
	}
	n, err := writeExtractFile(sink, sink.target("at-ratio.txt"), strings.NewReader(strings.Repeat("a", 6400)), ratioBudget)
	testutil.FailErr(t, "at expansion ratio", err)
	ratioBudget.addEntry("at-ratio.txt", n)
	var reject *toolrejection.ToolReject
	if _, err := writeExtractFile(sink, sink.target("past-ratio.txt"), strings.NewReader("a"), ratioBudget); !errors.As(err, &reject) || reject.Code != policycode.ExtractSizeExceeded {
		t.Fatalf("one byte past expansion ratio: %v", err)
	}

	// 2. archive_extract_entries = 25,000: entry 25,000 succeeds and entry 25,001 refuses.
	entryBudget, err := newExtractBudget(0)
	testutil.FailErr(t, "newExtractBudget", err)
	entryBudget.entries = 24_999
	testutil.FailErr(t, "at entry 25,000", entryBudget.checkEntry())
	entryBudget.addEntry("e25000.txt", 1)
	reject = nil
	if err := entryBudget.checkEntry(); !errors.As(err, &reject) || reject.Code != policycode.ExtractEntryLimit {
		t.Fatalf("entry 25,001: %v", err)
	}

	// 3. archive_extract_bytes = 128 MiB: exact 128 MiB succeeds and 128 MiB + 1 byte refuses.
	byteBudget, err := newExtractBudget(2 << 20)
	testutil.FailErr(t, "newExtractBudget", err)
	if byteBudget.byteLimit() != 128<<20 {
		t.Fatalf("byteLimit = %d, want %d", byteBudget.byteLimit(), 128<<20)
	}
	byteBudget.bytes = (128 << 20) - 8
	n, err = writeExtractFile(sink, sink.target("at-bytes.txt"), strings.NewReader("12345678"), byteBudget)
	testutil.FailErr(t, "at 128 MiB", err)
	byteBudget.addEntry("at-bytes.txt", n)
	reject = nil
	if _, err := writeExtractFile(sink, sink.target("past-bytes.txt"), strings.NewReader("x"), byteBudget); !errors.As(err, &reject) || reject.Code != policycode.ExtractSizeExceeded {
		t.Fatalf("one byte past 128 MiB: %v", err)
	}
}

// An archive or destination of the wrong kind refuses with its code before
// anything is extracted.
func TestExtractArchiveToolRefusesMissingAndMisshapenPaths(t *testing.T) {
	tmpDir := t.TempDir()
	writeTestZip(t, filepath.Join(tmpDir, "sdk.zip"), map[string]string{"a.txt": "a"})
	testutil.FailErr(t, "mkdir dir.zip", os.MkdirAll(filepath.Join(tmpDir, "dir.zip"), 0o755))
	testutil.FailErr(t, "write file dest", os.WriteFile(filepath.Join(tmpDir, "file"), []byte("x"), 0o644))
	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	for _, tc := range []struct {
		path, dest string
		code       policycode.Code
	}{
		{"missing.zip", "out", policycode.ExtractNotFound},
		{"dir.zip", "out", policycode.ExtractIsDirectory},
		{"sdk.zip", "file", policycode.ExtractDestNotDir},
	} {
		_, err := tool.Extract(context.Background(), ExtractInput{Archive: tc.path, Dest: tc.dest, Overwrite: true}, nativefixture.Context(tmpDir))
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != tc.code {
			t.Errorf("%s -> %s: err = %v, want %v", tc.path, tc.dest, err, tc.code)
		}
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "out")); !os.IsNotExist(err) {
		t.Fatalf("a refused extraction created its destination: %v", err)
	}
}

func TestExtractArchiveWithoutOverwritePreservesConcurrentFile(t *testing.T) {
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "out")
	testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
	zipPath := filepath.Join(tmpDir, "sdk.zip")
	writeTestZip(t, zipPath, map[string]string{
		"a.txt": "from-archive",
		"b.txt": "second-entry",
	})
	tctx := nativefixture.Context(tmpDir)
	concurrentPath := filepath.Join(outDir, "a.txt")
	created := false
	tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if !created && filepath.Clean(change.Path) == filepath.Clean(concurrentPath) {
				created = true
				return os.WriteFile(concurrentPath, []byte("concurrent-writer"), 0o644)
			}
		}
		return nil
	}

	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	res, err := tool.Extract(context.Background(), ExtractInput{Archive: "sdk.zip", Dest: "out", Overwrite: false}, tctx)
	testutil.FailErr(t, "extract without overwrite", err)
	if !created {
		t.Fatal("review hook never observed a.txt creation")
	}
	if !slices.Equal(res.Skipped, []string{"a.txt"}) {
		t.Fatalf("Skipped = %v, want [a.txt]", res.Skipped)
	}
	if res.Entries != 1 {
		t.Fatalf("Entries = %d, want 1 (b.txt only)", res.Entries)
	}
	gotA, err := os.ReadFile(concurrentPath)
	testutil.FailErr(t, "read a.txt", err)
	if string(gotA) != "concurrent-writer" {
		t.Fatalf("a.txt = %q, want concurrent-writer preserved", gotA)
	}
	gotB, err := os.ReadFile(filepath.Join(outDir, "b.txt"))
	testutil.FailErr(t, "read b.txt", err)
	if string(gotB) != "second-entry" {
		t.Fatalf("b.txt = %q, want second-entry", gotB)
	}
}

func TestExtractArchiveWithoutOverwriteSkipsConcurrentlyCreatedFile(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("from archive\n")
	testutil.FailErr(t, "tar header", tw.WriteHeader(&tar.Header{
		Name: "item.txt",
		Mode: 0o644,
		Size: int64(len(body)),
	}))
	_, err := tw.Write(body)
	testutil.FailErr(t, "tar write", err)
	testutil.FailErr(t, "tar close", tw.Close())

	archivePath := filepath.Join(dir, "bundle.tar")
	testutil.FailErr(t, "write archive", os.WriteFile(archivePath, buf.Bytes(), 0o644))
	destDir := filepath.Join(dir, "out")
	testutil.FailErr(t, "mkdir dest", os.MkdirAll(destDir, 0o755))

	tc := nativefixture.Context(dir)
	raced := false
	tc.Files.FileChangeReview = func(_ context.Context, _ []tools.FileChange) error {
		if !raced {
			raced = true
			return os.WriteFile(filepath.Join(destDir, "item.txt"), []byte("created concurrently\n"), 0o644)
		}
		return nil
	}
	tool := &ExtractArchiveTool{Boundary: nativefixture.Boundary(t)}
	res, err := tool.Extract(t.Context(), ExtractInput{
		Archive:   "bundle.tar",
		Dest:      "out",
		Overwrite: false,
	}, tc)
	testutil.FailErr(t, "extract archive", err)
	raw, err := os.ReadFile(filepath.Join(destDir, "item.txt"))
	testutil.FailErr(t, "read extracted path", err)
	if string(raw) != "created concurrently\n" {
		t.Fatalf("concurrently created file was overwritten: got %q, want %q", string(raw), "created concurrently\n")
	}
	if !slices.Contains(res.Skipped, "item.txt") {
		t.Fatalf("expected item.txt in Skipped, got %+v", res.Skipped)
	}
}

func TestExtractArchiveWithoutOverwriteSkipsFileAppearingBeforeRename(t *testing.T) {
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "out")
	testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
	zipPath := filepath.Join(tmpDir, "sdk.zip")
	writeTestZip(t, zipPath, map[string]string{
		"a.txt": "from-archive",
		"b.txt": "second-entry",
	})

	tctx := nativefixture.Context(tmpDir)
	concurrentPath := filepath.Join(outDir, "a.txt")
	reviewed := false
	createdAfterCheck := false
	tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if filepath.Clean(change.Path) == filepath.Clean(concurrentPath) {
				reviewed = true
			}
		}
		return nil
	}
	// Create the target inside the post-snapshot policy check, which runs after
	// verifyHeldMutationSnapshot has already observed absence and right before
	// renameNoReplace publishes the staged file.
	ctx := tools.WithAgentPolicy(t.Context(), func(_ context.Context, targets []agentpolicy.Target) error {
		if reviewed && !createdAfterCheck {
			for _, target := range targets {
				if filepath.Clean(target.Path) == filepath.Clean(concurrentPath) {
					createdAfterCheck = true
					return os.WriteFile(concurrentPath, []byte("late-arriver"), 0o644)
				}
			}
		}
		return nil
	})

	tool := &ExtractArchiveTool{Boundary: extractTestBoundary(t)}
	res, err := tool.Extract(ctx, ExtractInput{Archive: "sdk.zip", Dest: "out", Overwrite: false}, tctx)
	testutil.FailErr(t, "extract without overwrite", err)
	if !createdAfterCheck {
		t.Fatal("policy hook never fired after snapshot check for a.txt")
	}
	if !slices.Contains(res.Skipped, "a.txt") {
		t.Fatalf("Skipped = %v, want a.txt", res.Skipped)
	}
	if res.Entries != 1 {
		t.Fatalf("Entries = %d, want 1 (b.txt only)", res.Entries)
	}
	gotA, err := os.ReadFile(concurrentPath)
	testutil.FailErr(t, "read a.txt", err)
	if string(gotA) != "late-arriver" {
		t.Fatalf("a.txt = %q, want late-arriver preserved", gotA)
	}
	gotB, err := os.ReadFile(filepath.Join(outDir, "b.txt"))
	testutil.FailErr(t, "read b.txt", err)
	if string(gotB) != "second-entry" {
		t.Fatalf("b.txt = %q, want second-entry", gotB)
	}
}
