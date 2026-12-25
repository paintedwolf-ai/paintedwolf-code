//go:build darwin || linux

package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutsideLocationAdmissionFilesFoldersAndBoundaries(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat-a", "p1")
	testdbseed.InsertSession(t, database, "chat-b", "p1")
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}
	workspace := &Workspace{SourceLedger: ledger}

	base := t.TempDir()
	locDir := filepath.Join(base, "scratch")
	siblingDir := filepath.Join(base, "scratch-2")
	subDir := filepath.Join(locDir, "prometheus")
	testutil.FailErr(t, "mkdir subDir", os.MkdirAll(subDir, 0o700))
	testutil.FailErr(t, "mkdir siblingDir", os.MkdirAll(siblingDir, 0o700))

	// Seed chat-a location via a recorded file.
	seedPath := filepath.Join(locDir, "seed.yml")
	testutil.FailErr(t, "write seed", os.WriteFile(seedPath, []byte("seed"), 0o600))
	seedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(seedPath))
	testutil.FailErr(t, "record seed", ledger.Record(ctx, sourceledger.RecordInput{
		ProjectID:      p.ID,
		SessionID:      "chat-a",
		RecordLocation: sourceledger.RecordLocation{RootID: outside, Path: seedRel},
		Origin:         api.SourceChangeOriginAgent,
		Op:             api.SourceChangeOpCreate,
		After:          []byte("seed"),
	}))

	// Unrecorded file created outside any tool effect under the visible location.
	unrecordedPath := filepath.Join(locDir, "docker-compose.yml")
	testutil.FailErr(t, "write unrecorded", os.WriteFile(unrecordedPath, []byte("services:{}"), 0o600))
	unrecordedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(unrecordedPath))

	// Subfolder and location root itself.
	subRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(subDir))
	locRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(locDir))

	// Sibling prefix collision file.
	siblingFile := filepath.Join(siblingDir, "collide.yml")
	testutil.FailErr(t, "write sibling", os.WriteFile(siblingFile, []byte("nope"), 0o600))
	siblingRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(siblingFile))

	// Missing file under visible location.
	missingRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(filepath.Join(locDir, "absent.yml")))

	// Arbitrary host path outside every visible location.
	etcRel, _ := projectroot.OutsideRel("/etc/hosts")

	resolve := func(sess, rel string) api.NavigationReference {
		ref := api.NavigationReference{ProjectID: p.ID, RootID: outside, Path: rel, Status: api.NavigationPending}
		return resolveLinks(t, workspace, p, sourcebranch.Trunk, sess, []api.NavigationReference{ref})[0]
	}

	gotFile := resolve("chat-a", unrecordedRel)
	if gotFile.Status != api.NavigationResolved || gotFile.EntryKind != api.NavigationEntryKindFile || gotFile.FileID == "" {
		t.Fatalf("unrecorded file under visible location = %+v", gotFile)
	}
	gotSub := resolve("chat-a", subRel)
	if gotSub.Status != api.NavigationResolved || gotSub.EntryKind != api.NavigationEntryKindFolder || gotSub.FileID != "" {
		t.Fatalf("subfolder under visible location = %+v", gotSub)
	}
	gotRoot := resolve("chat-a", locRel)
	if gotRoot.Status != api.NavigationResolved || gotRoot.EntryKind != api.NavigationEntryKindFolder || gotRoot.FileID != "" {
		t.Fatalf("location root folder = %+v", gotRoot)
	}
	if gotMissing := resolve("chat-a", missingRel); gotMissing.Status != api.NavigationMissing {
		t.Fatalf("missing file under visible location = %+v", gotMissing)
	}
	if gotSibling := resolve("chat-a", siblingRel); gotSibling.Status != api.NavigationUnavailable {
		t.Fatalf("sibling prefix collision must be unavailable: %+v", gotSibling)
	}
	if gotEtc := resolve("chat-a", etcRel); gotEtc.Status != api.NavigationUnavailable {
		t.Fatalf("arbitrary host path must be unavailable: %+v", gotEtc)
	}
	if gotOtherChat := resolve("chat-b", unrecordedRel); gotOtherChat.Status != api.NavigationUnavailable {
		t.Fatalf("another chat must not open chat-a location: %+v", gotOtherChat)
	}
}

