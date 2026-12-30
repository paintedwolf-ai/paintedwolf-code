package tooloutput

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

type referenceQuota struct{ disk, state int }

func (q *referenceQuota) ReserveKept(context.Context, KeptPart, int64) (func(), error) {
	q.disk++
	return func() { q.disk-- }, nil
}
func (q *referenceQuota) ReserveFreeKept(ctx context.Context, part KeptPart, n int64) (func(), error) {
	return q.ReserveKept(ctx, part, n)
}
func (q *referenceQuota) NewKeptHold() KeptHold { return NewSimpleKeptHold(q) }
func (q *referenceQuota) ReserveProgramState(context.Context, int64) (func(), error) {
	q.state++
	return func() { q.state-- }, nil
}
func referenceSpill(t *testing.T, store blobstore.Store, q *referenceQuota) *StreamSpill {
	t.Helper()
	out, err := RetainScreenedStream(t.Context(), ScreenedReader(io.NopCloser(bytes.NewBufferString("same fixture body"))), StreamSpillOptions{Store: store, ClaimID: "fixture-initiating-operation", MaximumBytes: 100, PreviewBytes: 4, Admission: q, RetainedState: q, WorkingMemory: fixtureStreamMemory{}})
	testutil.FailErr(t, "retain referenced stream", err)
	t.Cleanup(func() { _ = out.Close() })
	return out
}
func TestDuplicateInitiatingClaimsKeepDistinctBodyReferences(t *testing.T) {
	q := &referenceQuota{}
	store := blobstore.Store{Root: t.TempDir()}
	a, b := referenceSpill(t, store, q), referenceSpill(t, store, q)
	if a.Blob.ID != b.Blob.ID || a.RetentionClaimID() == b.RetentionClaimID() || a.InitiatingClaimID() != b.InitiatingClaimID() {
		t.Fatal("reference identity/provenance not separated")
	}
	testutil.FailErr(t, "close first reference", a.Close())
	if reader, err := a.Open(t.Context()); err == nil {
		_ = reader.Close()
		t.Fatal("closing unclaimed reference reopened")
	}
	reader, err := b.Open(t.Context())
	testutil.FailErr(t, "open surviving reference", err)
	got, err := io.ReadAll(reader)
	testutil.FailErr(t, "read surviving body", err)
	testutil.FailErr(t, "close surviving reader", reader.Close())
	if string(got) != "same fixture body" {
		t.Fatal("other reference lost bytes")
	}
	testutil.FailErr(t, "collect second reference", b.Close())
	requireNoText(t, store, b.reference)
	if q.disk != 0 || q.state != 0 {
		t.Fatalf("reference quota leaked %+v", q)
	}
}

func requireNoText(t *testing.T, store blobstore.Store, reference RetainedStreamReference) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(store.Root, filepath.FromSlash(reference.Blob.Rel))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stored text is still there: %v", err)
	}
}

