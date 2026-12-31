package survey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeOversizedPayload(header string, total int, tailByte byte) []byte {
	buf := make([]byte, total)
	copy(buf, header)
	for i := len(header); i < total; i++ {
		buf[i] = ' '
	}
	buf[total-1] = tailByte
	return buf
}

func filesCoverageComplete(t *testing.T, tables map[string][][]any) (complete bool, found bool) {
	t.Helper()
	for _, row := range tables["coverage"] {
		if row[0] == "" && row[1] == "files" {
			return row[2] == int64(1), true
		}
	}
	return false, false
}

func diagnosticCounts(tables map[string][][]any) map[string]int {
	counts := map[string]int{}
	for _, row := range tables["diagnostics"] {
		if reason, ok := row[0].(string); ok {
			counts[reason]++
		}
	}
	return counts
}

func oversizedOmissionsForRelation(tables map[string][][]any, rel string) []string {
	var paths []string
	for _, row := range tables["diagnostics"] {
		if row[0] == "oversized" && row[2] == rel {
			if p, ok := row[4].(string); ok {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// TestOversizedSavedFileTailChangeAndCrossFileCompleteness verifies that
// listing an oversized saved file keeps the inventory complete, preserves
// cross-file resolution, adds exactly one oversized omission without changing
// unrelated rows, refuses Read with ErrOversized, binds Header to the
// full-content digest, and updates digests on tail changes at constant size
// and modification time.
func TestOversizedSavedFileTailChangeAndCrossFileCompleteness(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write", os.WriteFile(full, data, 0o600))
	}
	write("pkg/helper.go", []byte("package pkg\nfunc Helper() int { return 1 }\n"))
	write("pkg/caller.go", []byte("package pkg\nfunc Caller() int { return Helper() }\n"))

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"

	// Baseline before adding the oversized file.
	_, baseSrc, _ := scopedSource(t, root, tc)
	baseSnap, err := baseSrc.Load(t.Context(), []string{"files", "definitions", "calls", "coverage", "diagnostics"})
	testutil.FailErr(t, "load baseline", err)
	if len(baseSnap.Tables["files"]) != 2 || len(oversizedOmissionsForRelation(baseSnap.Tables, "calls")) != 0 {
		t.Fatalf("unexpected baseline: files=%d diags=%v", len(baseSnap.Tables["files"]), baseSnap.Tables["diagnostics"])
	}

	header := "package big\n// " + strings.Repeat("h", 64) + "\n"
	bodyA := makeOversizedPayload(header, graph.MaxFileBytes+128, 'A')
	bodyB := makeOversizedPayload(header, graph.MaxFileBytes+128, 'B')
	if !bytes.Equal(bodyA[:graph.MaxHeaderBytes], bodyB[:graph.MaxHeaderBytes]) {
		t.Fatal("test setup error: headers must match")
	}
	bigPath := filepath.Join(root, "big", "huge.go")
	write("big/huge.go", bodyA)
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "chtimes A", os.Chtimes(bigPath, fixedTime, fixedTime))

	viewA, srcA, _ := scopedSource(t, root, tc)
	diskReads := 0
	origCapture := viewA.Capture
	viewA.Capture = func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
		if filepath.Base(path) == "huge.go" {
			diskReads++
		}
		return origCapture(ctx, path)
	}
	filesA, err := viewA.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list A", err)
	filesA2, err := viewA.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list A repeat", err)
	// First scan captures once (or twice if unsettled on coarse-clock filesystems);
	// the second call reuses the cached view.
	if diskReads < 1 || diskReads > 2 || len(filesA) != 3 || len(filesA2) != 3 {
		t.Fatalf("unexpected reads=%d len=%d/%d", diskReads, len(filesA), len(filesA2))
	}
	var bigFileA graph.File
	for _, f := range filesA {
		if f.Path == "big/huge.go" {
			bigFileA = f
		}
	}
	wantDigestA := sha256Hex(bodyA)
	if bigFileA.Path != "big/huge.go" || bigFileA.Lang != "go" || bigFileA.Size != int64(len(bodyA)) || bigFileA.Digest != wantDigestA {
		t.Fatalf("oversized entry mismatch: got=%+v wantDigest=%s wantSize=%d", bigFileA, wantDigestA, len(bodyA))
	}
	assertOversizedReadAndHeader(t, viewA, bigFileA, bodyA[:graph.MaxHeaderBytes])

	snapA, err := srcA.Load(t.Context(), []string{"files", "definitions", "calls", "coverage", "diagnostics"})
	testutil.FailErr(t, "load A", err)
	if complete, found := filesCoverageComplete(t, snapA.Tables); !found || !complete {
		t.Fatalf("files coverage not complete: found=%v complete=%v coverage=%v", found, complete, snapA.Tables["coverage"])
	}
	diagsA := diagnosticCounts(snapA.Tables)
	omittedCalls := oversizedOmissionsForRelation(snapA.Tables, "calls")
	if diagsA["inventory_partial"] != 0 || len(omittedCalls) != 1 || omittedCalls[0] != "big/huge.go" {
		t.Fatalf("expected exact +1 oversized omission for big/huge.go: diags=%v omitted=%v", diagsA, omittedCalls)
	}
	if !reflect.DeepEqual(snapA.Tables["calls"], baseSnap.Tables["calls"]) || !reflect.DeepEqual(snapA.Tables["definitions"], baseSnap.Tables["definitions"]) {
		t.Fatalf("unrelated rows changed after adding oversized file: calls=%v/%v defs=%v/%v", snapA.Tables["calls"], baseSnap.Tables["calls"], snapA.Tables["definitions"], baseSnap.Tables["definitions"])
	}
	if gotDigest := filesRowDigest(snapA.Tables, "big/huge.go"); gotDigest != wantDigestA {
		t.Fatalf("files relation digest=%q want=%q", gotDigest, wantDigestA)
	}

	narrowView, _, _ := scopedSource(t, root, tc)
	narrowFiles, err := narrowView.FilesAt(t.Context(), graph.ReadsPath, "big/huge.go")
	testutil.FailErr(t, "FilesAt oversized", err)
	if len(narrowFiles) != 1 || narrowFiles[0] != bigFileA {
		t.Fatalf("FilesAt mismatch: %+v", narrowFiles)
	}

	write("big/huge.go", bodyB)
	testutil.FailErr(t, "chtimes B", os.Chtimes(bigPath, fixedTime, fixedTime))

	viewB, srcB, _ := scopedSource(t, root, tc)
	filesB, err := viewB.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list B", err)
	var bigFileB graph.File
	for _, f := range filesB {
		if f.Path == "big/huge.go" {
			bigFileB = f
		}
	}
	wantDigestB := sha256Hex(bodyB)
	if bigFileB.Digest != wantDigestB || bigFileB.Digest == bigFileA.Digest {
		t.Fatalf("tail change at constant size+mtime did not change digest: A=%s B=%s wantB=%s", bigFileA.Digest, bigFileB.Digest, wantDigestB)
	}
	snapB, err := srcB.Load(t.Context(), []string{"files", "definitions", "calls", "coverage", "diagnostics"})
	testutil.FailErr(t, "load B", err)
	if snapB.ContentDigest == snapA.ContentDigest {
		t.Fatalf("tail change did not change source ContentDigest: %s", snapB.ContentDigest)
	}
	if gotDigest := filesRowDigest(snapB.Tables, "big/huge.go"); gotDigest != wantDigestB {
		t.Fatalf("files relation digest after tail change=%q want=%q", gotDigest, wantDigestB)
	}
}

func assertOversizedReadAndHeader(t *testing.T, view *DatabaseView, file graph.File, wantHeader []byte) {
	t.Helper()
	if data, err := view.Read(t.Context(), file); !errors.Is(err, graph.ErrOversized) || data != nil {
		t.Fatalf("Read on oversized file: data=%d err=%v, want ErrOversized", len(data), err)
	}
	gotHeader, err := view.Header(t.Context(), file)
	testutil.FailErr(t, "Header", err)
	if !bytes.Equal(gotHeader, wantHeader) {
		t.Fatalf("Header mismatch: got len=%d want len=%d", len(gotHeader), len(wantHeader))
	}
	staleHeaderDigest := file
	staleHeaderDigest.Digest = sha256Hex(wantHeader)
	if h, err := view.Header(t.Context(), staleHeaderDigest); !errors.Is(err, graph.ErrRevoked) || h != nil {
		t.Fatalf("Header accepted mismatched digest: len=%d err=%v", len(h), err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if h, err := view.Header(canceled, file); !errors.Is(err, context.Canceled) || h != nil {
		t.Fatalf("Header ignored canceled context: len=%d err=%v", len(h), err)
	}
}

func filesRowDigest(tables map[string][][]any, path string) string {
	for _, row := range tables["files"] {
		if row[0] == path {
			s, _ := row[2].(string)
			return s
		}
	}
	return ""
}

func TestOversizedUnsavedDraftAndTailChange(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "small.java"), []byte("package a;\nclass Small {}\n"), 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"

	header := "package com.example.big;\npublic class Huge {}\n"
	draftA := string(makeOversizedPayload(header, graph.MaxFileBytes+64, '1'))
	draftB := string(makeOversizedPayload(header, graph.MaxFileBytes+64, '2'))
	docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{
		"Huge.java": {ID: "d1", Path: "Huge.java", RootID: "r1", Revision: 1, Text: draftA, Dirty: true, Absent: true},
	}}
	tc.Source.EditorDocuments = docs

	viewA, srcA, _ := scopedSource(t, root, tc)
	filesA, err := viewA.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list draft A", err)
	var hugeA graph.File
	for _, f := range filesA {
		if f.Path == "Huge.java" {
			hugeA = f
		}
	}
	wantA := sha256Hex([]byte(draftA))
	if hugeA.Lang != "java" || hugeA.Size != int64(len(draftA)) || hugeA.Digest != wantA {
		t.Fatalf("oversized draft entry mismatch: %+v wantDigest=%s", hugeA, wantA)
	}
	if b, err := viewA.Read(t.Context(), hugeA); !errors.Is(err, graph.ErrOversized) || b != nil {
		t.Fatalf("Read on oversized draft: len=%d err=%v", len(b), err)
	}
	hdr, err := viewA.Header(t.Context(), hugeA)
	testutil.FailErr(t, "Header draft A", err)
	if string(hdr) != draftA[:graph.MaxHeaderBytes] {
		t.Fatalf("draft header mismatch: len=%d", len(hdr))
	}
	snapA, err := srcA.Load(t.Context(), []string{"files", "definitions", "coverage", "diagnostics"})
	testutil.FailErr(t, "load draft A", err)
	if complete, found := filesCoverageComplete(t, snapA.Tables); !found || !complete {
		t.Fatalf("draft oversized made inventory partial: %v", snapA.Tables["coverage"])
	}
	diagsA := diagnosticCounts(snapA.Tables)
	if diagsA["inventory_partial"] != 0 || diagsA["oversized"] == 0 {
		t.Fatalf("unexpected draft diagnostics: %v", diagsA)
	}
	// Header must never be parsed as definitions.
	for _, row := range snapA.Tables["definitions"] {
		if row[4] == "Huge.java" {
			t.Fatalf("oversized draft header leaked into definitions: %v", row)
		}
	}

	// Update draft tail past 64 KiB at constant size.
	docs.drafts["Huge.java"] = tools.EditorDocumentText{ID: "d1", Path: "Huge.java", RootID: "r1", Revision: 2, Text: draftB, Dirty: true, Absent: true}
	viewB, srcB, _ := scopedSource(t, root, tc)
	snapB, err := srcB.Load(t.Context(), []string{"files", "definitions", "coverage", "diagnostics"})
	testutil.FailErr(t, "load draft B", err)
	if snapB.ContentDigest == snapA.ContentDigest {
		t.Fatalf("draft tail change did not change ContentDigest: %s", snapB.ContentDigest)
	}
	filesB, err := viewB.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list draft B", err)
	var hugeB graph.File
	for _, f := range filesB {
		if f.Path == "Huge.java" {
			hugeB = f
		}
	}
	if hugeB.Digest != sha256Hex([]byte(draftB)) || hugeB.Digest == hugeA.Digest {
		t.Fatalf("draft tail digest unchanged: A=%s B=%s", hugeA.Digest, hugeB.Digest)
	}
}

func TestOversizedCrossingSizeLimitBothDirections(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "flip.py")
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"

	exactLimit := makeOversizedPayload("def f(): return 1\n", graph.MaxFileBytes, '\n')
	overLimit := makeOversizedPayload("def f(): return 1\n", graph.MaxFileBytes+1, '\n')
	smallAgain := []byte("def f(): return 2\n")

	steps := []struct {
		name      string
		data      []byte
		oversized bool
	}{
		{"at_limit", exactLimit, false},
		{"over_limit", overLimit, true},
		{"back_under", smallAgain, false},
	}
	for _, step := range steps {
		testutil.FailErr(t, "write "+step.name, os.WriteFile(target, step.data, 0o600))
		view, src, _ := scopedSource(t, root, tc)
		files, err := view.Files(t.Context(), graph.ReadsPath)
		testutil.FailErr(t, "list "+step.name, err)
		if len(files) != 1 || files[0].Size != int64(len(step.data)) || files[0].Digest != sha256Hex(step.data) {
			t.Fatalf("%s: unexpected file=%+v", step.name, files)
		}
		got, readErr := view.Read(t.Context(), files[0])
		if step.oversized {
			if !errors.Is(readErr, graph.ErrOversized) || got != nil {
				t.Fatalf("%s: expected ErrOversized, got len=%d err=%v", step.name, len(got), readErr)
			}
		} else {
			testutil.FailErr(t, "read "+step.name, readErr)
			if !bytes.Equal(got, step.data) {
				t.Fatalf("%s: read content mismatch", step.name)
			}
		}
		snap, err := src.Load(t.Context(), []string{"files", "definitions", "coverage", "diagnostics"})
		testutil.FailErr(t, "load "+step.name, err)
		if complete, found := filesCoverageComplete(t, snap.Tables); !found || !complete {
			t.Fatalf("%s: inventory should stay complete: %v", step.name, snap.Tables["coverage"])
		}
		diags := diagnosticCounts(snap.Tables)
		if step.oversized && diags["oversized"] == 0 {
			t.Fatalf("%s: expected oversized diagnostic, got %v", step.name, diags)
		}
		if !step.oversized && (diags["oversized"] != 0 || len(snap.Tables["definitions"]) == 0) {
			t.Fatalf("%s: expected parsed definitions without oversized diagnostic: defs=%d diags=%v", step.name, len(snap.Tables["definitions"]), diags)
		}
	}
}