func TestOutsideLocationRevocationReplacementSymlinkAndEditorBypass(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat-a", "p1")
	testdbseed.InsertSession(t, database, "chat-b", "p1")
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}
	workspace := &Workspace{SourceLedger: ledger}

	base := t.TempDir()
	locDir := filepath.Join(base, "work")
	outsideSecretDir := filepath.Join(base, "secret")
	testutil.FailErr(t, "mkdir locDir", os.MkdirAll(locDir, 0o700))
	testutil.FailErr(t, "mkdir secret", os.MkdirAll(outsideSecretDir, 0o700))
	secretFile := filepath.Join(outsideSecretDir, "secret.txt")
	testutil.FailErr(t, "write secret", os.WriteFile(secretFile, []byte("secret"), 0o600))

	recordedPath := filepath.Join(locDir, "recorded.txt")
	unrecordedPath := filepath.Join(locDir, "unrecorded.txt")
	testutil.FailErr(t, "write recorded", os.WriteFile(recordedPath, []byte("rec"), 0o600))
	testutil.FailErr(t, "write unrecorded", os.WriteFile(unrecordedPath, []byte("unrec"), 0o600))
	recordedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(recordedPath))
	unrecordedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(unrecordedPath))

	testutil.FailErr(t, "record file", ledger.Record(ctx, sourceledger.RecordInput{
		ProjectID:      p.ID,
		SessionID:      "chat-a",
		RecordLocation: sourceledger.RecordLocation{RootID: outside, Path: recordedRel},
		Origin:         api.SourceChangeOriginAgent,
		Op:             api.SourceChangeOpCreate,
		After:          []byte("rec"),
	}))
	head, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, recordedRel)
	testutil.FailErr(t, "resolve head", err)
	loc, found, err := ledger.ChatLocationCovering(ctx, "chat-a", recordedRel)
	testutil.FailErr(t, "find location", err)
	if !found {
		t.Fatal("expected covering location")
	}

	// Cached references (simulating already-resolved refs clicked after state changes).
	boundRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: recordedRel, FileID: head.FileID,
		EntryKind: api.NavigationEntryKindFile, Status: api.NavigationResolved,
	}
	pathOnlyRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: unrecordedRel,
		EntryKind: api.NavigationEntryKindFile, Status: api.NavigationResolved,
	}

	// Baseline: both resolve for chat-a, both unavailable for chat-b.
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationResolved {
			t.Fatalf("baseline chat-a ref %+v -> %+v", ref, got)
		}
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-b", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("cross-chat ref %+v -> %+v", ref, got)
		}
	}

	// Hide location -> both become unavailable, even if editor_documents has a parent binding!
	_, err = database.ExecContext(ctx, `INSERT INTO editor_documents (branch_id, id, project_id, file_id, root_id, path, draft, base_content, base_sha256, encoding, size_bytes, eol, base_eol, created_at, updated_at, opened_at, outside_parent_binding) VALUES ('trunk', 'doc-1', ?, ?, ?, ?, '', '', '', 'utf-8', 0, 'lf', 'lf', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', ?)`,
		p.ID, head.FileID, outside, recordedRel, loc.Anchor+"\x00"+loc.AnchorIdentity)
	testutil.FailErr(t, "seed editor parent binding", err)
	testutil.FailErr(t, "hide location", ledger.HideChatLocation(ctx, p.ID, loc.ID, true))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("hidden location must block ref %+v, got %+v", ref, got)
		}
	}

	// Show location again -> both work again.
	testutil.FailErr(t, "show location", ledger.HideChatLocation(ctx, p.ID, loc.ID, false))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationResolved {
			t.Fatalf("restored location must allow ref %+v, got %+v", ref, got)
		}
	}

	// Retarget a leaf symlink outside the admitted tree -> both unavailable.
	testutil.FailErr(t, "remove recorded", os.Remove(recordedPath))
	testutil.FailErr(t, "remove unrecorded", os.Remove(unrecordedPath))
	testutil.FailErr(t, "symlink recorded", os.Symlink(secretFile, recordedPath))
	testutil.FailErr(t, "symlink unrecorded", os.Symlink(secretFile, unrecordedPath))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("retargeted symlink must be unavailable for %+v, got %+v", ref, got)
		}
	}
	testutil.FailErr(t, "restore recorded", os.Remove(recordedPath))
	testutil.FailErr(t, "restore unrecorded", os.Remove(unrecordedPath))
	testutil.FailErr(t, "write recorded back", os.WriteFile(recordedPath, []byte("rec"), 0o600))
	testutil.FailErr(t, "write unrecorded back", os.WriteFile(unrecordedPath, []byte("unrec"), 0o600))

	// Replace the location directory with a new directory of different identity -> both unavailable.
	backupDir := filepath.Join(base, "work-original")
	testutil.FailErr(t, "move original dir aside", os.Rename(locDir, backupDir))
	testutil.FailErr(t, "create replacement dir", os.MkdirAll(locDir, 0o700))
	testutil.FailErr(t, "write replacement recorded", os.WriteFile(recordedPath, []byte("evil"), 0o600))
	testutil.FailErr(t, "write replacement unrecorded", os.WriteFile(unrecordedPath, []byte("evil"), 0o600))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("replaced location identity must be unavailable for %+v, got %+v", ref, got)
		}
	}

	// Restore the original directory (valid identity) -> access returns.
	testutil.FailErr(t, "remove replacement dir", os.RemoveAll(locDir))
	testutil.FailErr(t, "restore original dir", os.Rename(backupDir, locDir))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationResolved {
			t.Fatalf("restored valid identity must allow %+v, got %+v", ref, got)
		}
	}

	// Remove the location row completely -> both unavailable.
	_, err = database.ExecContext(ctx, `DELETE FROM source_chat_locations WHERE id = ?`, loc.ID)
	testutil.FailErr(t, "delete chat location", err)
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("removed location must be unavailable for %+v, got %+v", ref, got)
		}
	}
}

