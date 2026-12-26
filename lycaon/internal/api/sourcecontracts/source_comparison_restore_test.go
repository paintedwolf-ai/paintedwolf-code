package sourcecontracts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/textfile"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// fileContents holds the forms of content a file can have; nil is no file.
var fileContents = map[string][]byte{
	"no file":           nil,
	"an empty file":     {},
	"text":              []byte("one\ntwo\n"),
	"no final line end": []byte("one\ntwo"),
	"mixed line ends":   []byte("one\r\ntwo\nthree\r\n"),
	"a byte order mark": []byte("\xef\xbb\xbfone\r\n"),
	"UTF-16":            {0xff, 0xfe, 'o', 0, 'n', 0, 'e', 0, '\r', 0, '\n', 0},
	"bytes, not text":   {0x00, 0xff, 0x81, 0x7f, 0x00},
}

type comparedFile struct {
	srv    *hostapi.Server
	ledger *sourceledger.Store
	p      wire.Project
	repo   string
	path   string
	abs    string
	before []byte
	after  []byte
}

func (f comparedFile) put(t *testing.T, content []byte) {
	t.Helper()
	if content == nil {
		if err := os.Remove(f.abs); !errors.Is(err, fs.ErrNotExist) {
			testutil.FailErr(t, "remove file", err)
		}
		return
	}
	testutil.FailErr(t, "write file", os.WriteFile(f.abs, content, 0o600))
}

func (f comparedFile) holds(t *testing.T, step string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(f.abs)
	if errors.Is(err, fs.ErrNotExist) {
		got, err = nil, nil
	}
	testutil.FailErr(t, step, err)
	if (got == nil) != (want == nil) || !bytes.Equal(got, want) {
		t.Fatalf("%s: the file holds %q, want %q", step, got, want)
	}
}

// comparisonStarts sets up the same change as each comparison that can name it.
var comparisonStarts = map[string]func(*testing.T, comparedFile) wire.SourceComparisonSelector{
	"the last commit": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		f.put(t, f.before)
		gittest.Run(t, f.repo, "add", "-A")
		gittest.Run(t, f.repo, "commit", "--allow-empty", "-m", "start")
		f.put(t, f.after)
		return wire.SourceComparisonSelector{Commit: &wire.CommitComparisonSource{
			Kind: "commit", RootID: f.p.Roots[0].ID, Path: f.path,
		}}
	},
	"the staged state": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		f.put(t, f.before)
		gittest.Run(t, f.repo, "add", "-A")
		f.put(t, f.after)
		return wire.SourceComparisonSelector{Commit: &wire.CommitComparisonSource{
			Kind: "commit", RootID: f.p.Roots[0].ID, Path: f.path, Stage: wire.CommitComparisonStageUnstaged,
		}}
	},
	"a chat": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		return wire.SourceComparisonSelector{Scope: &wire.ScopeComparisonSource{
			Kind: "scope", FileID: f.record(t).FileID, Baseline: "session:" + f.chat(),
		}}
	},
	"one step": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		return wire.SourceComparisonSelector{Effect: &wire.EffectComparisonSource{
			Kind: "effect", EffectID: f.record(t).Effects[0].ID,
		}}
	},
}

// chat keeps the changes of one case apart from those of the others.
func (f comparedFile) chat() string { return "chat-" + filepath.Base(f.path) }

func (f comparedFile) record(t *testing.T) sourceledger.WalkFile {
	t.Helper()
	f.put(t, f.after)
	op := wire.SourceChangeOpWrite
	if f.before == nil {
		op = wire.SourceChangeOpCreate
	} else if f.after == nil {
		op = wire.SourceChangeOpDelete
	}
	testutil.FailErr(t, "record the change", f.ledger.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: f.p.Roots[0].ID, Path: f.path},
		ProjectID:      f.p.ID, Op: op, Origin: wire.SourceChangeOriginAgent, SessionID: f.chat(), Turn: 1,
		Before: f.before, After: f.after,
	}))
	walk, err := f.ledger.Walk.QueryWalk(t.Context(), f.p.ID,
		sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: f.chat()}, 10, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "read the change", err)
	if len(walk.Files) != 1 || len(walk.Files[0].Effects) != 1 {
		t.Fatalf("recorded change = %+v", walk.Files)
	}
	return walk.Files[0]
}