func TestOversizedUnreadableFileRemainsPartial(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write ok", os.WriteFile(filepath.Join(root, "ok.py"), []byte("def ok(): return 1\n"), 0o600))
	testutil.FailErr(t, "write unreadable", os.WriteFile(filepath.Join(root, "unreadable.py"), []byte("def secret(): return 2\n"), 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"

	view, src, _ := scopedSource(t, root, tc)
	orig := view.Capture
	view.Capture = func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
		if filepath.Base(path) == "unreadable.py" {
			return sourceview.InventoryCapture{}, os.ErrPermission
		}
		return orig(ctx, path)
	}
	files, err := view.Files(t.Context(), graph.ReadsPath)
	if !errors.Is(err, graph.ErrInventoryPartial) {
		t.Fatalf("expected ErrInventoryPartial for unreadable file, got files=%v err=%v", files, err)
	}
	snap, err := src.Load(t.Context(), []string{"files", "coverage", "diagnostics"})
	testutil.FailErr(t, "load partial", err)
	if complete, found := filesCoverageComplete(t, snap.Tables); !found || complete {
		t.Fatalf("expected partial files coverage, got found=%v complete=%v", found, complete)
	}
	diags := diagnosticCounts(snap.Tables)
	if diags["inventory_partial"] == 0 {
		t.Fatalf("expected inventory_partial diagnostic, got %v", diags)
	}
}

func TestOversizedClosedViewAndNormalHeader(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "norm.kt"), []byte("package demo\nfun main() {}\n"), 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	view, _, _ := scopedSource(t, root, tc)
	files, err := view.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list", err)
	hdr, err := view.Header(t.Context(), files[0])
	testutil.FailErr(t, "header normal", err)
	if string(hdr) != "package demo\nfun main() {}\n" {
		t.Fatalf("unexpected normal header: %q", hdr)
	}
	view.Close()
	if h, err := view.Header(t.Context(), files[0]); !errors.Is(err, graph.ErrRevoked) || h != nil {
		t.Fatalf("closed view served header: len=%d err=%v", len(h), err)
	}
}