func TestOutsideLocationExactFileAnchorAndProtectedPath(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat-a", "p1")
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}
	workspace := &Workspace{SourceLedger: ledger}

	// Exact-file anchor inserted directly (mirrors an exact-file location in source_chat_locations).
	dir := filepath.Join(t.TempDir(), "single")
	testutil.FailErr(t, "mkdir single", os.MkdirAll(dir, 0o700))
	exactFile := filepath.Join(dir, "only.txt")
	siblingFile := filepath.Join(dir, "other.txt")
	testutil.FailErr(t, "write exact", os.WriteFile(exactFile, []byte("only"), 0o600))
	testutil.FailErr(t, "write sibling", os.WriteFile(siblingFile, []byte("other"), 0o600))
	exactRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(exactFile))
	siblingRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(siblingFile))
	dirRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(dir))
	dirID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(dir))
	testutil.FailErr(t, "dir identity", err)

	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('exact-loc', 'chat-a', ?, ?, 'file', 0, '2026-01-01T00:00:00Z')`,
		exactRel, dirID)
	testutil.FailErr(t, "insert exact file location", err)

	resolve := func(rel string) api.NavigationReference {
		ref := api.NavigationReference{ProjectID: p.ID, RootID: outside, Path: rel, Status: api.NavigationPending}
		return resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]
	}
	if got := resolve(exactRel); got.Status != api.NavigationResolved || got.EntryKind != api.NavigationEntryKindFile {
		t.Fatalf("exact-file anchor must admit exact file: %+v", got)
	}
	if got := resolve(siblingRel); got.Status != api.NavigationUnavailable {
		t.Fatalf("exact-file anchor must reject sibling: %+v", got)
	}
	if got := resolve(dirRel); got.Status != api.NavigationUnavailable {
		t.Fatalf("exact-file anchor must reject containing directory: %+v", got)
	}
}

func TestOutsideLocationRenameAndProtectedControlPlanePaths(t *testing.T) {
	ctx := t.Context()
	stateRoot := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, "p1")
	testdbseed.InsertProjectRoot(t, database, "p1", t.TempDir())
	sessions := store.NewSQL(database)
	ownerCtx := testdbseed.OwnerCaller(t, ctx, database)
	chat, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chat", err)
	scratchName, found, err := sessions.Sessions.NameFor(ownerCtx, chat.ID)
	testutil.FailErr(t, "find scratch name", err)
	if !found || scratchName == "" {
		t.Fatal("expected session scratch name")
	}
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}

	scratchDir := enginepaths.SessionScratchUnder(stateRoot, scratchName)
	tmpDir := enginepaths.ProgramTempUnder(scratchDir)
	testutil.FailErr(t, "mkdir scratch tmp", os.MkdirAll(tmpDir, 0o700))

	folders := scratch.New(stateRoot)
	folders.BindNames(sessions.Sessions)
	workspace := &Workspace{SourceLedger: ledger, ScratchFolders: folders, SessionQueries: sessions.Sessions}

	// Seed scratch location with a recorded file, then rename it.
	oldPath := filepath.Join(scratchDir, "old.yml")
	newPath := filepath.Join(scratchDir, "moved.yml")
	tmpFile := filepath.Join(tmpDir, "ephemeral.txt")
	testutil.FailErr(t, "write old", os.WriteFile(oldPath, []byte("v1"), 0o600))
	testutil.FailErr(t, "write tmp", os.WriteFile(tmpFile, []byte("tmp"), 0o600))
	oldRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(oldPath))
	newRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(newPath))
	tmpRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(tmpFile))

	write := sourceledger.RecordInput{
		ProjectID:      p.ID,
		SessionID:      chat.ID,
		RecordLocation: sourceledger.RecordLocation{RootID: outside, Path: oldRel},
		Origin:         api.SourceChangeOriginAgent,
		Op:             api.SourceChangeOpCreate,
		After:          []byte("v1"),
	}
	testutil.FailErr(t, "record old", ledger.Record(ctx, write))
	head, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, oldRel)
	testutil.FailErr(t, "resolve head", err)

	// Rename on disk and in ledger.
	testutil.FailErr(t, "rename on disk", os.Rename(oldPath, newPath))
	rename := write
	rename.Path, rename.FromPath, rename.Op = newRel, oldRel, api.SourceChangeOpRename
	testutil.FailErr(t, "record rename", ledger.Record(ctx, rename))

	// File-ID-bound ref follows the rename; location-only ref to old path reports missing.
	boundRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: oldRel, FileID: head.FileID,
		EntryKind: api.NavigationEntryKindFile, Status: api.NavigationResolved,
	}
	pathOnlyRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: oldRel,
		EntryKind: api.NavigationEntryKindFile, Status: api.NavigationResolved,
	}
	gotBound := resolveLinks(t, workspace, p, sourcebranch.Trunk, chat.ID, []api.NavigationReference{boundRef})[0]
	if gotBound.Status != api.NavigationResolved || gotBound.Path != newRel || gotBound.FileID != head.FileID {
		t.Fatalf("bound ref did not follow rename: %+v", gotBound)
	}
	gotPathOnly := resolveLinks(t, workspace, p, sourcebranch.Trunk, chat.ID, []api.NavigationReference{pathOnlyRef})[0]
	if gotPathOnly.Status != api.NavigationMissing {
		t.Fatalf("location-only ref to old path must report missing: %+v", gotPathOnly)
	}

	// Program temp file under own scratch must be unavailable.
	tmpRef := api.NavigationReference{ProjectID: p.ID, RootID: outside, Path: tmpRel, Status: api.NavigationPending}
	if gotTmp := resolveLinks(t, workspace, p, sourcebranch.Trunk, chat.ID, []api.NavigationReference{tmpRef})[0]; gotTmp.Status != api.NavigationUnavailable {
		t.Fatalf("program temp path must be unavailable: %+v", gotTmp)
	}

	// Engine control-plane file outside own scratch must be unavailable even if somehow covered.
	controlFile := filepath.Join(stateRoot, "state.db")
	testutil.FailErr(t, "write state.db", os.WriteFile(controlFile, []byte("db"), 0o600))
	controlRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(controlFile))
	stateRel, _ := projectroot.OutsideRel(stateRoot)
	stateID, err := projectroot.OutsideDirectoryIdentity(stateRoot)
	testutil.FailErr(t, "state identity", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('state-loc', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chat.ID, stateRel, stateID)
	testutil.FailErr(t, "insert state folder location", err)
	controlRef := api.NavigationReference{ProjectID: p.ID, RootID: outside, Path: controlRel, LocationID: "state-loc", Status: api.NavigationPending}
	if gotControl := resolveLinks(t, workspace, p, sourcebranch.Trunk, chat.ID, []api.NavigationReference{controlRef})[0]; gotControl.Status != api.NavigationUnavailable {
		t.Fatalf("control-plane path must be unavailable: %+v", gotControl)
	}

	// Protected key-material file under a folder location must be unavailable.
	prevKeys := confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{"~/.ssh/"}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(prevKeys) })
	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(sshDir, 0o700))
	keyPath := filepath.Join(sshDir, "id_rsa")
	testutil.FailErr(t, "write key", os.WriteFile(keyPath, []byte("secret"), 0o600))
	keyRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(keyPath))
	homeRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(home))
	homeID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(home))
	testutil.FailErr(t, "home identity", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('home-loc', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chat.ID, homeRel, homeID)
	testutil.FailErr(t, "insert home folder location", err)
	keyRef := api.NavigationReference{ProjectID: p.ID, RootID: outside, Path: keyRel, Status: api.NavigationPending}
	if gotKey := resolveLinks(t, workspace, p, sourcebranch.Trunk, chat.ID, []api.NavigationReference{keyRef})[0]; gotKey.Status != api.NavigationUnavailable {
		t.Fatalf("protected key-material path under folder location must be unavailable: %+v", gotKey)
	}
}

func TestOutsideLocationStableIdentityHideShowReplaceAndOverlap(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat-a", "p1")
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}
	workspace := &Workspace{SourceLedger: ledger}

	base := t.TempDir()
	parentDir := filepath.Join(base, "work")
	childDir := filepath.Join(parentDir, "sub")
	testutil.FailErr(t, "mkdir child", os.MkdirAll(childDir, 0o700))

	recordedPath := filepath.Join(parentDir, "recorded.txt")
	unrecordedPath := filepath.Join(parentDir, "unrecorded.txt")
	nestedPath := filepath.Join(childDir, "nested.txt")
	exactPath := filepath.Join(childDir, "exact.txt")
	for _, f := range []string{recordedPath, unrecordedPath, nestedPath, exactPath} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("ok"), 0o600))
	}
	recordedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(recordedPath))
	unrecordedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(unrecordedPath))
	nestedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(nestedPath))
	exactRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(exactPath))
	parentRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(parentDir))
	childRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(childDir))
	parentID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(parentDir))
	testutil.FailErr(t, "parent identity", err)
	childID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(childDir))
	testutil.FailErr(t, "child identity", err)

	testutil.FailErr(t, "record file", ledger.Record(ctx, sourceledger.RecordInput{
		ProjectID:      p.ID,
		SessionID:      "chat-a",
		RecordLocation: sourceledger.RecordLocation{RootID: outside, Path: recordedRel},
		Origin:         api.SourceChangeOriginAgent,
		Op:             api.SourceChangeOpCreate,
		After:          []byte("ok"),
	}))
	head, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, recordedRel)
	testutil.FailErr(t, "resolve head", err)
	locA, found, err := ledger.ChatLocationCovering(ctx, "chat-a", recordedRel)
	testutil.FailErr(t, "find locA", err)
	if !found {
		t.Fatal("expected locA")
	}

	// Register overlapping child folder and exact-file locations in chat-a.
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-child', 'chat-a', ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		childRel, childID)
	testutil.FailErr(t, "insert loc-child", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-exact', 'chat-a', ?, ?, 'file', 0, '2026-01-01T00:00:00Z')`,
		exactRel, childID)
	testutil.FailErr(t, "insert loc-exact", err)

	anchors, err := ledger.VisibleChatLocationAnchors(ctx, "chat-a")
	testutil.FailErr(t, "visible anchors", err)
	visible := make([]navigationref.VisibleLocation, 0, len(anchors))
	for _, a := range anchors {
		visible = append(visible, navigationref.VisibleLocation{
			LocationID: a.ID,
			Anchor:     a.Anchor,
			ExactFile:  a.Kind == sourceledger.ChatLocationFile,
		})
	}
	srcCtx := &api.SourceContext{
		Locations: []api.NavigationTarget{{
			ProjectID: p.ID, RootID: outside, Path: recordedRel, FileID: head.FileID, EntryKind: api.NavigationEntryKindFile,
		}},
	}
	prose := "Inspect `/" + recordedRel + "`, `/" + unrecordedRel + "`, `/" + nestedRel + "`, and `/" + exactRel + "`."
	refs := navigationref.BuildProjectPathReferences(p, prose, srcCtx, "", navigationref.BuildOptions{VisibleLocations: visible})
	if len(refs) != 4 {
		t.Fatalf("refs = %+v", refs)
	}
	if refs[0].LocationID != locA.ID || refs[1].LocationID != locA.ID || refs[2].LocationID != "loc-child" || refs[3].LocationID != "loc-exact" {
		t.Fatalf("minted location_ids = [%s, %s, %s, %s], want [%s, %s, loc-child, loc-exact]",
			refs[0].LocationID, refs[1].LocationID, refs[2].LocationID, refs[3].LocationID, locA.ID, locA.ID)
	}

	// Simulate persistence & reload via sourceref metadata encoding.
	encoded, err := sourceref.EncodeMetadata(refs, srcCtx)
	testutil.FailErr(t, "encode metadata", err)
	reloaded, err := sourceref.DecodeMetadata(encoded)
	testutil.FailErr(t, "decode metadata", err)
	boundRef, pathOnlyRef, childRef, exactRef := reloaded.Refs[0], reloaded.Refs[1], reloaded.Refs[2], reloaded.Refs[3]

	// (a) Hide locA -> unavailable; Show locA -> resolved.
	testutil.FailErr(t, "hide locA", ledger.HideChatLocation(ctx, p.ID, locA.ID, true))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("hidden locA must refuse %+v, got %+v", ref, got)
		}
	}
	testutil.FailErr(t, "show locA", ledger.HideChatLocation(ctx, p.ID, locA.ID, false))
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationResolved {
			t.Fatalf("shown locA must allow %+v, got %+v", ref, got)
		}
	}

	// (c) Overlapping anchors: hiding loc-child refuses childRef even while parent locA is visible;
	// hiding loc-exact refuses exactRef even while loc-child and locA are visible.
	testutil.FailErr(t, "hide loc-child", ledger.HideChatLocation(ctx, p.ID, "loc-child", true))
	if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{childRef})[0]; got.Status != api.NavigationUnavailable {
		t.Fatalf("hidden loc-child must refuse childRef even with visible parent: %+v", got)
	}
	if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{exactRef})[0]; got.Status != api.NavigationResolved {
		t.Fatalf("visible loc-exact must still allow exactRef: %+v", got)
	}
	testutil.FailErr(t, "hide loc-exact", ledger.HideChatLocation(ctx, p.ID, "loc-exact", true))
	if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{exactRef})[0]; got.Status != api.NavigationUnavailable {
		t.Fatalf("hidden loc-exact must refuse exactRef even with visible parent: %+v", got)
	}

	// (b) Remove locA and register brand-new loc-B at the EXACT same path and same directory inode ->
	// BOTH boundRef and pathOnlyRef MUST be unavailable after reload!
	_, err = database.ExecContext(ctx, `DELETE FROM source_chat_locations WHERE id = ?`, locA.ID)
	testutil.FailErr(t, "delete locA", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-B', 'chat-a', ?, ?, 'folder', 0, '2026-01-01T00:00:01Z')`,
		parentRel, parentID)
	testutil.FailErr(t, "insert replacement loc-B at same path and inode", err)
	for _, ref := range []api.NavigationReference{boundRef, pathOnlyRef} {
		if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, "chat-a", []api.NavigationReference{ref})[0]; got.Status != api.NavigationUnavailable {
			t.Fatalf("replacing locA with loc-B at same path must refuse %+v, got %+v", ref, got)
		}
	}
}

