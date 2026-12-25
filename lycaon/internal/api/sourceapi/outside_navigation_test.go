//go:build darwin || linux

package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func resolveLinks(t testing.TB, workspace *Workspace, p *project.Project, branch sourcebranch.ID, sessionID string, refs []api.NavigationReference) []api.NavigationReference {
	t.Helper()
	resolved, err := workspace.ResolveNavigationPaths(t.Context(), p, branch, sessionID, refs)
	testutil.FailErr(t, "resolve message links", err)
	return resolved
}

func checkLinks(t testing.TB, workspace *Workspace, p *project.Project, branch sourcebranch.ID, sessionID string, refs []api.NavigationReference) []api.NavigationReference {
	t.Helper()
	checked, err := workspace.ResolveNavigationPathsForVisibility(t.Context(), p, branch, sessionID, refs)
	testutil.FailErr(t, "check message links", err)
	return checked
}

func TestOutsideNavigationFollowsTheRecordedFile(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat", "p1")
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside namespace", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}
	root := t.TempDir()
	old, moved := filepath.Join(root, "old.txt"), filepath.Join(root, "moved.txt")
	oldRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(old))
	movedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(moved))
	content := []byte("original")
	testutil.FailErr(t, "write fixture bytes", os.WriteFile(moved, content, 0o600))
	write := sourceledger.RecordInput{
		ProjectID: p.ID, SessionID: "chat",
		RecordLocation: sourceledger.RecordLocation{RootID: outside, Path: oldRel},
		Origin:         api.SourceChangeOriginAgent, Op: api.SourceChangeOpCreate, After: content,
	}
	testutil.FailErr(t, "record initial file", ledger.Record(ctx, write))
	head, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, oldRel)
	testutil.FailErr(t, "resolve initial file identity", err)
	rename := write
	rename.Path, rename.FromPath, rename.Op = movedRel, oldRel, api.SourceChangeOpRename
	testutil.FailErr(t, "record outside rename", ledger.Record(ctx, rename))
	testutil.FailErr(t, "reuse old address", os.WriteFile(old, []byte("replacement"), 0o600))
	testutil.FailErr(t, "record replacement at original address", ledger.Record(ctx, write))

	workspace := &Workspace{SourceLedger: ledger}
	ref := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: oldRel, FileID: head.FileID,
		EntryKind: api.NavigationEntryKindFile, Status: api.NavigationResolved,
	}
	resolved := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat", []api.NavigationReference{ref})[0]
	if resolved.Status != api.NavigationResolved || resolved.Path != movedRel || resolved.FileID != head.FileID {
		t.Fatalf("stable reference resolved to %+v", resolved)
	}
	testutil.FailErr(t, "remove the current file", os.Remove(moved))
	missing := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat", []api.NavigationReference{ref})[0]
	if missing.Status != api.NavigationMissing || missing.Deleted {
		t.Fatalf("missing file resolved to %+v", missing)
	}
	testutil.FailErr(t, "redirect its address to the replacement", os.Symlink(old, moved))
	redirected := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat", []api.NavigationReference{ref})[0]
	if redirected.Status != api.NavigationUnavailable || redirected.Deleted {
		t.Fatalf("redirected address resolved to %+v", redirected)
	}
	testutil.FailErr(t, "remove the redirected address", os.Remove(moved))
	testutil.FailErr(t, "restore the current file", os.WriteFile(moved, content, 0o600))

	_, err = database.ExecContext(ctx, `DELETE FROM source_chat_files WHERE file_id = ?`, head.FileID)
	testutil.FailErr(t, "remove chat reference", err)
	released := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat", []api.NavigationReference{ref})[0]
	if released.Status != api.NavigationUnavailable {
		t.Fatalf("unheld outside file resolved to %+v", released)
	}

	attached, err := project.NewSQLRegistry(database).AttachRoot(ctx, p.ID, project.AttachRootParams{Path: root})
	testutil.FailErr(t, "attach the containing folder", err)
	adopted := resolveLinks(t, workspace, attached.After, sourcebranch.Trunk, "chat", []api.NavigationReference{ref})[0]
	if adopted.Status != api.NavigationResolved || adopted.RootID != attached.Added.ID || adopted.Path != "moved.txt" || adopted.FileID != head.FileID {
		t.Fatalf("adopted reference resolved to %+v", adopted)
	}
	ref.FileID = "unknown"
	invalid := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat", []api.NavigationReference{ref})[0]
	if invalid.Status != api.NavigationUnavailable {
		t.Fatalf("unknown identity resolved to %+v", invalid)
	}
}

// A link whose record cannot be read keeps its state, and the links beside it
// are still answered.
func TestUnreadLinkIsNotUnavailable(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(root, "here.txt"), []byte("here"), 0o600))
	p := &project.Project{ID: "p1", Roots: []project.Root{{ID: "r", ProjectID: "p1", Path: root, IsPrimary: true}}}
	workspace := &Workspace{SourceLedger: sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})}
	recorded := api.NavigationReference{ID: "recorded", ProjectID: p.ID, RootID: "r", Path: "gone.txt", FileID: "file", Status: api.NavigationPending}
	exact := api.NavigationReference{ID: "exact", ProjectID: p.ID, RootID: "r", Path: "here.txt", Status: api.NavigationPending}
	testutil.FailErr(t, "make the records unreadable", database.Close())
	refs := []api.NavigationReference{recorded, exact}

	for name, resolve := range map[string]func(context.Context, *project.Project, sourcebranch.ID, string, []api.NavigationReference) ([]api.NavigationReference, error){
		"open": workspace.ResolveNavigationPaths, "check": workspace.ResolveNavigationPathsForVisibility,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := resolve(t.Context(), p, sourcebranch.Trunk, "chat", refs)
			if err == nil {
				t.Fatalf("an unread record reported no failure: %+v", got)
			}
			if got[0].Status != api.NavigationPending || got[1].Status != api.NavigationResolved {
				t.Fatalf("links = %+v, want the unread one pending and the other resolved", got)
			}
			ended, cancel := context.WithCancel(t.Context())
			cancel()
			if got, err := resolve(ended, p, sourcebranch.Trunk, "chat", refs); !errors.Is(err, context.Canceled) || got[1].Status != api.NavigationPending {
				t.Fatalf("ended request answered %+v, %v", got, err)
			}
		})
	}
}

// Reading a file for its history ends with the request, whatever its size.
func TestOutsideFileReadEndsWithItsRequest(t *testing.T) {
	for name, size := range map[string]int64{"retained": 1, "hashed": sourceblob.MaxRevisionContentBytes + 1} {
		t.Run(name, func(t *testing.T) {
			file, err := os.Create(filepath.Join(t.TempDir(), "file"))
			testutil.FailErr(t, "create file", err)
			defer func() { _ = file.Close() }()
			testutil.FailErr(t, "size file", file.Truncate(size))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := observeOutsideFile(ctx, file); !errors.Is(err, context.Canceled) {
				t.Fatalf("read after the request ended = %v, want canceled", err)
			}
		})
	}
}