func TestOversizedDecodedExpansionListsOversized(t *testing.T) {
	root := t.TempDir()
	// UTF-16LE BOM (2 bytes) + 25 × U+4E2D ('中', 50 bytes) = 52 raw bytes (<= 64),
	// which decodes to 75 UTF-8 bytes (> 64 byte limit).
	raw := make([]byte, 0, 52)
	raw = append(raw, 0xFF, 0xFE)
	for range 25 {
		raw = append(raw, 0x2D, 0x4E)
	}
	full := filepath.Join(root, "utf16.py")
	testutil.FailErr(t, "write", os.WriteFile(full, raw, 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	boundary := testfixture.Boundary(t)
	m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 20, State: 8 << 20})
	testutil.FailErr(t, "budget", err)
	revisions := native.ExecutionRevisions{Boundary: boundary, Memory: m}
	reads := revisions.InventorySources(tc, "r1", 64, 16)
	defer reads.Close()
	got, err := reads.Capture(t.Context(), full)
	testutil.FailErr(t, "capture", err)
	wantText := strings.Repeat("中", 25)
	if !got.Oversized || got.Text != "" || got.Size != int64(len(wantText)) || len(got.Header) != 16 || got.Digest != sha256Hex([]byte(wantText)) {
		t.Fatalf("unexpected decoded oversized capture: %+v", got)
	}
	got.Close()
	// Directory capture fails cleanly with READ_IS_DIRECTORY without leaking memory.
	subDir := filepath.Join(root, "sub")
	testutil.FailErr(t, "mkdir", os.MkdirAll(subDir, 0o700))
	if _, err := reads.Capture(t.Context(), subDir); err == nil {
		t.Fatal("expected error capturing directory")
	}
	// Tight memory budget rejects oversized header reservation without leaking.
	tight, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 20, State: 8})
	testutil.FailErr(t, "tight budget", err)
	tightRev := native.ExecutionRevisions{Boundary: boundary, Memory: tight}
	tightReads := tightRev.InventorySources(tc, "r1", 64, 16)
	defer tightReads.Close()
	bigPath := filepath.Join(root, "big.py")
	testutil.FailErr(t, "write big", os.WriteFile(bigPath, makeOversizedPayload("x=1\n", 128, 'z'), 0o600))
	if _, err := tightReads.Capture(t.Context(), bigPath); err == nil {
		t.Fatal("expected memory limit error on tight header reservation")
	}
	if usage := tight.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("tight memory leaked: %+v", usage)
	}
	if usage := m.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("memory leaked: %+v", usage)
	}
}