func postRestore(t *testing.T, srv *hostapi.Server, target string, request, response any) int {
	t.Helper()
	body, err := json.Marshal(request)
	testutil.FailErr(t, "encode restore", err)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodPost, target, bytes.NewReader(body)))
	if w.Code == http.StatusOK {
		testutil.FailErr(t, "decode restore", json.Unmarshal(w.Body.Bytes(), response))
	} else {
		t.Logf("restore status=%d body=%s", w.Code, w.Body.String())
	}
	return w.Code
}

func tipOf(content []byte) wire.SourceTip {
	if content == nil {
		return wire.SourceTip{State: wire.SourceTipStateAbsent}
	}
	return wire.SourceTip{State: wire.SourceTipStateContent, Sha256: textfile.SHA256(content)}
}

// comparedProject serves the cases of one kind of comparison, each with a file of its own.
type comparedProject struct {
	srv    *hostapi.Server
	ledger *sourceledger.Store
	p      wire.Project
	repo   string
	root   string
	files  int
}

func newComparedProject(t *testing.T) *comparedProject {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ledger, _, withLedger := contractfixture.TestSourceLedger(t)
	srv := contractfixture.NewTestServer(t, contractfixture.WithTestGitManager, withLedger, contractfixture.WithPassiveSourceInventory)
	repo, nested := contractfixture.NestedRootRepo(t)
	return &comparedProject{srv: srv, ledger: ledger, p: contractfixture.CreateProjectForTest(t, srv, nested), repo: repo, root: nested}
}

// offersRestore reads whether the list of changes since the last commit has
// this file as one whose content can be restored.
func (f comparedFile) offersRestore(t *testing.T) bool {
	t.Helper()
	for _, file := range contractfixture.ReadCommitReview(t, f.srv, f.p.ID, "", "100").Files {
		if file.Path == f.path && file.Commit != nil {
			return wire.SourceContentAvailability(file.Commit.Availability).IsRestorable()
		}
	}
	t.Fatalf("%s is not among the changes since the last commit", f.path)
	return false
}

func (c *comparedProject) file(before, after []byte) comparedFile {
	c.files++
	path := fmt.Sprintf("src/note-%d.txt", c.files)
	return comparedFile{
		srv: c.srv, ledger: c.ledger, p: c.p, repo: c.repo,
		path: path, abs: filepath.Join(c.root, path), before: before, after: after,
	}
}

// Restoring the start of a comparison and undoing it are exact for every form
// of content, whichever comparison names the change.
func TestRestoringAComparisonAndUndoingItKeepEveryByte(t *testing.T) {
	type change struct {
		name          string
		before, after []byte
	}
	changes := []change{{"from one binary file to another", fileContents["bytes, not text"], []byte{0x00, 0xfe, 0x80, 0x00}}}
	for name, content := range fileContents {
		changes = append(changes, change{"from " + name, content, []byte("something else\n")},
			change{"to " + name, []byte("start one\ntwo\n"), content})
	}
	for start, selectComparison := range comparisonStarts {
		project := newComparedProject(t)
		for _, change := range changes {
			t.Run(start+"/"+change.name, func(t *testing.T) {
				f := project.file(change.before, change.after)
				request := wire.SourceComparisonRestoreRequest{
					OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: f.path,
					Comparison: selectComparison(t, f), Base: tipOf(f.after),
				}
				if commit := request.Comparison.Commit; commit != nil && commit.Stage == "" && !f.offersRestore(t) {
					t.Error("the list of changes does not offer to restore the file")
				}
				target := "/v1/projects/" + f.p.ID + "/source/comparison/restore"
				var restored wire.SourceComparisonRestoreResponse
				if code := postRestore(t, f.srv, target, request, &restored); code != http.StatusOK {
					t.Fatalf("restore status = %d", code)
				}
				f.holds(t, "after the restore", f.before)

				var undone wire.SourceVersionRestoreResponse
				code := postRestore(t, f.srv, "/v1/projects/"+f.p.ID+"/source/versions/"+restored.PreviousVersionID+"/restore",
					wire.SourceVersionRestoreRequest{
						OperationID: uuid.NewString(), FileID: restored.FileID, RootID: restored.RootID,
						Path: restored.Path, Base: wire.SourceTip{State: restored.State, Sha256: restored.Sha256},
					}, &undone)
				if code != http.StatusOK {
					t.Fatalf("undo status = %d", code)
				}
				f.holds(t, "after the undo", f.after)
			})
		}
	}
}

