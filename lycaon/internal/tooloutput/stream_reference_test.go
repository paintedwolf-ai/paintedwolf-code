package tooloutput

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

type referenceQuota struct{ disk, state int }

func (q *referenceQuota) ReserveKept(context.Context, KeptPart, int64) (func(), error) {
	q.disk++
	return func() { q.disk-- }, nil
}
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
