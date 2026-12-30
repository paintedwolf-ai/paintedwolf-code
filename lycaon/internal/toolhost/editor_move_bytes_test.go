package toolhost_test

import (
	"bytes"
	"context"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenFileMoveAndWritePreserveExactEncodingAndLineEndings(t *testing.T) {
	cases := []struct {
		name        string
		targetBytes []byte
		sourceBytes []byte
	}{
		{
			name:        "utf8_lf_onto_utf8_bom_crlf",
			targetBytes: testutil.EncodeTextFixture(t, "old\r\nlines\r\n", textfile.UTF8BOM),
			sourceBytes: []byte("#!/bin/sh\necho hi\n"),
		},
		{
			name:        "utf8_bom_crlf_onto_utf8_lf",
			targetBytes: []byte("plain\n"),
			sourceBytes: testutil.EncodeTextFixture(t, "bom\r\nlines\r\n", textfile.UTF8BOM),
		},
		{
			name:        "utf16le_lf_onto_utf8_lf",
			targetBytes: []byte("plain\n"),
			sourceBytes: testutil.EncodeTextFixture(t, "hello\nworld\n", textfile.UTF16LEBOM),
		},
		{
			name:        "utf16be_crlf_onto_utf8_bom",
			targetBytes: testutil.EncodeTextFixture(t, "bom\n", textfile.UTF8BOM),
			sourceBytes: testutil.EncodeTextFixture(t, "wide\r\nbe\r\n", textfile.UTF16BEBOM),
		},
		{
			name:        "utf8_no_trailing_newline_onto_crlf_with_trailing_newline",
			targetBytes: []byte("old\r\n"),
			sourceBytes: []byte("no-trailing-lf"),
		},
		{
			name:        "utf8_same_text_strip_bom",
			targetBytes: testutil.EncodeTextFixture(t, "same text\n", textfile.UTF8BOM),
			sourceBytes: []byte("same text\n"),
		},
	}

	for _, tcCase := range cases {
		t.Run("move/"+tcCase.name, func(t *testing.T) {
			runMove := func(openTarget bool) []byte {
				f := newNoChangeFixture(t)
				testutil.FailErr(t, "write src", os.WriteFile(filepath.Join(f.dir, "src.txt"), tcCase.sourceBytes, 0o600))
				testutil.FailErr(t, "write dst", os.WriteFile(filepath.Join(f.dir, "dst.txt"), tcCase.targetBytes, 0o600))
				roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.dir}}
				srcSHA := pythondocuments.SHA256Hex(tcCase.sourceBytes)
				srcBase := pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "disk:" + srcSHA, DiskSHA256: srcSHA}
				dstSHA := pythondocuments.SHA256Hex(tcCase.targetBytes)
				dstBase := pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "disk:" + dstSHA, DiskSHA256: dstSHA}

				var bridge pythondocuments.EditorBridge
				if openTarget {
					_, err := f.svc.Open(t.Context(), f.project, "dst.txt", "r1", "", "window-1", nil)
					testutil.FailErr(t, "open dst.txt", err)
					bridge = toolhost.NewEditorDocumentsBridge(f.tc)
					capDraft, ok, err := bridge.CaptureDraft(t.Context(), "r1", "", "dst.txt")
					testutil.FailErr(t, "capture dst draft", err)
					if !ok {
						t.Fatal("expected dst.txt to be open")
					}
					dstBase = pythondocuments.RevisionFromEditorDraft("r1", "", capDraft)
				} else {
					f.tc.Source.EditorDocuments = nil
				}
				door := native.NewPythonMutationDoor(f.tc, roots)
				store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
				_, err := store.PublishMove(t.Context(), pythondocuments.PublishMoveRequest{
					Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
					SourceBaseRevision: srcBase,
					Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
					TargetBaseRevision: dstBase,
				})
				testutil.FailErr(t, "PublishMove", err)
				got, err := os.ReadFile(filepath.Join(f.dir, "dst.txt"))
				testutil.FailErr(t, "read dst.txt", err)
				return got
			}

			closedBytes := runMove(false)
			openBytes := runMove(true)
			if !bytes.Equal(closedBytes, tcCase.sourceBytes) {
				t.Fatalf("closed move bytes = %x, want %x", closedBytes, tcCase.sourceBytes)
			}
			if !bytes.Equal(openBytes, closedBytes) {
				t.Fatalf("open move bytes = %x, want exact closed bytes %x", openBytes, closedBytes)
			}
		})

		t.Run("write/"+tcCase.name, func(t *testing.T) {
			f := newNoChangeFixture(t)
			testutil.FailErr(t, "write dst", os.WriteFile(filepath.Join(f.dir, "dst.txt"), tcCase.targetBytes, 0o600))
			_, err := f.svc.Open(t.Context(), f.project, "dst.txt", "r1", "", "window-1", nil)
			testutil.FailErr(t, "open dst.txt", err)
			roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.dir}}
			bridge := toolhost.NewEditorDocumentsBridge(f.tc)
			capDraft, ok, err := bridge.CaptureDraft(t.Context(), "r1", "", "dst.txt")
			testutil.FailErr(t, "capture dst draft", err)
			if !ok {
				t.Fatal("expected dst.txt to be open")
			}
			dstBase := pythondocuments.RevisionFromEditorDraft("r1", "", capDraft)
			door := native.NewPythonMutationDoor(f.tc, roots)
			store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
			_, err = store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
				BaseRevision: dstBase,
				Bytes:        tcCase.sourceBytes,
			})
			testutil.FailErr(t, "PublishWrite", err)
			got, err := os.ReadFile(filepath.Join(f.dir, "dst.txt"))
			testutil.FailErr(t, "read dst.txt", err)
			if !bytes.Equal(got, tcCase.sourceBytes) {
				t.Fatalf("open write bytes = %x, want exact bytes %x", got, tcCase.sourceBytes)
			}
		})
	}
}

