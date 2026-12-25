package native

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type pinnedDiskFixture struct {
	dir       string
	tctx      tools.ToolContext
	revisions ExecutionRevisions
	write     *WriteTool
}

func newPinnedDiskFixture(t *testing.T, files map[string]string) pinnedDiskFixture {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	boundary := nativefixture.Boundary(t)
	return pinnedDiskFixture{dir: dir, tctx: nativefixture.Context(dir), revisions: ExecutionRevisions{Boundary: boundary}, write: &WriteTool{Boundary: boundary}}
}

func (f pinnedDiskFixture) disk(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, name))
	testutil.FailErr(t, "read "+name, err)
	return string(raw)
}

func requireRejectCode(t *testing.T, err error, code string) {
	t.Helper()
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code.String() != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestExecutionRevisionsCaptureDiskOutsideDocumentOwner(t *testing.T) {
	f := newPinnedDiskFixture(t, map[string]string{"a.txt": "one\r\ntwo\r\n"})
	if err := os.Mkdir(filepath.Join(f.dir, "dir"), 0o755); err != nil {
		testutil.FailErr(t, "create out-of-owner disk directory", err)
	}
	source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "a.txt")
	testutil.FailErr(t, "capture source", err)
	raw := textfile.SHA256([]byte("one\r\ntwo\r\n"))
	want := toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Mode: toolcontract.PublishedDiskRevision, Basis: toolcontract.CapturedRevision, RootID: "r1", Path: "a.txt",
		DiskSHA256: raw, Representation: toolcontract.UTF8SourceBytes, ContentSHA256: textfile.SHA256([]byte(source.Content)), ContentBytes: int64(len(source.Content))}
	if source.Revision != want || source.Path != "a.txt" {
		t.Fatalf("source = %+v", source)
	}
	declared, err := f.revisions.DeclareLaunchInput(t.Context(), f.tctx, "a.txt")
	testutil.FailErr(t, "declare launch input", err)
	if declared.Basis != toolcontract.DeclaredAtLaunch || declared.DiskSHA256 != raw || declared.ContentBytes != 10 || declared.Validate() != nil {
		t.Fatalf("declared = %+v", declared)
	}
	for _, path := range []string{"missing.txt", "dir"} {
		_, err := f.revisions.DeclareLaunchInput(t.Context(), f.tctx, path)
		requireRejectCode(t, err, "READ_PATH_NOT_FOUND")
	}
	_, err = f.revisions.CaptureSource(t.Context(), f.tctx, "missing.txt")
	if err == nil {
		t.Fatal("missing source captured")
	}
	testutil.FailErr(t, "unchanged pin verifies", f.revisions.Verify(t.Context(), f.tctx, source.Revision))
	stray := source.Revision
	stray.RootID = "detached-root"
	var conflict *ExecutionRevisionConflict
	if err := f.revisions.Verify(t.Context(), f.tctx, stray); !errors.As(err, &conflict) {
		t.Fatalf("detached root verified: %v", err)
	}
	testutil.FailErr(t, "external edit", os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("moved\n"), 0o644))
	err = f.revisions.Verify(t.Context(), f.tctx, source.Revision)
	if !errors.As(err, &conflict) || conflict.Current.DiskSHA256 != textfile.SHA256([]byte("moved\n")) || conflict.Current.Same(source.Revision) {
		t.Fatalf("moved pin: %v", err)
	}
	requireRejectCode(t, err, "COMMAND_REVISION_CONFLICT")
	if conflict.Error() == "" {
		t.Fatal("conflict has no diagnostic")
	}
}

func TestPinnedWriteRefusesMalformedAdmission(t *testing.T) {
	f := newPinnedDiskFixture(t, map[string]string{"a.txt": "base\n", "b.txt": "other\n"})
	destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "a.txt")
	testutil.FailErr(t, "capture destination", err)
	source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "b.txt")
	testutil.FailErr(t, "capture source", err)
	declared, err := f.revisions.DeclareLaunchInput(t.Context(), f.tctx, "b.txt")
	testutil.FailErr(t, "declare input", err)
	cases := map[string]WriteInput{
		"unknown admission":       {Path: "a.txt", Content: "x\n", Admission: WriteAdmission(9)},
		"missing destination":     {Path: "a.txt", Content: "x\n", Admission: WriteExecutionPinned},
		"source as destination":   {Path: "b.txt", Content: "x\n", Admission: WriteExecutionPinned, Destination: source.Revision},
		"other path":              {Path: "b.txt", Content: "x\n", Admission: WriteExecutionPinned, Destination: destination},
		"declared source":         {Path: "a.txt", Content: "x\n", Admission: WriteExecutionPinned, Destination: destination, Sources: []toolcontract.ExecutionRevision{declared}},
		"destination as a source": {Path: "a.txt", Content: "x\n", Admission: WriteExecutionPinned, Destination: destination, Sources: []toolcontract.ExecutionRevision{destination}},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := f.write.Apply(t.Context(), input, f.tctx)
			requireRejectCode(t, err, "COMMAND_NATIVE_FORM_UNSUPPORTED")
			if f.disk(t, "a.txt") != "base\n" || f.disk(t, "b.txt") != "other\n" {
				t.Fatal("refused admission published")
			}
		})
	}
	if _, err := f.write.Apply(t.Context(), WriteInput{Admission: WriteExecutionPinned}, f.tctx); err == nil {
		t.Fatal("pinned write without a path")
	}
}

