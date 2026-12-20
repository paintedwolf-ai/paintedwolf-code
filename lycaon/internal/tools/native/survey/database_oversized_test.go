package survey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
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

// TestOversizedFileListedNotHidden verifies that oversized files are listed
// with full-content digests without marking the inventory partial:
// - Saved and unsaved-draft oversized files are listed with full size and full-content SHA-256 without marking inventory partial.
// - Changing only bytes past 64 KiB at constant size and mtime changes File.Digest, files relation digest, and Snapshot.ContentDigest.
// - Crossing MaxFileBytes in either direction relists in the new state.
// - Read refuses oversized files with graph.ErrOversized; Header returns first 64 KiB bound to full-content digest.
// - Unreadable files still mark inventory partial.
func TestOversizedFileListedNotHidden(t *testing.T) {
	t.Run("saved_tail_change_and_cross_file_completeness", func(t *testing.T) {
		root := t.TempDir()
		write := func(rel string, data []byte) {
			t.Helper()
			full := filepath.Join(root, filepath.FromSlash(rel))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
			testutil.FailErr(t, "write", os.WriteFile(full, data, 0o600))
		}
		write("pkg/helper.go", []byte("package pkg\nfunc Helper() int { return 1 }\n"))
		write("pkg/caller.go", []byte("package pkg\nfunc Caller() int { return Helper() }\n"))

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

		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"

		// First invocation: bodyA
		viewA, srcA, _ := scopedSource(t, root, tc)
		diskReads := 0
		origCapture := viewA.Capture
		viewA.Capture = func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
			if filepath.Base(path) == "huge.go" {
				diskReads++
			}
			return origCapture(ctx, path)
		}
		filesA, err := viewA.Files(t.Context())
		testutil.FailErr(t, "list A", err)
		// Repeating Files within the same invocation reuses the pinned capture.
		filesA2, err := viewA.Files(t.Context())
		testutil.FailErr(t, "list A repeat", err)
		if diskReads != 1 || len(filesA) != 3 || len(filesA2) != 3 {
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

		// Read must refuse with graph.ErrOversized; never return header as document.
		if data, err := viewA.Read(t.Context(), bigFileA); !errors.Is(err, graph.ErrOversized) || data != nil {
			t.Fatalf("Read on oversized file: data=%d err=%v, want ErrOversized", len(data), err)
		}

		// Header returns first 64 KiB bound to full-content digest.
		gotHeader, err := viewA.Header(t.Context(), bigFileA)
		testutil.FailErr(t, "Header A", err)
		if !bytes.Equal(gotHeader, bodyA[:graph.MaxHeaderBytes]) {
			t.Fatalf("Header mismatch: got len=%d want len=%d", len(gotHeader), graph.MaxHeaderBytes)
		}
		// Header rejects mismatched digest (e.g. header-only digest).
		staleHeaderDigest := bigFileA
		staleHeaderDigest.Digest = sha256Hex(bodyA[:graph.MaxHeaderBytes])
		if h, err := viewA.Header(t.Context(), staleHeaderDigest); !errors.Is(err, graph.ErrRevoked) || h != nil {
			t.Fatalf("Header accepted mismatched digest: len=%d err=%v", len(h), err)
		}
		// Header respects cancellation.
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if h, err := viewA.Header(canceled, bigFileA); !errors.Is(err, context.Canceled) || h != nil {
			t.Fatalf("Header ignored canceled context: len=%d err=%v", len(h), err)
		}

		// Graph query: inventory is complete, cross-file Go calls in pkg/ still resolve,
		// big/huge.go appears in files with full digest and in diagnostics as oversized.
		snapA, err := srcA.Load(t.Context(), []string{"files", "calls", "coverage", "diagnostics"})
		testutil.FailErr(t, "load A", err)
		complete, found := filesCoverageComplete(t, snapA.Tables)
		if !found || !complete {
			t.Fatalf("files coverage not complete: found=%v complete=%v coverage=%v", found, complete, snapA.Tables["coverage"])
		}
		diagsA := diagnosticCounts(snapA.Tables)
		if diagsA["inventory_partial"] != 0 || diagsA["oversized"] == 0 {
			t.Fatalf("unexpected diagnostics: %v", diagsA)
		}
		if len(snapA.Tables["calls"]) != 1 || snapA.Tables["calls"][0][0] != "pkg.Caller" || snapA.Tables["calls"][0][1] != "pkg.Helper" {
			t.Fatalf("cross-file call in unrelated Go package lost: %v", snapA.Tables["calls"])
		}
		var filesRowDigestA string
		for _, row := range snapA.Tables["files"] {
			if row[0] == "big/huge.go" {
				filesRowDigestA, _ = row[2].(string)
			}
		}
		if filesRowDigestA != wantDigestA {
			t.Fatalf("files relation digest=%q want=%q", filesRowDigestA, wantDigestA)
		}

		// FilesAt on the oversized file lists it cleanly without ErrInventoryPartial.
		narrowView, _, _ := scopedSource(t, root, tc)
		narrowFiles, err := narrowView.FilesAt(t.Context(), "big/huge.go")
		testutil.FailErr(t, "FilesAt oversized", err)
		if len(narrowFiles) != 1 || narrowFiles[0] != bigFileA {
			t.Fatalf("FilesAt mismatch: %+v", narrowFiles)
		}

		// Mutate only bytes past 64 KiB at constant size and constant mtime.
		write("big/huge.go", bodyB)
		testutil.FailErr(t, "chtimes B", os.Chtimes(bigPath, fixedTime, fixedTime))

		viewB, srcB, _ := scopedSource(t, root, tc)
		filesB, err := viewB.Files(t.Context())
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
		snapB, err := srcB.Load(t.Context(), []string{"files", "calls", "coverage", "diagnostics"})
		testutil.FailErr(t, "load B", err)
		if snapB.ContentDigest == snapA.ContentDigest {
			t.Fatalf("tail change did not change source ContentDigest: %s", snapB.ContentDigest)
		}
		var filesRowDigestB string
		for _, row := range snapB.Tables["files"] {
			if row[0] == "big/huge.go" {
				filesRowDigestB, _ = row[2].(string)
			}
		}
		if filesRowDigestB != wantDigestB {
			t.Fatalf("files relation digest after tail change=%q want=%q", filesRowDigestB, wantDigestB)
		}
	})

	t.Run("unsaved_draft_oversized_and_tail_change", func(t *testing.T) {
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
		filesA, err := viewA.Files(t.Context())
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
		filesB, err := viewB.Files(t.Context())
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
	})

	t.Run("crossing_size_limit_both_directions", func(t *testing.T) {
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
			files, err := view.Files(t.Context())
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
	})

	t.Run("unreadable_file_still_marks_inventory_partial", func(t *testing.T) {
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
		files, err := view.Files(t.Context())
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
	})

	t.Run("closed_view_and_normal_file_header", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "norm.kt"), []byte("package demo\nfun main() {}\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		view, _, _ := scopedSource(t, root, tc)
		files, err := view.Files(t.Context())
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
	})

	t.Run("decoded_expansion_above_limit_lists_oversized", func(t *testing.T) {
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
		capture, closeReads := revisions.InventorySources(tc, "r1", 64, 16)
		defer closeReads()
		got, err := capture(t.Context(), full)
		testutil.FailErr(t, "capture", err)
		wantText := strings.Repeat("中", 25)
		if !got.Oversized || got.Text != "" || got.Size != int64(len(wantText)) || len(got.Header) != 16 || got.Digest != sha256Hex([]byte(wantText)) {
			t.Fatalf("unexpected decoded oversized capture: %+v", got)
		}
		got.Close()
		if usage := m.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
			t.Fatalf("memory leaked: %+v", usage)
		}
	})
}