func TestOpenFileMoveUnrepresentableBytesFailBeforeReview(t *testing.T) {
	for _, bad := range []struct {
		name string
		data []byte
	}{
		{"binary_nul", []byte{0x00, 0x01, 0x02, 0xff}},
		{"mixed_eol", []byte("one\r\ntwo\n")},
	} {
		t.Run(bad.name, func(t *testing.T) {
			f := newNoChangeFixture(t)
			origDst := []byte("original-open\n")
			testutil.FailErr(t, "write src", os.WriteFile(filepath.Join(f.dir, "src.txt"), bad.data, 0o600))
			testutil.FailErr(t, "write dst", os.WriteFile(filepath.Join(f.dir, "dst.txt"), origDst, 0o600))
			doc, err := f.svc.Open(t.Context(), f.project, "dst.txt", "r1", "", "window-1", nil)
			testutil.FailErr(t, "open dst.txt", err)
			beforeRev := doc.Revision

			reviewCalls := 0
			f.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) { return true, nil }
			f.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
				reviewCalls++
				return nil
			}

			roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.dir}}
			bridge := toolhost.NewEditorDocumentsBridge(f.tc)
			capDraft, _, err := bridge.CaptureDraft(t.Context(), "r1", "", "dst.txt")
			testutil.FailErr(t, "capture dst draft", err)
			srcSHA := pythondocuments.SHA256Hex(bad.data)
			door := native.NewPythonMutationDoor(f.tc, roots)
			store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
			_, err = store.PublishMove(t.Context(), pythondocuments.PublishMoveRequest{
				Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
				SourceBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "disk:" + srcSHA, DiskSHA256: srcSHA},
				Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
				TargetBaseRevision: pythondocuments.RevisionFromEditorDraft("r1", "", capDraft),
			})
			if err == nil {
				t.Fatalf("PublishMove(%s) succeeded, want error before review", bad.name)
			}
			if reviewCalls != 0 {
				t.Fatalf("reviewCalls = %d, want 0 (must fail before asking)", reviewCalls)
			}
			gotDst, err := os.ReadFile(filepath.Join(f.dir, "dst.txt"))
			testutil.FailErr(t, "read dst", err)
			if !bytes.Equal(gotDst, origDst) {
				t.Fatalf("dst changed on disk: %x", gotDst)
			}
			gotSrc, err := os.ReadFile(filepath.Join(f.dir, "src.txt"))
			testutil.FailErr(t, "read src", err)
			if !bytes.Equal(gotSrc, bad.data) {
				t.Fatalf("src changed on disk")
			}
			afterDoc, ok, err := f.svc.OpenText(t.Context(), f.project.ID, sourcebranch.Trunk, "r1", "dst.txt")
			testutil.FailErr(t, "read open doc", err)
			if !ok || afterDoc.Revision != beforeRev || afterDoc.Draft != string(origDst) {
				t.Fatalf("open doc changed: rev=%d (want %d) draft=%q", afterDoc.Revision, beforeRev, afterDoc.Draft)
			}
		})
	}
}

func TestRuntimeKeepsChmodCallableAndDeleteAsCommandOperation(t *testing.T) {
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: configlayout.FindModuleRoot(), Catalog: extpackstest.StockCatalog(t)})
	testutil.FailErr(t, "build native runtime", err)
	if definition, found := rt.Registry.Definition("restore_version"); !found || definition.Handler == nil {
		t.Fatal("restore_version domain tool is unavailable")
	}
	if _, found := rt.Registry.Definition("delete"); found {
		t.Fatal("command-only delete operation is callable")
	}
	if definition, found := rt.Registry.Operation("delete"); !found || definition.Handler != nil || definition.Contract.Owner != "filesystem" {
		t.Fatalf("delete operation=%+v found=%v", definition, found)
	}
}