func TestPinnedDiskWriteConflictsAfterReview(t *testing.T) {
	cases := map[string]struct {
		move string
		role toolcontract.ExecutionRevisionRole
	}{
		"destination":   {move: "a.txt", role: toolcontract.DestinationRevision},
		"pinned source": {move: "b.txt", role: toolcontract.SourceRevision},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPinnedDiskFixture(t, map[string]string{"a.txt": "base\n", "b.txt": "input\n"})
			source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "b.txt")
			testutil.FailErr(t, "capture source", err)
			destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "a.txt")
			testutil.FailErr(t, "capture destination", err)
			reviews := 0
			f.tctx.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
				reviews++
				return os.WriteFile(filepath.Join(f.dir, tc.move), []byte("concurrent\n"), 0o644)
			}
			_, err = f.write.Apply(t.Context(), WriteInput{Path: "a.txt", Content: "INPUT\n", Admission: WriteExecutionPinned, Destination: destination, Sources: []toolcontract.ExecutionRevision{source.Revision}}, f.tctx)
			var conflict *ExecutionRevisionConflict
			if !errors.As(err, &conflict) || conflict.Pinned.Role != tc.role || reviews != 1 {
				t.Fatalf("reviews=%d err=%v", reviews, err)
			}
			requireRejectCode(t, err, "COMMAND_REVISION_CONFLICT")
			if f.disk(t, "a.txt") == "INPUT\n" {
				t.Fatal("stale transform published")
			}
		})
	}
}

func TestPinnedDiskAppendExtendsCapturedDestination(t *testing.T) {
	f := newPinnedDiskFixture(t, map[string]string{"log.txt": "one\n"})
	destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "log.txt")
	testutil.FailErr(t, "capture destination", err)
	result, err := f.write.Apply(t.Context(), WriteInput{Path: "log.txt", Content: "two\n", Append: true, Admission: WriteExecutionPinned, Destination: destination}, f.tctx)
	testutil.FailErr(t, "append", err)
	if f.disk(t, "log.txt") != "one\ntwo\n" || !result.Saved || result.PublishedSHA256 != textfile.SHA256([]byte("one\ntwo\n")) {
		t.Fatalf("result=%+v disk=%q", result, f.disk(t, "log.txt"))
	}
	absent, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "new.txt")
	testutil.FailErr(t, "capture absent", err)
	_, err = f.write.Apply(t.Context(), WriteInput{Path: "new.txt", Content: "x\n", Append: true, Admission: WriteExecutionPinned, Destination: absent}, f.tctx)
	requireRejectCode(t, err, "READ_PATH_NOT_FOUND")
}

func TestPinnedDiskWriteAppliesOnWorkerBranch(t *testing.T) {
	f := newPinnedDiskFixture(t, map[string]string{"main.go": "package main\n\nvar x = 1\n"})
	f.tctx.Identity.WorkerJobID = "job-1"
	f.tctx.Source.WorkerBranchRoot = f.dir
	f.tctx.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}

	source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "main.go")
	testutil.FailErr(t, "capture worker branch source", err)
	if source.Revision.RootID != "worker-branch" {
		t.Fatalf("source root = %q, want worker-branch", source.Revision.RootID)
	}
	destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "main.go")
	testutil.FailErr(t, "capture worker branch destination", err)
	if destination.RootID != "worker-branch" {
		t.Fatalf("destination root = %q, want worker-branch", destination.RootID)
	}
	result, err := f.write.Apply(t.Context(), WriteInput{
		Path:        "main.go",
		Content:     "package main\n\nvar x = 2\n",
		Admission:   WriteExecutionPinned,
		Destination: destination,
		Sources:     []toolcontract.ExecutionRevision{source.Revision},
	}, f.tctx)
	testutil.FailErr(t, "apply pinned write on worker branch", err)
	if !result.Saved || f.disk(t, "main.go") != "package main\n\nvar x = 2\n" {
		t.Fatalf("result=%+v disk=%q", result, f.disk(t, "main.go"))
	}
}

