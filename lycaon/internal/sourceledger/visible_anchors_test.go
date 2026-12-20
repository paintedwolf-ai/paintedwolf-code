//go:build darwin || linux

package sourceledger

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVisibleChatLocationAnchorsIsDBOnlyAndFiltersHiddenAndCrossChat(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat-a", "p1")
	testdbseed.InsertSession(t, database, "chat-b", "p1")
	testdbseed.InsertChildSession(t, database, "worker-a", "chat-a")

	ledger := New(database, filepath.Join(t.TempDir(), "content"), Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)

	dirA := filepath.Join(t.TempDir(), "dir-a")
	dirHidden := filepath.Join(t.TempDir(), "dir-hidden")
	dirB := filepath.Join(t.TempDir(), "dir-b")
	for _, d := range []string{dirA, dirHidden, dirB} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o700))
	}
	fileA := filepath.Join(dirA, "a.txt")
	fileHidden := filepath.Join(dirHidden, "h.txt")
	fileB := filepath.Join(dirB, "b.txt")
	for _, f := range []string{fileA, fileHidden, fileB} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("ok"), 0o600))
	}
	relA, _ := projectroot.OutsideRel(fspath.CanonicalPath(fileA))
	relHidden, _ := projectroot.OutsideRel(fspath.CanonicalPath(fileHidden))
	relB, _ := projectroot.OutsideRel(fspath.CanonicalPath(fileB))
	anchorA, _ := projectroot.OutsideRel(fspath.CanonicalPath(dirA))

	record := func(sess, rel string) {
		testutil.FailErr(t, "record outside file", ledger.Record(ctx, RecordInput{
			ProjectID:      "p1",
			SessionID:      sess,
			RecordLocation: RecordLocation{RootID: outside, Path: rel},
			Origin:         api.SourceChangeOriginAgent,
			Op:             api.SourceChangeOpCreate,
			After:          []byte("ok"),
		}))
	}
	record("chat-a", relA)
	record("chat-a", relHidden)
	record("chat-b", relB)

	locs, err := ledger.ChatLocations(ctx, "chat-a")
	testutil.FailErr(t, "list chat-a locations", err)
	for _, loc := range locs {
		if loc.Covers(relHidden) {
			testutil.FailErr(t, "hide location", ledger.HideChatLocation(ctx, "p1", loc.ID, true))
		}
	}

	// Remove dirA on disk to prove VisibleChatLocationAnchors does zero FS checks.
	testutil.FailErr(t, "remove dirA", os.RemoveAll(dirA))

	anchors, err := ledger.VisibleChatLocationAnchors(ctx, "worker-a")
	testutil.FailErr(t, "query visible anchors from worker", err)
	if len(anchors) != 1 || anchors[0].Anchor != anchorA || anchors[0].Hidden {
		t.Fatalf("anchors = %+v, want only %q", anchors, anchorA)
	}
}

func TestTrackChatLocationFileRejectsHiddenLocation(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "chat-a", "p1")
	ledger := New(database, filepath.Join(t.TempDir(), "content"), Timing{})
	outside, err := db.New(database).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root", err)

	dir := filepath.Join(t.TempDir(), "dir")
	testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o700))
	seed := filepath.Join(dir, "seed.txt")
	other := filepath.Join(dir, "other.txt")
	testutil.FailErr(t, "write seed", os.WriteFile(seed, []byte("seed"), 0o600))
	testutil.FailErr(t, "write other", os.WriteFile(other, []byte("other"), 0o600))
	seedRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(seed))
	otherRel, _ := projectroot.OutsideRel(fspath.CanonicalPath(other))

	testutil.FailErr(t, "record seed", ledger.Record(ctx, RecordInput{
		ProjectID:      "p1",
		SessionID:      "chat-a",
		RecordLocation: RecordLocation{RootID: outside, Path: seedRel},
		Origin:         api.SourceChangeOriginAgent,
		Op:             api.SourceChangeOpCreate,
		After:          []byte("seed"),
	}))
	loc, found, err := ledger.ChatLocationCovering(ctx, "chat-a", seedRel)
	testutil.FailErr(t, "find covering location", err)
	if !found {
		t.Fatal("expected covering location")
	}
	testutil.FailErr(t, "hide location", ledger.HideChatLocation(ctx, "p1", loc.ID, true))

	_, err = ledger.TrackChatLocationFile(ctx, TrackInput{
		ProjectID: "p1",
		RootID:    outside,
		Path:      otherRel,
		Content:   []byte("other"),
		Size:      5,
	}, loc)
	if !errors.Is(err, ErrHistoryNotFound) {
		t.Fatalf("TrackChatLocationFile on hidden location = %v, want ErrHistoryNotFound", err)
	}
}