// A file that changed after the person saw the comparison stays as it is.
func TestRestoringAComparisonLeavesAFileTheChangeDoesNotDescribe(t *testing.T) {
	for start, selectComparison := range comparisonStarts {
		project := newComparedProject(t)
		for name, now := range fileContents {
			t.Run(start+"/"+name, func(t *testing.T) {
				f := project.file([]byte("start\n"), []byte("seen\n"))
				comparison := selectComparison(t, f)
				f.put(t, now)
				code := postRestore(t, f.srv, "/v1/projects/"+f.p.ID+"/source/comparison/restore",
					wire.SourceComparisonRestoreRequest{
						OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: f.path,
						Comparison: comparison, Base: tipOf(f.after),
					}, nil)
				if code != http.StatusConflict {
					t.Fatalf("restore status = %d, want a conflict", code)
				}
				f.holds(t, "after the refusal", now)
			})
		}
	}
}

// Content that history does not keep could not be brought back by an undo.
func TestRestoringAComparisonRefusesToReplaceContentHistoryDoesNotKeep(t *testing.T) {
	f := newComparedProject(t).file([]byte("start\n"), []byte("only copy\n"))
	comparison := comparisonStarts["the last commit"](t, f)
	f.ledger.SetContentWithheld(func(_ context.Context, _, _, rel string) bool { return rel == f.path })
	code := postRestore(t, f.srv, "/v1/projects/"+f.p.ID+"/source/comparison/restore",
		wire.SourceComparisonRestoreRequest{
			OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: f.path,
			Comparison: comparison, Base: tipOf(f.after),
		}, nil)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("restore status = %d, want unavailable content", code)
	}
	f.holds(t, "after the refusal", f.after)
}

// A request that does not name one change to one file is the caller's mistake,
// and the file stays as it is.
func TestRestoringAComparisonRefusesARequestThatNamesNoSingleChange(t *testing.T) {
	f := newComparedProject(t).file([]byte("start\n"), []byte("now\n"))
	comparison := comparisonStarts["the last commit"](t, f)
	requests := map[string]func(*wire.SourceComparisonRestoreRequest){
		"without an operation":   func(r *wire.SourceComparisonRestoreRequest) { r.OperationID = "again" },
		"without a folder":       func(r *wire.SourceComparisonRestoreRequest) { r.RootID = " " },
		"without a path":         func(r *wire.SourceComparisonRestoreRequest) { r.Path = " " },
		"for another checkout":   func(r *wire.SourceComparisonRestoreRequest) { r.Comparison.Commit.WorktreeID = uuid.NewString() },
		"for an unknown change":  func(r *wire.SourceComparisonRestoreRequest) { r.Comparison = effectComparison(uuid.NewString()) },
		"for a file not changed": func(r *wire.SourceComparisonRestoreRequest) { r.Comparison.Commit.Path = "src/never-there.txt" },
	}
	for name, spoil := range requests {
		t.Run(name, func(t *testing.T) {
			commit := *comparison.Commit
			request := wire.SourceComparisonRestoreRequest{
				OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: f.path,
				Comparison: wire.SourceComparisonSelector{Commit: &commit}, Base: tipOf(f.after),
			}
			spoil(&request)
			code := postRestore(t, f.srv, "/v1/projects/"+f.p.ID+"/source/comparison/restore", request, nil)
			if code < http.StatusBadRequest || code >= http.StatusInternalServerError {
				t.Errorf("restore status = %d, want a refusal", code)
			}
			f.holds(t, "after the refusal", f.after)
		})
	}
}

func effectComparison(id string) wire.SourceComparisonSelector {
	return wire.SourceComparisonSelector{Effect: &wire.EffectComparisonSource{Kind: "effect", EffectID: id}}
}