func TestOutsideWorkerSessionAreasAndVisibleLocationContextFree(t *testing.T) {
	ctx := t.Context()
	stateRoot := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, "p1")
	testdbseed.InsertProjectRoot(t, database, "p1", t.TempDir())
	sessions := store.NewSQL(database)
	ownerCtx := testdbseed.OwnerCaller(t, ctx, database)

	chatA, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chatA", err)
	chatB, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chatB", err)
	workerSess, err := sessions.Sessions.CreateChild(ownerCtx, chatA, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker session", err)
	workerID := workerSess.ID
	workerName, found, err := sessions.Sessions.NameFor(ownerCtx, workerID)
	testutil.FailErr(t, "read worker scratch name", err)
	if !found || workerName == "" {
		t.Fatal("expected worker scratch name")
	}

	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}

	workerScratchDir := enginepaths.SessionScratchUnder(stateRoot, workerName)
	promDir := filepath.Join(workerScratchDir, "prometheus")
	subDir := filepath.Join(workerScratchDir, "sub")
	testutil.FailErr(t, "mkdir prometheus", os.MkdirAll(promDir, 0o700))
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o700))
	filePath := filepath.Join(subDir, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("hello worker"), 0o600))

	workerScratchRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(workerScratchDir))
	promRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(promDir))
	fileRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(filePath))
	workerScratchID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(workerScratchDir))
	testutil.FailErr(t, "worker scratch identity", err)

	// Register worker's visible scratch location under root chatA (no recorded tool effect).
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-worker-scratch', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chatA.ID, workerScratchRel, workerScratchID)
	testutil.FailErr(t, "insert worker scratch location", err)

	folders := scratch.New(stateRoot)
	folders.BindNames(sessions.Sessions)
	workspace := &Workspace{SourceLedger: ledger, ScratchFolders: folders, SessionQueries: sessions.Sessions}

	workerAreas, err := folders.SessionAreasFor(ctx, workerID)
	testutil.FailErr(t, "worker session areas", err)
	anchors, err := ledger.VisibleChatLocationAnchors(ctx, workerID)
	testutil.FailErr(t, "worker visible anchors", err)
	visible := make([]navigationref.VisibleLocation, 0, len(anchors))
	for _, a := range anchors {
		visible = append(visible, navigationref.VisibleLocation{
			LocationID: a.ID,
			Anchor:     a.Anchor,
			ExactFile:  a.Kind == sourceledger.ChatLocationFile,
			HideDirs:   []string{enginepaths.ProgramTempDirName},
		})
	}

	// Context-free reply naming $scratch/prometheus, @scratch/prometheus, and $scratch/sub/file.txt.
	prose := "Inspect `$scratch/prometheus`, `@scratch/prometheus`, and `$scratch/sub/file.txt`."
	refs := navigationref.BuildProjectPathReferences(p, prose, nil, "", navigationref.BuildOptions{
		SessionAreas:     workerAreas,
		VisibleLocations: visible,
	})
	if len(refs) != 3 {
		t.Fatalf("expected 3 refs, got %+v", refs)
	}
	wantPaths := []string{promRel, promRel, fileRel}
	for i, wantPath := range wantPaths {
		if refs[i].RootID != outside || refs[i].Path != wantPath || refs[i].Status != api.NavigationPending || refs[i].LocationID != "loc-worker-scratch" || refs[i].FileID != "" {
			t.Fatalf("ref[%d] = %+v, want outside path %q pending with loc-worker-scratch", i, refs[i], wantPath)
		}
	}

	// Resolve from both worker session and root chatA.
	for _, sessID := range []string{workerID, chatA.ID} {
		resolved := resolveLinks(t, workspace, p, sourcebranch.Trunk, sessID, refs)
		if resolved[0].Status != api.NavigationResolved || resolved[0].EntryKind != api.NavigationEntryKindFolder || resolved[0].FileID != "" {
			t.Fatalf("sess=%s $scratch/prometheus = %+v", sessID, resolved[0])
		}
		if resolved[1].Status != api.NavigationResolved || resolved[1].EntryKind != api.NavigationEntryKindFolder || resolved[1].FileID != "" {
			t.Fatalf("sess=%s @scratch/prometheus = %+v", sessID, resolved[1])
		}
		if resolved[2].Status != api.NavigationResolved || resolved[2].EntryKind != api.NavigationEntryKindFile || resolved[2].FileID == "" {
			t.Fatalf("sess=%s $scratch/sub/file.txt = %+v", sessID, resolved[2])
		}
	}

	// Another chat (chatB) must never be able to resolve or open the worker's scratch refs.
	leaked := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatB.ID, refs)
	for i, got := range leaked {
		if got.Status != api.NavigationUnavailable {
			t.Fatalf("chatB leaked ref[%d] = %+v", i, got)
		}
	}
}

