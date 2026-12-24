package sourcecontracts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"no file":               nil,
	"an empty file":         {},
	"text":                  []byte("one\ntwo\n"),
	"no final line end":     []byte("one\ntwo"),
	"mixed line ends":       []byte("one\r\ntwo\nthree\r\n"),
	"a byte order mark":     []byte("\xef\xbb\xbfone\r\n"),
	"UTF-16":                {0xff, 0xfe, 'o', 0, 'n', 0, 'e', 0, '\r', 0, '\n', 0},
	"bytes, not text":   {0x00, 0xff, 0x81, 0x7f, 0x00},
}

type comparedFile struct {
	srv    *hostapi.Server
	ledger *sourceledger.Store
	p      wire.Project
	repo   string
	abs    string
	before []byte
	after  []byte
}

const comparedPath = "src/note.txt"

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
			Kind: "commit", RootID: f.p.Roots[0].ID, Path: comparedPath,
		}}
	},
	"the staged state": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		f.put(t, f.before)
		gittest.Run(t, f.repo, "add", "-A")
		f.put(t, f.after)
		return wire.SourceComparisonSelector{Commit: &wire.CommitComparisonSource{
			Kind: "commit", RootID: f.p.Roots[0].ID, Path: comparedPath, Stage: wire.CommitComparisonStageUnstaged,
		}}
	},
	"a chat": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		return wire.SourceComparisonSelector{Scope: &wire.ScopeComparisonSource{
			Kind: "scope", FileID: f.record(t).FileID, Baseline: "session:chat-1",
		}}
	},
	"one step": func(t *testing.T, f comparedFile) wire.SourceComparisonSelector {
		return wire.SourceComparisonSelector{Effect: &wire.EffectComparisonSource{
			Kind: "effect", EffectID: f.record(t).Effects[0].ID,
		}}
	},
}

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
		RecordLocation: sourceledger.RecordLocation{RootID: f.p.Roots[0].ID, Path: comparedPath},
		ProjectID:      f.p.ID, Op: op, Origin: wire.SourceChangeOriginAgent, SessionID: "chat-1", Turn: 1,
		Before: f.before, After: f.after,
	}))
	walk, err := f.ledger.Walk.QueryWalk(t.Context(), f.p.ID,
		sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "chat-1"}, 10, 0, sourceledger.CommitLens{})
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

func newComparedFile(t *testing.T, before, after []byte) comparedFile {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ledger, _, withLedger := contractfixture.TestSourceLedger(t)
	srv := contractfixture.NewTestServer(t, contractfixture.WithTestGitManager, withLedger, contractfixture.WithPassiveSourceInventory)
	repo, nested := contractfixture.NestedRootRepo(t)
	return comparedFile{
		srv: srv, ledger: ledger, p: contractfixture.CreateProjectForTest(t, srv, nested),
		repo: repo, abs: filepath.Join(nested, comparedPath), before: before, after: after,
	}
}

// Restoring the start of a comparison and undoing it are exact for every form
// of content, whichever comparison names the change.
func TestRestoringAComparisonAndUndoingItKeepEveryByte(t *testing.T) {
	text := fileContents["text"]
	for start, selectComparison := range comparisonStarts {
		for name, content := range fileContents {
			for _, change := range []struct {
				name          string
				before, after []byte
			}{
				{"from " + name, content, []byte("something else\n")},
				{"to " + name, append([]byte("start "), text...), content},
			} {
				t.Run(start+"/"+change.name, func(t *testing.T) {
					f := newComparedFile(t, change.before, change.after)
					request := wire.SourceComparisonRestoreRequest{
						OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: comparedPath,
						Comparison: selectComparison(t, f), Base: tipOf(f.after),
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
}

// A file that changed after the person saw the comparison stays as it is.
func TestRestoringAComparisonLeavesAFileTheChangeDoesNotDescribe(t *testing.T) {
	for start, selectComparison := range comparisonStarts {
		for name, now := range fileContents {
			t.Run(start+"/"+name, func(t *testing.T) {
				f := newComparedFile(t, []byte("start\n"), []byte("seen\n"))
				comparison := selectComparison(t, f)
				f.put(t, now)
				code := postRestore(t, f.srv, "/v1/projects/"+f.p.ID+"/source/comparison/restore",
					wire.SourceComparisonRestoreRequest{
						OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: comparedPath,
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
	f := newComparedFile(t, []byte("start\n"), []byte("only copy\n"))
	comparison := comparisonStarts["the last commit"](t, f)
	f.ledger.SetContentWithheld(func(_ context.Context, _, _, rel string) bool { return rel == comparedPath })
	code := postRestore(t, f.srv, "/v1/projects/"+f.p.ID+"/source/comparison/restore",
		wire.SourceComparisonRestoreRequest{
			OperationID: uuid.NewString(), RootID: f.p.Roots[0].ID, Path: comparedPath,
			Comparison: comparison, Base: tipOf(f.after),
		}, nil)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("restore status = %d, want unavailable content", code)
	}
	f.holds(t, "after the refusal", f.after)
}