// TestOversizedWarmedDigestConsumerInvalidatedOnTailChange proves that warmed
// digest-keyed consumers (shared graph.Cache, ContentDigest-keyed snapshot
// cache, and File.Digest-keyed entry cache) cannot reuse stale data after a
// same-size, same-timestamp tail change past 64 KiB.
func TestOversizedWarmedDigestConsumerInvalidatedOnTailChange(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write", os.WriteFile(full, data, 0o600))
	}
	write("pkg/helper.go", []byte("package pkg\nfunc Helper() int { return 1 }\n"))
	write("pkg/caller.go", []byte("package pkg\nfunc Caller() int { return Helper() }\n"))

	header := "package big\n// " + strings.Repeat("c", 64) + "\n"
	bodyA := makeOversizedPayload(header, graph.MaxFileBytes+256, 'A')
	bodyB := makeOversizedPayload(header, graph.MaxFileBytes+256, 'B')
	bigPath := filepath.Join(root, "big", "huge.go")
	write("big/huge.go", bodyA)
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "chtimes A", os.Chtimes(bigPath, fixedTime, fixedTime))

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	baseView, _, _ := scopedSource(t, root, tc)
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	parser := sourceparse.New()
	var parses tsparsetest.Counter
	ctx := parses.Count(t.Context())

	warmedSnapshots := map[string]string{}
	warmedFiles := map[graph.File]string{}

	loadFresh := func(snapshotID string) (*DatabaseView, graph.File, string) {
		v := *baseView
		v.IdentityValue.SnapshotID = snapshotID
		defer v.Close()
		src := graph.NewSourceWithBudget(cache, &v, parser, nil)
		defer src.Close()
		snap, err := src.Load(ctx, []string{"files", "calls"})
		testutil.FailErr(t, "load "+snapshotID, err)
		files, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, "files "+snapshotID, err)
		var big graph.File
		for _, f := range files {
			if f.Path == "big/huge.go" {
				big = f
			}
		}
		return &v, big, snap.ContentDigest
	}

	// Warm invocation 1 and verify invocation 2 hits both the shared graph.Cache and digest caches.
	_, bigA1, digestA1 := loadFresh("s1")
	warmedSnapshots[digestA1] = "v1"
	warmedFiles[bigA1] = "v1"
	parsesAfterWarm := parses.Load()

	_, bigA2, digestA2 := loadFresh("s2")
	if digestA2 != digestA1 || bigA2 != bigA1 || warmedSnapshots[digestA2] != "v1" || warmedFiles[bigA2] != "v1" {
		t.Fatalf("warm repeat missed digest cache: A1=%s A2=%s", digestA1, digestA2)
	}
	if parses.Load() != parsesAfterWarm || cache.Stats().Hits == 0 {
		t.Fatalf("shared graph.Cache did not warm: parses=%d/%d hits=%d", parses.Load(), parsesAfterWarm, cache.Stats().Hits)
	}

	// Mutate only bytes past 64 KiB at constant size and constant mtime.
	write("big/huge.go", bodyB)
	testutil.FailErr(t, "chtimes B", os.Chtimes(bigPath, fixedTime, fixedTime))

	vB := *baseView
	vB.IdentityValue.SnapshotID = "s3"
	defer vB.Close()
	srcB := graph.NewSourceWithBudget(cache, &vB, parser, nil)
	defer srcB.Close()
	snapB, err := srcB.Load(ctx, []string{"files", "calls"})
	testutil.FailErr(t, "load s3", err)
	filesB, err := vB.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "files s3", err)
	var bigB graph.File
	for _, f := range filesB {
		if f.Path == "big/huge.go" {
			bigB = f
		}
	}
	if _, reused := warmedSnapshots[snapB.ContentDigest]; reused {
		t.Fatalf("warmed snapshot consumer reused stale ContentDigest %s after tail change", snapB.ContentDigest)
	}
	if _, reused := warmedFiles[bigB]; reused {
		t.Fatalf("warmed file consumer reused stale File key %+v after tail change", bigB)
	}
	// Stale File identity from A cannot read a header on view B.
	if h, err := vB.Header(ctx, bigA1); !errors.Is(err, graph.ErrRevoked) || h != nil {
		t.Fatalf("view B served header for stale digest from A: len=%d err=%v", len(h), err)
	}
	// Unchanged normal files still hit the warmed shared cache.
	if parses.Load() != parsesAfterWarm {
		t.Fatalf("unchanged files were unexpectedly reparsed: before=%d after=%d", parsesAfterWarm, parses.Load())
	}
}