func TestAttachedTextBelongsToItsRecord(t *testing.T) {
	q := &referenceQuota{}
	store := blobstore.Store{Root: t.TempDir()}
	out := referenceSpill(t, store, q)
	cause := errors.New("synthetic attachment failure")
	if err := out.Attach(t.Context(), func(context.Context, RetainedStreamReference) error { return cause }); !errors.Is(err, cause) {
		t.Fatalf("failed attachment: %v", err)
	}
	if q.disk == 0 || q.state == 0 {
		t.Fatalf("failed attachment gave up its room: %+v", q)
	}
	reader, err := out.Open(t.Context())
	testutil.FailErr(t, "read after a failed attachment", err)
	if err := out.Attach(t.Context(), func(context.Context, RetainedStreamReference) error {
		t.Fatal("recorded a text that is being read")
		return nil
	}); err == nil {
		t.Fatal("attached a text that is being read")
	}
	testutil.FailErr(t, "close reader", reader.Close())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var recorded RetainedStreamReference
	testutil.FailErr(t, "attach despite a cancellation after the record", out.Attach(ctx, func(_ context.Context, reference RetainedStreamReference) error {
		recorded = reference
		cancel()
		return nil
	}))
	if recorded.RetentionClaimID != out.RetentionClaimID() || q.disk != 0 || q.state != 0 || out.Display.Preview != nil {
		t.Fatalf("attachment kept %+v for %+v", q, recorded)
	}
	testutil.FailErr(t, "close attached wrapper", out.Close())

	reader, err = OpenRetainedStream(t.Context(), store, recorded, fixtureStreamMemory{})
	testutil.FailErr(t, "open from the record", err)
	got, err := io.ReadAll(reader)
	testutil.FailErr(t, "read from the record", errors.Join(err, reader.Close()))
	if string(got) != "same fixture body" {
		t.Fatalf("record reads %q", got)
	}
	altered := recorded
	altered.Blob.Size++
	if reader, err := OpenRetainedStream(t.Context(), store, altered, fixtureStreamMemory{}); err == nil {
		_, err = io.ReadAll(reader)
		if errors.Join(err, reader.Close()) == nil {
			t.Fatal("read a text that differs from its record")
		}
	}
	for range 2 {
		testutil.FailErr(t, "remove text", RemoveRetainedStream(store, recorded.RetentionClaimID, recorded.Blob.ID))
	}
	requireNoText(t, store, recorded)
}

func TestRemovalWaitsForTheLastRecord(t *testing.T) {
	unknown := errors.New("fixture record unavailable")
	needed, failure := true, error(nil)
	store := blobstore.Store{Root: t.TempDir(), Dir: ToolOutputSpillDir, Retained: func(string) (bool, error) { return needed, failure }}
	var recorded RetainedStreamReference
	testutil.FailErr(t, "attach text", referenceSpill(t, store, &referenceQuota{}).Attach(t.Context(), func(_ context.Context, reference RetainedStreamReference) error {
		recorded = reference
		return nil
	}))
	remove := func() error { return RemoveRetainedStream(store, recorded.RetentionClaimID, recorded.Blob.ID) }
	testutil.FailErr(t, "give up one of two records", remove())
	reader, err := OpenRetainedStream(t.Context(), store, recorded, fixtureStreamMemory{})
	testutil.FailErr(t, "text of the other record", err)
	testutil.FailErr(t, "close text", reader.Close())
	failure = unknown
	if err := remove(); !errors.Is(err, unknown) {
		t.Fatalf("removal without an answer: %v", err)
	}
	needed, failure = false, nil
	testutil.FailErr(t, "give up the last record", remove())
	requireNoText(t, store, recorded)
}