func TestOutsideWorkerVsParentSameNameScratchCollisionResolvesAndOpensDistinctBytes(t *testing.T) {
	ctx := t.Context()
	stateRoot := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, "p1")
	testdbseed.InsertProjectRoot(t, database, "p1", t.TempDir())
	sessions := store.NewSQL(database)
	ownerCtx := testdbseed.OwnerCaller(t, ctx, database)

	chatA, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chatA", err)
	parentName, found, err := sessions.Sessions.NameFor(ownerCtx, chatA.ID)
	testutil.FailErr(t, "read parent scratch name", err)
	if !found || parentName == "" {
		t.Fatal("expected parent scratch name")
	}
	workerSess, err := sessions.Sessions.CreateChild(ownerCtx, chatA, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker session", err)
	workerID := workerSess.ID
	workerName, found, err := sessions.Sessions.NameFor(ownerCtx, workerID)
	testutil.FailErr(t, "read worker scratch name", err)
	if !found || workerName == "" {
		t.Fatal("expected worker scratch name")
	}

	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}

	parentScratchDir := enginepaths.SessionScratchUnder(stateRoot, parentName)
	workerScratchDir := enginepaths.SessionScratchUnder(stateRoot, workerName)
	testutil.FailErr(t, "mkdir parent scratch", os.MkdirAll(parentScratchDir, 0o700))
	testutil.FailErr(t, "mkdir worker scratch", os.MkdirAll(workerScratchDir, 0o700))
	parentFile := filepath.Join(parentScratchDir, "x.txt")
	workerFile := filepath.Join(workerScratchDir, "x.txt")
	testutil.FailErr(t, "write parent x.txt", os.WriteFile(parentFile, []byte("parent-bytes"), 0o600))
	testutil.FailErr(t, "write worker x.txt", os.WriteFile(workerFile, []byte("worker-bytes"), 0o600))

	parentScratchRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(parentScratchDir))
	workerScratchRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(workerScratchDir))
	parentFileRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(parentFile))
	workerFileRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(workerFile))
	parentScratchID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(parentScratchDir))
	testutil.FailErr(t, "parent scratch identity", err)
	workerScratchID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(workerScratchDir))
	testutil.FailErr(t, "worker scratch identity", err)

	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-parent-scratch', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chatA.ID, parentScratchRel, parentScratchID)
	testutil.FailErr(t, "insert parent scratch location", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-worker-scratch', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chatA.ID, workerScratchRel, workerScratchID)
	testutil.FailErr(t, "insert worker scratch location", err)

	folders := scratch.New(stateRoot)
	folders.BindNames(sessions.Sessions)
	workspace := &Workspace{SourceLedger: ledger, ScratchFolders: folders, SessionQueries: sessions.Sessions}

	parentAreas, err := folders.SessionAreasFor(ctx, chatA.ID)
	testutil.FailErr(t, "parent areas", err)
	workerAreas, err := folders.SessionAreasFor(ctx, workerID)
	testutil.FailErr(t, "worker areas", err)
	anchors, err := ledger.VisibleChatLocationAnchors(ctx, chatA.ID)
	testutil.FailErr(t, "visible anchors", err)
	visible := make([]navigationref.VisibleLocation, 0, len(anchors))
	for _, a := range anchors {
		visible = append(visible, navigationref.VisibleLocation{
			LocationID: a.ID,
			Anchor:     a.Anchor,
			ExactFile:  a.Kind == sourceledger.ChatLocationFile,
			HideDirs:   []string{enginepaths.ProgramTempDirName},
		})
	}

	parentRefs := navigationref.BuildProjectPathReferences(p, "Parent wrote `$scratch/x.txt`.", nil, "", navigationref.BuildOptions{
		SessionAreas: parentAreas, VisibleLocations: visible,
	})
	workerRefs := navigationref.BuildProjectPathReferences(p, "Worker wrote `$scratch/x.txt`.", nil, "", navigationref.BuildOptions{
		SessionAreas: workerAreas, VisibleLocations: visible,
	})
	if len(parentRefs) != 1 || parentRefs[0].Path != parentFileRel || parentRefs[0].LocationID != "loc-parent-scratch" {
		t.Fatalf("parentRefs = %+v", parentRefs)
	}
	if len(workerRefs) != 1 || workerRefs[0].Path != workerFileRel || workerRefs[0].LocationID != "loc-worker-scratch" {
		t.Fatalf("workerRefs = %+v", workerRefs)
	}

	resolved := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{parentRefs[0], workerRefs[0]})
	if resolved[0].Status != api.NavigationResolved || resolved[1].Status != api.NavigationResolved {
		t.Fatalf("resolved = %+v", resolved)
	}
	if resolved[0].FileID == "" || resolved[1].FileID == "" || resolved[0].FileID == resolved[1].FileID {
		t.Fatalf("expected distinct FileIDs, got %+v", resolved)
	}

	// Verify admitted open via OpenCanonicalOutsideEntry returns each session's distinct bytes.
	readAdmitted := func(ref api.NavigationReference) string {
		t.Helper()
		loc, ok, err := workspace.admitOutsideNavigationLocation(ctx, p, chatA.ID, ref.Path, ref.LocationID)
		testutil.FailErr(t, "admit location", err)
		if !ok {
			t.Fatalf("expected admitted location for %+v", ref)
		}
		entry, err := projectsource.OpenCanonicalOutsideEntry(ref.Path, projectroot.OutsideBinding{
			Directory: loc.Directory(), Identity: loc.AnchorIdentity,
		}, true)
		testutil.FailErr(t, "open canonical outside entry", err)
		defer func() { _ = entry.File.Close() }()
		raw, err := os.ReadFile(entry.File.Name())
		testutil.FailErr(t, "read opened file", err)
		return string(raw)
	}
	if got := readAdmitted(resolved[0]); got != "parent-bytes" {
		t.Fatalf("parent opened bytes = %q, want parent-bytes", got)
	}
	if got := readAdmitted(resolved[1]); got != "worker-bytes" {
		t.Fatalf("worker opened bytes = %q, want worker-bytes", got)
	}

	// A session record that cannot be read does not say whose folder this is.
	unread := unreadSessionRecords{err: errors.New("session record unread")}
	for name, fail := range map[string]func(){
		"folder name":    func() { folders.BindNames(unread) },
		"session record": func() { folders.BindNames(sessions.Sessions); workspace.SessionQueries = unread },
	} {
		fail()
		out, err := workspace.ResolveNavigationPaths(ctx, p, sourcebranch.Trunk, chatA.ID, workerRefs)
		if !errors.Is(err, unread.err) || len(out) != 1 || out[0].Status != workerRefs[0].Status {
			t.Errorf("%s: link became %+v with error %v, want it unchanged and the read error", name, out, err)
		}
	}
}

