package app

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const draftJobID = "job-draft"

type draftFixture struct {
	drafts            presenceDrafts
	projects          *project.SQLRegistry
	documents         *editordoc.Service
	rootID, primary   string
	branch, projectID string
}

// newDraftFixture holds one primary root with primary files, and a completed
// worker for draftJobID whose branch started from them. A nil branch file is
// one the worker deleted.
func newDraftFixture(t *testing.T, primary, branch map[string][]byte) draftFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "presence-drafts.db")
	f := draftFixture{projectID: testdbseed.DefaultProjectID, rootID: uuid.NewString(), primary: t.TempDir(), branch: t.TempDir()}
	testdbseed.InsertProjectRootWithID(t, sqlDB, f.projectID, f.rootID, f.primary)
	ledger := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
	f.projects = project.NewSQLRegistry(sqlDB)
	f.documents = editordoc.New(editordoctest.NewStore(sqlDB), ledger, ledger.History, f.projects, documentcore.New)
	t.Cleanup(func() { _ = f.documents.Close(context.Background()) })
	for path, content := range primary {
		writeFixtureFile(t, f.primary, path, string(content))
		writeFixtureFile(t, f.branch, path, string(content))
	}
	testbaseline.RecordBranch(t, f.rootID, f.primary, f.branch)
	baseline := testbaseline.Capture(t, f.rootID, f.primary)
	for path, content := range branch {
		if content == nil {
			testutil.FailErr(t, "delete "+path, os.Remove(filepath.Join(f.branch, filepath.FromSlash(path))))
			continue
		}
		writeFixtureFile(t, f.branch, path, string(content))
	}
	task := &wire.WorkerTask{ID: draftJobID, ProjectID: f.projectID, WorkspaceRootID: f.rootID, WorkspacePath: f.primary,
		WorkerFolders: testbaseline.BranchWithBaseline(t, f.branch, baseline), Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite}}
	f.drafts = presenceDrafts{
		readTask: func(_ context.Context, jobID string) (*wire.WorkerTask, bool, error) {
			if jobID != draftJobID {
				return nil, false, nil
			}
			return task, true, nil
		},
		projects: f.projects, documents: f.documents,
	}
	return f
}

func writeFixtureFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(abs), 0o750))
	testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(content), 0o600))
}

func (f draftFixture) ready(t *testing.T, jobID string) map[string]agentpresence.DraftFile {
	t.Helper()
	files, err := f.drafts.ReadyFiles(t.Context(), jobID)
	testutil.FailErr(t, "ready files", err)
	byPath := make(map[string]agentpresence.DraftFile, len(files))
	for _, file := range files {
		if file.RootID != f.rootID {
			t.Fatalf("draft file %q in root %q, want %q", file.Path, file.RootID, f.rootID)
		}
		byPath[file.Path] = file
	}
	if len(byPath) != len(files) {
		t.Fatalf("draft files repeat a path: %+v", files)
	}
	return byPath
}

func count(n int) *int { return &n }

func TestPresenceDraftsReportChangedLinesOfTextFiles(t *testing.T) {
	f := newDraftFixture(t, map[string][]byte{
		"edit.txt": []byte("a\nb\nc\n"), "crlf.txt": []byte("one\ntwo\n"), "gone.txt": []byte("bye\n"),
		"blob.bin": []byte("text\n"), "same.txt": []byte("unchanged\n"),
	}, map[string][]byte{
		"edit.txt": []byte("a\nB\nc\nd\n"), "crlf.txt": []byte("one\r\ntwo\r\nthree\r\n"), "gone.txt": nil,
		"blob.bin": {0xff, 0xfe, 0x00, 0x01}, "new.txt": []byte("fresh\n"),
	})

	zero := 0
	target := func(path string) agentpresence.Target { return agentpresence.Target{RootID: f.rootID, Path: path} }
	want := map[string]agentpresence.DraftFile{
		"edit.txt": {Target: target("edit.txt"), Insertions: count(2), Deletions: count(1), Spans: []agentpresence.Span{
			{StartLine: 2, EndLine: 2},
			{StartLine: 4, EndLine: 4, StartCharacter: &zero, EndCharacter: &zero},
		}},
		"crlf.txt": {Target: target("crlf.txt"), Insertions: count(1), Deletions: count(0), Spans: []agentpresence.Span{
			{StartLine: 3, EndLine: 3, StartCharacter: &zero, EndCharacter: &zero},
		}},
		"gone.txt": {Target: target("gone.txt")},
		"blob.bin": {Target: target("blob.bin")},
		"new.txt": {Target: target("new.txt"), Insertions: count(1), Deletions: count(0), Spans: []agentpresence.Span{
			{StartLine: 1, EndLine: 1, StartCharacter: &zero, EndCharacter: &zero},
		}},
	}
	if got := f.ready(t, draftJobID); !reflect.DeepEqual(got, want) {
		t.Fatalf("draft files = %s\nwant %s", describeDrafts(got), describeDrafts(want))
	}
}

