package database

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

// Exercise the publication boundary directly: the reviewer saw both bases,
// but the second target may no longer match once the first is published.
func exerciseDatabaseJournal(t *testing.T, tc tools.ToolContext, owner native.ExecutionRevisions, entry workspace.Entry, dir string, revoke func(bool)) {
	t.Helper()
	for _, mode := range []string{"both", "second-edited", "revoked", "cancelled", "history-changed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := sandbox.WithSessionID(t.Context(), tc.Identity.SessionID)
			before := "package src\nvar Original = 1\n"
			after := strings.Replace(before, "Original", "Replacement", 1)
			changed := "package src\nvar Unrelated = 1\n"
			var preview relation.Preview
			for _, base := range []string{"first", "second"} {
				name := base + "_" + strings.ReplaceAll(mode, "-", "_") + ".go"
				path := filepath.Join(dir, name)
				testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(before), 0600))
				offset := strings.Index(before, "Original")
				preview.Hunks = append(preview.Hunks, relation.Hunk{Path: name, Start: offset, End: offset + len("Original"), Original: "Original", Replacement: "Replacement", Digest: textfile.SHA256([]byte(before))})
			}
			tc.Identity.ToolCallID = uuid.NewString()
			tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
				for _, c := range changes {
					if c.Preview.Before != before || c.Preview.After != after {
						return workspace.ErrStale
					}
				}
				return nil
			}
			bases, err := owner.DatabaseBases(ctx, tc, entry, preview)
			testutil.FailErr(t, "versions", err)
			changes, done, err := owner.DatabaseChanges(ctx, tc, entry, preview, bases)
			testutil.FailErr(t, "preview", err)
			defer done()
			if len(changes) != 2 || tc.ReviewFileChanges(ctx, changes...) != nil {
				t.Fatal("missing grouped diff")
			}
			op := relation.Intent{OperationID: tc.Identity.ToolCallID, RootID: entry.Key}
			var ids []string
			publishCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if mode == "revoked" {
				defer revoke(false)
			}
			var held, released bool
			enter := func(root string, paths []string) (func(), error) {
				if root != dir || len(paths) != len(preview.Hunks) || paths[0] != preview.Hunks[0].Path || paths[1] != preview.Hunks[1].Path {
					t.Fatal("wrong checkpoint targets")
				}
				if mode == "history-changed" {
					return nil, workspace.ErrStale
				}
				held = true
				return func() { held = false; released = true }, nil
			}
			results, err := owner.PublishDatabaseChanges(tc, entry, enter)(publishCtx, op, preview, bases, func(prepared []string) error {
				if !held {
					t.Fatal("prepared outside session gate")
				}
				ids = append(ids, prepared...)
				switch mode {
				case "cancelled":
					cancel()
				case "revoked":
					revoke(true)
				case "second-edited":
					return os.WriteFile(changes[1].Path, []byte(changed), 0600)
				}
				return nil
			})
			ends := []workspace.FileResult{workspace.FileNotSaved, workspace.FileNotSaved}
			switch mode {
			case "both":
				ends = []workspace.FileResult{workspace.FileSaved, workspace.FileSaved}
			case "second-edited":
				ends[0] = workspace.FileSaved
			case "history-changed":
				ends = nil
			}
			if mode == "history-changed" {
				if len(ids) != 0 || released {
					t.Fatal("rewound history prepared for publication")
				}
			} else if len(ids) != 2 || ids[0] == ids[1] || !released || held {
				t.Fatal("incomplete session gate")
			}
			if !slices.Equal(results, ends) || (err == nil) != (mode == "both") {
				t.Fatalf("publication ended with %v, want %v; ids=%v error=%v", results, ends, ids, err)
			}
			for i := range changes {
				data, err := os.ReadFile(changes[i].Path)
				testutil.FailErr(t, "actual source", err)
				expected, saved := before, i < len(ends) && ends[i] == workspace.FileSaved
				if saved {
					expected = after
				} else if i == 1 && mode == "second-edited" {
					expected = changed
				}
				if string(data) != expected {
					t.Fatalf("diverged target %d: %q", i, data)
				}
				if len(ids) == 0 {
					continue
				}
				applied, settled := native.ObserveReviewedPublication(tc, entry)(ctx, ids[i])
				if !settled || applied != saved {
					t.Fatalf("journal mismatch at %d applied=%v settled=%v", i, applied, settled)
				}
			}
		})
	}
}

// sourceAnswers holds a change to a source file, or to the chat's folder,
// after which the file cannot be changed as it is.
var sourceAnswers = map[relation.ReviewReason]func(string, *tools.ToolContext) error{
	relation.ReasonDestinationReadOnly: func(path string, _ *tools.ToolContext) error { return os.Chmod(path, 0o400) },
	relation.ReasonDestinationTooLarge: func(path string, _ *tools.ToolContext) error {
		return os.Truncate(path, readcaps.MaxMutationBytes+1)
	},
	relation.ReasonDestinationUnavailable: func(_ string, tc *tools.ToolContext) error {
		tc.Source.Roots = nil
		return nil
	},
}