func TestRetainScreenedStreamReleasesClaimWhenPostCommitFails(t *testing.T) {
	store := blobstore.Store{Root: t.TempDir(), Dir: ToolOutputSpillDir}
	state := &failOnNthState{failAt: 3, err: errors.New("settled preview refused")}
	_, err := RetainScreenedStream(t.Context(), ScreenedReader(io.NopCloser(bytes.NewBufferString("post-commit rollback body"))), StreamSpillOptions{
		Store:         store,
		ClaimID:       "exec-rollback",
		MaximumBytes:  1 << 20,
		PreviewBytes:  16,
		Admission:     &referenceQuota{},
		WorkingMemory: fixtureStreamMemory{},
		RetainedState: state,
	})
	if !errors.Is(err, state.err) {
		t.Fatalf("RetainScreenedStream err = %v, want %v", err, state.err)
	}
	entries, err := os.ReadDir(filepath.Join(store.Root, ToolOutputSpillDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspect spill dir: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() && len(entry.Name()) == 64 {
			t.Fatalf("failed post-commit left stored text %s on disk", entry.Name())
		}
	}
}

type failOnNthState struct {
	calls  int
	failAt int
	err    error
}

func (f *failOnNthState) ReserveProgramState(context.Context, int64) (func(), error) {
	f.calls++
	if f.calls == f.failAt {
		return nil, f.err
	}
	return func() {}, nil
}

type spaceKeptAdmission struct{ space *outputspace.Space }

func (a spaceKeptAdmission) ReserveKept(ctx context.Context, part KeptPart, bytes int64) (func(), error) {
	if part == KeptText {
		return a.space.ReserveText(ctx, bytes)
	}
	return a.space.ReserveEntry(ctx, bytes)
}

func (a spaceKeptAdmission) ReserveFreeKept(ctx context.Context, part KeptPart, bytes int64) (func(), error) {
	if part == KeptText {
		return a.space.ReserveFreeText(ctx, bytes)
	}
	return a.space.ReserveFreeEntry(ctx, bytes)
}

func (a spaceKeptAdmission) NewKeptHold() KeptHold {
	return &spaceKeptHoldTest{hold: a.space.NewKeptHold()}
}

type spaceKeptHoldTest struct{ hold *outputspace.Hold }

func (h *spaceKeptHoldTest) ReserveKept(ctx context.Context, part KeptPart, bytes int64) error {
	if part == KeptText {
		return h.hold.ReserveText(ctx, bytes)
	}
	return h.hold.ReserveEntry(ctx, bytes)
}

func (h *spaceKeptHoldTest) ReserveFreeKept(ctx context.Context, part KeptPart, bytes int64) error {
	if part == KeptText {
		return h.hold.ReserveFreeText(ctx, bytes)
	}
	return h.hold.ReserveFreeEntry(ctx, bytes)
}

func (h *spaceKeptHoldTest) Settle(commit func() error) error { return h.hold.Settle(commit) }
func (h *spaceKeptHoldTest) Close()                           { h.hold.Close() }

func TestLargestPublishedIncompressibleResultFitsBesideRunningPrograms(t *testing.T) {
	if got := PublishedResultDiskBytes(256 << 20); got+(4<<20) >= 1<<30 {
		t.Fatalf("PublishedResultDiskBytes(256MiB) = %d leaves no running room in 1GiB", got)
	}
	const maxBytes = 2 << 20
	const startBytes = 512 << 10
	resultCost := PublishedResultDiskBytes(maxBytes)
	limits := outputspace.Limits{Total: resultCost + startBytes + (2 << 20), Result: resultCost, Start: startBytes}
	space := outputspace.New(nil, "s-incompressible", limits)
	mostRunning := limits.Total - limits.Result - limits.Start
	releaseRunning, err := space.ReserveRunning(t.Context(), mostRunning)
	testutil.FailErr(t, "reserve running programs to limit", err)
	defer releaseRunning()
	if _, err := space.ReserveRunning(t.Context(), 1); err == nil {
		t.Fatal("running programs exceeded their limit")
	}

	incompressible := make([]byte, maxBytes)
	_, err = rand.Read(incompressible)
	testutil.FailErr(t, "generate incompressible payload", err)

	store := blobstore.Store{Root: t.TempDir(), Dir: ToolOutputSpillDir}
	out, err := RetainScreenedStream(t.Context(), ScreenedReader(io.NopCloser(bytes.NewReader(incompressible))), StreamSpillOptions{
		Store:         store,
		ClaimID:       "exec-largest-published",
		MaximumBytes:  maxBytes,
		PreviewBytes:  64,
		Published:     true,
		Admission:     spaceKeptAdmission{space: space},
		WorkingMemory: fixtureStreamMemory{},
		RetainedState: &referenceQuota{},
	})
	testutil.FailErr(t, "retain largest published incompressible result", err)
	defer func() { _ = out.Close() }()
	if !out.Complete || out.Failure != nil || out.Blob.Size != maxBytes {
		t.Fatalf("largest published result was cut: complete=%t failure=%v size=%d want=%d", out.Complete, out.Failure, out.Blob.Size, maxBytes)
	}
}