func TestPresenceDraftsShowWholeFilesWhenEitherSideExceedsTheLimit(t *testing.T) {
	large := []byte(strings.Repeat("x", workspacebaseline.MaxContentBytes+1))
	f := newDraftFixture(t,
		map[string][]byte{"grow.txt": []byte("before"), "shrink.txt": large},
		map[string][]byte{"grow.txt": large, "shrink.txt": []byte("after")})
	want := map[string]agentpresence.DraftFile{
		"grow.txt":   {Target: agentpresence.Target{RootID: f.rootID, Path: "grow.txt"}},
		"shrink.txt": {Target: agentpresence.Target{RootID: f.rootID, Path: "shrink.txt"}},
	}
	if got := f.ready(t, draftJobID); !reflect.DeepEqual(got, want) {
		t.Fatalf("draft files = %s\nwant %s", describeDrafts(got), describeDrafts(want))
	}
}

// The primary side is the text the person sees, so an open document's
// unsaved text replaces the file on disk.
func TestPresenceDraftsCompareAgainstTheOpenDocument(t *testing.T) {
	f := newDraftFixture(t, map[string][]byte{"open.txt": []byte("one\ntwo\n")}, map[string][]byte{"open.txt": []byte("one\ntwo\nthree\n")})
	p, err := f.projects.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "load project", err)
	opened, err := f.documents.Open(t.Context(), p, "open.txt", f.rootID, "", "window", nil)
	testutil.FailErr(t, "open document", err)
	_, err = f.documents.ReplaceSnapshot(t.Context(), opened.ID, f.projectID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         "one\ntwo\nthree\n", EOL: "lf",
	})
	testutil.FailErr(t, "type in document", err)

	want := map[string]agentpresence.DraftFile{
		"open.txt": {Target: agentpresence.Target{RootID: f.rootID, Path: "open.txt"}, Insertions: count(0), Deletions: count(0)},
	}
	if got := f.ready(t, draftJobID); !reflect.DeepEqual(got, want) {
		t.Fatalf("draft files = %s\nwant %s", describeDrafts(got), describeDrafts(want))
	}
}