// Each state of a source file has its own answer, and only a file that was
// read and differs is a changed source.
func checkSourceAnswers(t *testing.T, tc tools.ToolContext, owner native.ExecutionRevisions, entry workspace.Entry, dir string) {
	t.Helper()
	ctx := sandbox.WithSessionID(t.Context(), tc.Identity.SessionID)
	const text = "package src\nvar Original = 1\n"
	path := filepath.Join(dir, "answers.go")
	type sourceState struct {
		change func(string, *tools.ToolContext) error
		want   func(error) bool
	}
	states := map[string]sourceState{
		"unchanged": {func(string, *tools.ToolContext) error { return nil }, func(err error) bool { return err == nil }},
		"edited": {func(path string, _ *tools.ToolContext) error {
			return os.WriteFile(path, []byte(text+"// edited\n"), 0o600)
		}, func(err error) bool { return errors.Is(err, workspace.ErrSourceChanged) }},
		"removed":    {func(path string, _ *tools.ToolContext) error { return os.Remove(path) }, func(err error) bool { return errors.Is(err, workspace.ErrSourceChanged) }},
		"unreadable": {func(path string, _ *tools.ToolContext) error { return os.Chmod(path, 0o200) }, func(err error) bool { return errors.Is(err, workspace.ErrUnreadable) }},
	}
	for reason, change := range sourceAnswers {
		states[string(reason)] = sourceState{change, func(err error) bool {
			var got *workspace.SourceError
			return errors.As(err, &got) && got.Reason == reason
		}}
	}
	for name, state := range states {
		tc := tc
		testutil.FailErr(t, "seed source", os.WriteFile(path, []byte(text), 0o600))
		offset := strings.Index(text, "Original")
		preview := relation.Preview{Hunks: []relation.Hunk{{Path: "answers.go", Start: offset, End: offset + len("Original"), Original: "Original", Replacement: "Replacement", Digest: textfile.SHA256([]byte(text))}}}
		bases, err := owner.DatabaseBases(ctx, tc, entry, preview)
		testutil.FailErr(t, "bases", err)
		testutil.FailErr(t, name, state.change(path, &tc))
		_, err = owner.DatabaseBases(ctx, tc, entry, preview)
		if !state.want(err) {
			t.Errorf("%s source, prepared: %v", name, err)
		}
		_, done, err := owner.DatabaseChanges(ctx, tc, entry, preview, bases)
		if !state.want(err) {
			t.Errorf("%s source, inspected: %v", name, err)
		}
		if done != nil {
			done()
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			testutil.FailErr(t, "remove source", err)
		}
	}
}

// unreadableDrafts cannot tell whether a file has a draft.
type unreadableDrafts struct {
	*workspaceDrafts
	failed bool
}

func (d *unreadableDrafts) OpenDocument(ctx context.Context, project string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	if d.failed {
		return tools.EditorDocumentText{}, false, errors.New("drafts cannot be read")
	}
	return d.workspaceDrafts.OpenDocument(ctx, project, branch, rootID, path)
}

// A destination the host fails to read refuses nothing. The saved request waits,
// and the next command that can read it makes it ready for review.
func TestUnreadDestinationRefusesNoChange(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(f.Dir, "source.go"), []byte("package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"), 0o600))
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	dir := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "storage", os.MkdirAll(dir, 0o700))
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "bind", err)
	drafts := &unreadableDrafts{workspaceDrafts: newWorkspaceDrafts(), failed: true}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
		tc.Source.EditorDocuments = drafts
	}
	const (
		rename = `sqlite3 "$db/root.db" "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'Changed',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Callee'"`
		states = `sqlite3 "$db/root.db" "SELECT count(*) FILTER (WHERE state='refused'),count(*) FILTER (WHERE state='ready') FROM catalog.edit_plans"`
	)
	callComposedProgram(t, f, rename)
	if got := callComposedProgram(t, f, states); got.Status != 0 || got.Stdout != "0|0\n" {
		t.Fatalf("while drafts cannot be read: %+v refusal=%+v", got, got.Refusal)
	}
	drafts.failed = false
	if got := callComposedProgram(t, f, states); got.Status != 0 || got.Stdout != "0|1\n" {
		t.Fatalf("once drafts can be read: %+v refusal=%+v", got, got.Refusal)
	}
}

// A saved request whose text no longer matches its identity cannot be carried
// out. The run that removes it says so once, and its own statements succeed.
func TestDamagedRequestIsToldOnce(t *testing.T) {
	w := newReviewWorld(t, map[string]string{"source.go": reviewedSource})
	if got := w.run(t, "CREATE TABLE kept(i)"); got.Status != 0 {
		t.Fatalf("seed %+v refusal=%+v", got, got.Refusal)
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(w.ledger), w.entry.Key+".sqlite"))
	testutil.FailErr(t, "open database", err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO howl_outbox VALUES('request','{}')")
	testutil.FailErr(t, "damage a request", errors.Join(err, db.Close()))
	told := func() string {
		t.Helper()
		got := w.run(t, "SELECT count(*) FROM kept")
		if got.Status != 0 || got.Stdout != "0\n" {
			t.Fatalf("own statement %+v refusal=%+v", got, got.Refusal)
		}
		return got.Stderr
	}
	want, err := guidance.RenderGuidance(t.Context(), "enrich/sqlite3-damaged-requests", map[string]any{"damaged_requests": int64(1)})
	testutil.FailErr(t, "render", err)
	if first, second := told(), told(); want == "" || strings.TrimSpace(first) != strings.TrimSpace(want) || second != "" {
		t.Fatalf("told %q, then %q; want %q once", first, second, want)
	}
}