// An approval ends only when its file was read and differs. Whatever else
// stops a proposed change leaves it open, with a reason of its own.
func TestProposalEndsOnlyWhenItsFileWasReadAndDiffers(t *testing.T) {
	conflict := func(data map[string]any) error {
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: data}
	}
	oversized := &toolrejection.ToolReject{Code: policycode.EditFileTooLarge}
	locked := filepath.Join(t.TempDir(), "locked.go")
	testutil.FailErr(t, "write a read-only file", os.WriteFile(locked, nil, 0o400))
	refused := &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid}
	for name, tc := range map[string]struct {
		cause error
		// destination and publication are what the read and the publishing
		// step answer. A source reason stands for its SourceError.
		destination, publication any
	}{
		"nothing failed":             {cause: nil},
		"revision differs":           {&ExecutionRevisionConflict{Path: "a.go"}, workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"revision could not be read": {&ExecutionRevisionConflict{Path: "a.go", Cause: io.ErrUnexpectedEOF}, workspace.ErrUnreadable, workspace.ErrUnreadable},
		"file is gone":               {&ExecutionRevisionConflict{Path: "a.go", Cause: fs.ErrNotExist}, workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"file may not be read":       {&ExecutionRevisionConflict{Path: "a.go", Cause: fs.ErrPermission}, workspace.ErrUnreadable, workspace.ErrUnreadable},
		"text base differs":          {conflict(map[string]any{"text_base_changed": true}), workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"text base was not read":     {conflict(nil), workspace.ErrUnreadable, workspace.ErrUnreadable},
		"document moved":             {tools.ErrEditorDocumentMoved, workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"file is read-only":          {rejectReadOnlyDestination(projectpaths.Resolved{Abs: locked}), relation.ReasonDestinationReadOnly, relation.ReasonDestinationReadOnly},
		"file is too large":          {oversized, relation.ReasonDestinationTooLarge, relation.ReasonDestinationTooLarge},
		"chat may not write there":   {refused, nil, relation.ReasonDestinationScope},
		"disk failure":               {io.ErrUnexpectedEOF, workspace.ErrUnreadable, workspace.ErrUnreadable},
		"answer with a meaning":      {workspace.ErrBusy, workspace.ErrBusy, workspace.ErrBusy},
	} {
		check := func(step string, got error, want any) {
			t.Helper()
			var source *workspace.SourceError
			switch want := want.(type) {
			case relation.ReviewReason:
				if !errors.As(got, &source) || source.Reason != want {
					t.Errorf("%s, %s: %v, want %s", name, step, got, want)
				}
			case error:
				if !errors.Is(got, want) || errors.As(got, &source) {
					t.Errorf("%s, %s: %v, want %v", name, step, got, want)
				}
			}
		}
		if tc.cause == nil {
			if destinationFailure(nil) != nil || publicationFailure(nil) != nil {
				t.Errorf("%s: a failure was reported", name)
			}
			continue
		}
		check("read", destinationFailure(tc.cause), tc.destination)
		check("publication", publicationFailure(tc.cause), tc.publication)
	}
}

// A decision about a path is a refusal; a failure to reach one is a failed read.
func TestPathDecisionIsNotAFailedRead(t *testing.T) {
	for _, decision := range []error{
		&toolrejection.ToolReject{Code: policycode.CommandOperandInvalid},
		&projectpaths.PathError{Code: policycode.CommandOperandInvalid, Operand: "a.go", Cause: errors.New("outside")},
	} {
		var source *workspace.SourceError
		if err := refusedOr(decision, relation.ReasonDestinationUnavailable); !errors.As(err, &source) || source.Reason != relation.ReasonDestinationUnavailable {
			t.Errorf("decision %v = %v", decision, err)
		}
	}
	if err := refusedOr(io.ErrUnexpectedEOF, relation.ReasonDestinationUnavailable); shell.Kind(err) != shell.Unreadable {
		t.Errorf("failed read = %v", err)
	}
	if err := refusedOr(context.Canceled, relation.ReasonDestinationUnavailable); !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation = %v", err)
	}
}

// A path that names no file of the database's folder is refused before
// anything is read.
func TestProposalReadsOnlyFilesOfItsFolder(t *testing.T) {
	for _, path := range []string{"", ".", "../a.go", "/a.go", `dir\a.go`, "a.go"} {
		_, err := ExecutionRevisions{}.DatabaseBases(t.Context(), tools.ToolContext{}, workspace.Entry{}, relation.Preview{Hunks: []relation.Hunk{{Path: path}}})
		var source *workspace.SourceError
		if !errors.As(err, &source) || source.Reason != relation.ReasonDestinationUnavailable {
			t.Errorf("%q: %v", path, err)
		}
	}
}