// A chat bound to a linked worktree lands its workers there, so its drafts are
// compared with the document open in that checkout, not the main one.
func TestPresenceDraftsUseTheChatsCheckout(t *testing.T) {
	f := newDraftFixture(t, map[string][]byte{"open.txt": []byte("one\ntwo\n")}, map[string][]byte{"open.txt": []byte("one\ntwo\nthree\n")})
	linked := t.TempDir()
	writeFixtureFile(t, linked, "open.txt", "one\ntwo\n")
	testutil.FailErr(t, "mark repository", os.MkdirAll(filepath.Join(f.primary, ".git"), 0o750))
	binding := project.Binding{ID: uuid.NewString(), Toplevel: f.primary, WorktreePath: linked}
	readTask := f.drafts.readTask
	f.drafts.readTask = func(ctx context.Context, jobID string) (*wire.WorkerTask, bool, error) {
		task, ok, err := readTask(ctx, jobID)
		if task != nil {
			task.ParentSessionID = "bound-chat"
		}
		return task, ok, err
	}
	f.drafts.binding = func(_ context.Context, sessionID string) (project.Binding, bool, error) {
		return binding, sessionID == "bound-chat", nil
	}
	p, err := f.projects.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "load project", err)
	opened, err := f.documents.Open(t.Context(), project.WithWorktree(p, binding), "open.txt", f.rootID, "", "window", nil)
	testutil.FailErr(t, "open document", err)
	_, err = f.documents.ReplaceSnapshot(t.Context(), opened.ID, f.projectID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         "one\ntwo\nthree\n", EOL: "lf",
	})
	testutil.FailErr(t, "type in document", err)

	if got := f.ready(t, draftJobID)["open.txt"]; got.Insertions == nil || *got.Insertions != 0 {
		t.Fatalf("draft = %s, want no change against the linked checkout's document", describeDrafts(map[string]agentpresence.DraftFile{"open.txt": got}))
	}
	for chat, want := range map[string]sourcebranch.ID{"bound-chat": sourcebranch.ForWorktree(binding.ID), "main-chat": sourcebranch.Trunk} {
		branch, err := f.drafts.RootBranch(t.Context(), agentpresence.ChatRef{ProjectID: f.projectID, SessionID: chat}, f.rootID)
		testutil.FailErr(t, "read checkout of "+chat, err)
		if branch != string(want) {
			t.Fatalf("%s drafts name checkout %q, want %q", chat, branch, want)
		}
	}
}

func TestPresenceDraftsIgnoreUnknownJobs(t *testing.T) {
	f := newDraftFixture(t, map[string][]byte{"edit.txt": []byte("a\n")}, map[string][]byte{"edit.txt": []byte("b\n")})
	files, err := f.drafts.ReadyFiles(t.Context(), "job-unknown")
	testutil.FailErr(t, "ready files for unknown job", err)
	if files != nil {
		t.Fatalf("unknown job drafted %+v", files)
	}
}

func TestPresenceDraftsReportUnreadableJob(t *testing.T) {
	store := testdbfixture.Open(t, "draft-tasks.db")
	tasks := worker.NewSQLServices(store, 1).Tasks
	drafts := presenceDrafts{readTask: tasks.ReadTask, projects: project.NewSQLRegistry(store)}
	files, err := drafts.ReadyFiles(t.Context(), draftJobID)
	testutil.FailErr(t, "read absent job", err)
	if files != nil {
		t.Fatalf("absent job drafted %+v", files)
	}
	testutil.FailErr(t, "disconnect task store", store.Close())
	if files, err := drafts.ReadyFiles(t.Context(), draftJobID); err == nil {
		t.Fatalf("unreadable job returned %+v without error", files)
	}
	drafts.readTask = nil
	if files, err := drafts.ReadyFiles(t.Context(), draftJobID); err == nil {
		t.Fatalf("missing task service returned %+v without error", files)
	}
}

func TestPresenceDraftsRequireProjectReader(t *testing.T) {
	f := newDraftFixture(t, nil, nil)
	f.drafts.projects = nil
	if files, err := f.drafts.ReadyFiles(t.Context(), draftJobID); err == nil {
		t.Fatalf("missing project service returned %+v without error", files)
	}
}

func describeDrafts(files map[string]agentpresence.DraftFile) string {
	var b strings.Builder
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file := files[path]
		fmt.Fprintf(&b, "%s:", path)
		if file.Insertions != nil && file.Deletions != nil {
			fmt.Fprintf(&b, " +%d -%d", *file.Insertions, *file.Deletions)
		}
		for _, span := range file.Spans {
			fmt.Fprintf(&b, " [%d-%d", span.StartLine, span.EndLine)
			if span.StartCharacter != nil && span.EndCharacter != nil {
				fmt.Fprintf(&b, " ch %d-%d", *span.StartCharacter, *span.EndCharacter)
			}
			b.WriteString("]")
		}
		b.WriteString("; ")
	}
	return b.String()
}