// TestOversizedHeaderExactBoundary proves that Header returns exactly
// graph.MaxHeaderBytes from byte 0 without extending past 64 KiB to complete a
// straddling Java package clause or trimming a straddling multibyte UTF-8 rune.
func TestOversizedHeaderExactBoundary(t *testing.T) {
	root := t.TempDir()
	// Java: package clause straddles byte 65536 (MaxHeaderBytes).
	javaPad := "// " + strings.Repeat("a", graph.MaxHeaderBytes-16) + "\n"
	javaBody := makeOversizedPayload(javaPad+"package com.example.boundary;\n", graph.MaxFileBytes+64, 'J')
	// Kotlin: 3-byte UTF-8 rune '中' straddles byte 65535..65537.
	ktPad := "// " + strings.Repeat("b", graph.MaxHeaderBytes-4)
	ktBody := makeOversizedPayload(ktPad+"中\npackage demo\n", graph.MaxFileBytes+64, 'K')

	testutil.FailErr(t, "write java", os.WriteFile(filepath.Join(root, "Boundary.java"), javaBody, 0o600))
	testutil.FailErr(t, "write kt", os.WriteFile(filepath.Join(root, "Boundary.kt"), ktBody, 0o600))

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	view, _, _ := scopedSource(t, root, tc)
	files, err := view.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list boundary files", err)
	if len(files) != 2 {
		t.Fatalf("expected 2 boundary files, got %d", len(files))
	}
	wantBodies := map[string][]byte{"Boundary.java": javaBody, "Boundary.kt": ktBody}
	for _, f := range files {
		want := wantBodies[f.Path]
		if f.Size != int64(len(want)) || f.Digest != sha256Hex(want) {
			t.Fatalf("%s: metadata mismatch %+v", f.Path, f)
		}
		if b, err := view.Read(t.Context(), f); !errors.Is(err, graph.ErrOversized) || b != nil {
			t.Fatalf("%s: Read returned len=%d err=%v, want ErrOversized", f.Path, len(b), err)
		}
		hdr, err := view.Header(t.Context(), f)
		testutil.FailErr(t, "Header "+f.Path, err)
		if len(hdr) != graph.MaxHeaderBytes || !bytes.Equal(hdr, want[:graph.MaxHeaderBytes]) {
			t.Fatalf("%s: Header did not match exact 64 KiB boundary: got len=%d", f.Path, len(hdr))
		}
	}
}