type unreadSessionRecords struct {
	requestscope.Sessions
	scratch.Names
	err error
}

func (u unreadSessionRecords) Get(context.Context, string) (*api.Session, error) { return nil, u.err }

func (u unreadSessionRecords) SessionFor(context.Context, string) (string, bool, error) {
	return "", false, u.err
}

func TestOutsideVisibilityNoReimportExplicitNoAnchorAndSessionOutputAdmission(t *testing.T) {
	ctx := t.Context()
	stateRoot := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, "p1")
	testdbseed.InsertProjectRoot(t, database, "p1", t.TempDir())
	sessions := store.NewSQL(database)
	ownerCtx := testdbseed.OwnerCaller(t, ctx, database)

	chatA, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chatA", err)
	chatB, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chatB", err)
	nameA, found, err := sessions.Sessions.NameFor(ownerCtx, chatA.ID)
	testutil.FailErr(t, "read chatA name", err)
	if !found || nameA == "" {
		t.Fatal("expected chatA scratch name")
	}

	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}

	scratchDir := enginepaths.SessionScratchUnder(stateRoot, nameA)
	outputDir := enginepaths.SessionOutputUnder(stateRoot, nameA)
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o700))
	testutil.FailErr(t, "mkdir output", os.MkdirAll(outputDir, 0o700))
	unrecordedFile := filepath.Join(scratchDir, "untracked.yml")
	outputFile := filepath.Join(outputDir, "cmd.log")
	testutil.FailErr(t, "write untracked", os.WriteFile(unrecordedFile, []byte("untracked-bytes"), 0o600))
	testutil.FailErr(t, "write output", os.WriteFile(outputFile, []byte("output-bytes"), 0o600))

	scratchRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(scratchDir))
	outputRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(outputDir))
	unrecordedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(unrecordedFile))
	outputFileRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(outputFile))
	scratchID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(scratchDir))
	testutil.FailErr(t, "scratch identity", err)
	outputID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(outputDir))
	testutil.FailErr(t, "output identity", err)

	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-scratch-a', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chatA.ID, scratchRel, scratchID)
	testutil.FailErr(t, "insert scratch loc", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-output-a', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:00Z')`,
		chatA.ID, outputRel, outputID)
	testutil.FailErr(t, "insert output loc", err)

	folders := scratch.New(stateRoot)
	folders.BindNames(sessions.Sessions)
	workspace := &Workspace{SourceLedger: ledger, ScratchFolders: folders, SessionQueries: sessions.Sessions}

	// 1. Visibility check resolves unrecordedFile WITHOUT importing it into source_files!
	pathOnlyRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: unrecordedRel, LocationID: "loc-scratch-a", Status: api.NavigationPending,
	}
	vis := checkLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{pathOnlyRef})[0]
	if vis.Status != api.NavigationResolved || vis.EntryKind != api.NavigationEntryKindFile || vis.FileID != "" {
		t.Fatalf("visibility check must resolve without minting FileID: %+v", vis)
	}
	if _, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, unrecordedRel); err == nil {
		t.Fatal("visibility check must not import/track unrecorded file bytes in ledger")
	}

	// Hide location -> next visibility check returns unavailable; restore -> resolved again without import.
	testutil.FailErr(t, "hide scratch loc", ledger.HideChatLocation(ctx, p.ID, "loc-scratch-a", true))
	if hiddenVis := checkLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{vis})[0]; hiddenVis.Status != api.NavigationUnavailable {
		t.Fatalf("hidden visibility check = %+v", hiddenVis)
	}
	testutil.FailErr(t, "show scratch loc", ledger.HideChatLocation(ctx, p.ID, "loc-scratch-a", false))
	if restoredVis := checkLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{vis})[0]; restoredVis.Status != api.NavigationResolved {
		t.Fatalf("restored visibility check = %+v", restoredVis)
	}

	// Real click imports and returns live FileID; subsequent hide refuses even cached click!
	clicked := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{vis})[0]
	if clicked.Status != api.NavigationResolved || clicked.FileID == "" {
		t.Fatalf("click must assign live FileID: %+v", clicked)
	}
	testutil.FailErr(t, "hide scratch loc after click", ledger.HideChatLocation(ctx, p.ID, "loc-scratch-a", true))
	if revokedClick := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{clicked})[0]; revokedClick.Status != api.NavigationUnavailable {
		t.Fatalf("cached click after hide must be unavailable: %+v", revokedClick)
	}
	testutil.FailErr(t, "show scratch loc back", ledger.HideChatLocation(ctx, p.ID, "loc-scratch-a", false))

	// 2. Explicit no-anchor unavailable ref must stay unavailable even if a location now covers the path!
	noAnchorRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: unrecordedRel, Explicit: true, Status: api.NavigationUnavailable,
	}
	if gotNoAnchor := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{noAnchorRef})[0]; gotNoAnchor.Status != api.NavigationUnavailable {
		t.Fatalf("explicit no-anchor unavailable ref acquired a later location: %+v", gotNoAnchor)
	}

	// 3. Recorded $output link passes control-plane & admission rules for own chatA, and is refused for chatB!
	outputRef := api.NavigationReference{
		ProjectID: p.ID, RootID: outside, Path: outputFileRel, LocationID: "loc-output-a", Status: api.NavigationPending,
	}
	if gotOutA := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{outputRef})[0]; gotOutA.Status != api.NavigationResolved || gotOutA.FileID == "" {
		t.Fatalf("own chatA $output link must resolve: %+v", gotOutA)
	}
	if gotOutB := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatB.ID, []api.NavigationReference{outputRef})[0]; gotOutB.Status != api.NavigationUnavailable {
		t.Fatalf("other chatB $output link must be unavailable: %+v", gotOutB)
	}
}

func TestOutsideFailClosedMintingSurvivesReloadAndReplacementLocationB(t *testing.T) {
	ctx := t.Context()
	stateRoot := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, "p1")
	testdbseed.InsertProjectRoot(t, database, "p1", t.TempDir())
	sessions := store.NewSQL(database)
	ownerCtx := testdbseed.OwnerCaller(t, ctx, database)

	chatA, err := sessions.Sessions.Create(ownerCtx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "p1")
	testutil.FailErr(t, "create chatA", err)
	nameA, found, err := sessions.Sessions.NameFor(ownerCtx, chatA.ID)
	testutil.FailErr(t, "read chatA name", err)
	if !found || nameA == "" {
		t.Fatal("expected chatA scratch name")
	}
	ledger := sourceledger.New(database, filepath.Join(t.TempDir(), "content"), sourceledger.Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)
	p := &project.Project{ID: "p1", Outside: project.Root{ID: outside, ProjectID: "p1", Path: "/", Kind: project.RootKindOutside}}

	scratchDir := enginepaths.SessionScratchUnder(stateRoot, nameA)
	otherDir := filepath.Join(t.TempDir(), "visible-dir")
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o700))
	testutil.FailErr(t, "mkdir visible-dir", os.MkdirAll(otherDir, 0o700))
	hiddenFile := filepath.Join(scratchDir, "shared.yml")
	visibleFile := filepath.Join(otherDir, "shared.yml")
	testutil.FailErr(t, "write hiddenFile", os.WriteFile(hiddenFile, []byte("from-hidden"), 0o600))
	testutil.FailErr(t, "write visibleFile", os.WriteFile(visibleFile, []byte("from-visible"), 0o600))

	scratchRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(scratchDir))
	hiddenRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(hiddenFile))
	visibleRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(visibleFile))
	scratchID, err := projectroot.OutsideDirectoryIdentity(fspath.CanonicalPath(scratchDir))
	testutil.FailErr(t, "scratch identity", err)

	// Record both files so both have ledger identities and chat locations.
	for _, rel := range []string{hiddenRel, visibleRel} {
		testutil.FailErr(t, "record "+rel, ledger.Record(ctx, sourceledger.RecordInput{
			ProjectID: p.ID, SessionID: chatA.ID,
			RecordLocation: sourceledger.RecordLocation{RootID: outside, Path: rel},
			Origin:         api.SourceChangeOriginAgent, Op: api.SourceChangeOpCreate, After: []byte("ok"),
		}))
	}
	hiddenHead, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, hiddenRel)
	testutil.FailErr(t, "resolve hidden head", err)
	visibleHead, err := ledger.History.ResolveHead(ctx, p.ID, sourcebranch.Trunk, outside, visibleRel)
	testutil.FailErr(t, "resolve visible head", err)
	locA, found, err := ledger.ChatLocationCovering(ctx, chatA.ID, hiddenRel)
	testutil.FailErr(t, "find locA", err)
	if !found {
		t.Fatal("expected locA")
	}

	// Hide locA BEFORE minting the message references.
	testutil.FailErr(t, "hide locA", ledger.HideChatLocation(ctx, p.ID, locA.ID, true))
	anchors, err := ledger.VisibleChatLocationAnchors(ctx, chatA.ID)
	testutil.FailErr(t, "visible anchors", err)
	visible := make([]navigationref.VisibleLocation, 0, len(anchors))
	for _, a := range anchors {
		visible = append(visible, navigationref.VisibleLocation{
			LocationID: a.ID, Anchor: a.Anchor, ExactFile: a.Kind == sourceledger.ChatLocationFile,
		})
	}
	folders := scratch.New(stateRoot)
	folders.BindNames(sessions.Sessions)
	areas, err := folders.SessionAreasFor(ctx, chatA.ID)
	testutil.FailErr(t, "session areas", err)
	srcCtx := &api.SourceContext{
		Locations: []api.NavigationTarget{
			{ProjectID: p.ID, RootID: outside, Path: hiddenRel, EntryKind: api.NavigationEntryKindFile, FileID: hiddenHead.FileID},
			{ProjectID: p.ID, RootID: outside, Path: visibleRel, EntryKind: api.NavigationEntryKindFile, FileID: visibleHead.FileID},
		},
	}

	prose := "Inferred `/" + hiddenRel + "` and `$scratch/shared.yml`, explicit [hidden](/" + hiddenRel + "), and chooser `shared.yml`."
	refs := navigationref.BuildProjectPathReferences(p, prose, srcCtx, "", navigationref.BuildOptions{
		SessionAreas:            areas,
		VisibleLocations:        visible,
		EnforceVisibleLocations: true,
	})
	if len(refs) != 2 {
		t.Fatalf("expected 2 refs (explicit hidden + mixed chooser), got %+v", refs)
	}
	if !refs[0].Explicit || refs[0].Status != api.NavigationUnavailable || refs[0].FileID != "" || refs[0].LocationID != "" {
		t.Fatalf("explicit hidden ref = %+v", refs[0])
	}
	if refs[1].Status != api.NavigationAmbiguous || len(refs[1].Candidates) != 1 || refs[1].Candidates[0].FileID != visibleHead.FileID {
		t.Fatalf("mixed chooser = %+v", refs[1])
	}

	// Persist & reload, then remove locA and register brand-new loc-B at the exact same path & inode.
	encoded, err := sourceref.EncodeMetadata(refs, srcCtx)
	testutil.FailErr(t, "encode metadata", err)
	reloaded, err := sourceref.DecodeMetadata(encoded)
	testutil.FailErr(t, "decode metadata", err)
	_, err = database.ExecContext(ctx, `DELETE FROM source_chat_locations WHERE id = ?`, locA.ID)
	testutil.FailErr(t, "delete locA", err)
	_, err = database.ExecContext(ctx, `INSERT INTO source_chat_locations (id, session_id, anchor, anchor_identity, kind, hidden, created_ts) VALUES ('loc-B-replacement', ?, ?, ?, 'folder', 0, '2026-01-01T00:00:05Z')`,
		chatA.ID, scratchRel, scratchID)
	testutil.FailErr(t, "insert replacement loc-B", err)

	workspace := &Workspace{SourceLedger: ledger, ScratchFolders: folders, SessionQueries: sessions.Sessions}
	// Explicit hidden ref must stay unavailable and NEVER resolve via loc-B.
	if got := resolveLinks(t, workspace, p, sourcebranch.Trunk, chatA.ID, []api.NavigationReference{reloaded.Refs[0]})[0]; got.Status != api.NavigationUnavailable {
		t.Fatalf("explicit hidden ref resolved via replacement loc-B: %+v", got)
	}
	// Mixed chooser still has only the visible candidate (hidden candidate never snuck in).
	if len(reloaded.Refs[1].Candidates) != 1 || reloaded.Refs[1].Candidates[0].FileID != visibleHead.FileID {
		t.Fatalf("reloaded chooser leaked hidden candidate: %+v", reloaded.Refs[1])
	}
}
