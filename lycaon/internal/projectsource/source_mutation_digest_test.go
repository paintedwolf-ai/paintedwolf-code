package projectsource

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func TestStreamBoundedSHA256StopsAtLimitPlusOne(t *testing.T) {
	t.Parallel()
	const limit int64 = 64
	huge := bytes.NewReader(bytes.Repeat([]byte("A"), 1024*1024))

	got, consumed, exceeded, err := streamBoundedSHA256(context.Background(), huge, limit)
	testutil.FailErr(t, "streamBoundedSHA256 oversized", err)
	if !exceeded {
		t.Fatalf("exceeded = false, want true")
	}
	if got != "" {
		t.Fatalf("digest = %q, want empty on overflow", got)
	}
	if consumed != limit+1 {
		t.Fatalf("consumed = %d, want %d (limit+1)", consumed, limit+1)
	}

	exact := bytes.Repeat([]byte("B"), int(limit))
	got, consumed, exceeded, err = streamBoundedSHA256(context.Background(), bytes.NewReader(exact), limit)
	testutil.FailErr(t, "streamBoundedSHA256 exact", err)
	if exceeded || consumed != limit || got != textfile.SHA256(exact) {
		t.Fatalf("exact result = (%q, %d, %v), want (%q, %d, false)", got, consumed, exceeded, textfile.SHA256(exact), limit)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, cancelErr := streamBoundedSHA256(canceledCtx, bytes.NewReader(exact), limit); !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", cancelErr)
	}
}

func TestVerifyAndCreateBoundedDigest(t *testing.T) {
	root := t.TempDir()
	rel := "note.txt"
	abs := filepath.Join(root, rel)
	after := []byte("after-v1")
	afterSHA := textfile.SHA256(after)

	var observedReads []int64
	prevObs := testObserveMutationDigestRead
	testObserveMutationDigestRead = func(_ *sourceMutationPlan, consumed int64) {
		observedReads = append(observedReads, consumed)
	}
	t.Cleanup(func() { testObserveMutationDigestRead = prevObs })

	plan := &sourceMutationPlan{
		Kind:     "write",
		RootPath: root,
		Path:     rel,
		AbsPath:  abs,
		Changed:  true,
		sourceMutationContent: sourceMutationContent{
			After:     after,
			AfterSize: int64(len(after)),
			AfterSHA:  afterSHA,
		},
	}

	// 1. Unchanged after-image succeeds.
	testutil.FailErr(t, "write after-image", os.WriteFile(abs, after, 0o600))
	testutil.FailErr(t, "verify matching write", verifySourceMutationApplied(context.Background(), plan, nil))

	// 2. Same-size content change diverges.
	sameSize := []byte("other-v1")
	testutil.FailErr(t, "write same-size change", os.WriteFile(abs, sameSize, 0o600))
	if err := verifySourceMutationApplied(context.Background(), plan, nil); !errors.Is(err, ErrSourceMutationDiverged) {
		t.Fatalf("same-size verify err = %v, want ErrSourceMutationDiverged", err)
	}

	// 3. Oversized replacement diverges without reading past the plan limit.
	oversized := bytes.Repeat([]byte("X"), 256*1024)
	testutil.FailErr(t, "write oversized replacement", os.WriteFile(abs, oversized, 0o600))
	observedReads = nil
	if err := verifySourceMutationApplied(context.Background(), plan, nil); !errors.Is(err, ErrSourceMutationDiverged) {
		t.Fatalf("oversized verify err = %v, want ErrSourceMutationDiverged", err)
	}
	if len(observedReads) != 1 || observedReads[0] > int64(len(after))+1 {
		t.Fatalf("oversized read consumed = %v, want <= %d", observedReads, len(after)+1)
	}

	// 4. Create verification and idempotent create path also bound reads.
	createPlan := &sourceMutationPlan{
		Kind:      "create",
		EntryKind: SourceEntryFile,
		RootPath:  root,
		Path:      rel,
		AbsPath:   abs,
		Changed:   true,
		sourceMutationContent: sourceMutationContent{
			After:     after,
			AfterSize: int64(len(after)),
			AfterSHA:  afterSHA,
		},
	}
	observedReads = nil
	if err := verifySourceMutationApplied(context.Background(), createPlan, nil); !errors.Is(err, ErrSourceMutationDiverged) {
		t.Fatalf("oversized create verify err = %v, want ErrSourceMutationDiverged", err)
	}
	identity, err := fspath.EntryIdentity(abs)
	testutil.FailErr(t, "identify created file", err)
	createPlan.DestinationIdentity = identity
	createRow := &sourceMutationRow{Status: SourceMutationPrepared, Plan: *createPlan}
	if err := applySourceCreate(context.Background(), nil, createRow); !errors.Is(err, ErrSourceExists) {
		t.Fatalf("oversized idempotent create err = %v, want ErrSourceExists", err)
	}
	for _, n := range observedReads {
		if n > int64(len(after))+1 {
			t.Fatalf("create bounded read consumed %d, want <= %d", n, len(after)+1)
		}
	}

	// Idempotent create converges when file holds matching after-image.
	testutil.FailErr(t, "restore matching create file", os.WriteFile(abs, after, 0o600))
	testutil.FailErr(t, "idempotent create converge", applySourceCreate(context.Background(), nil, createRow))
	testutil.FailErr(t, "verify matching create", verifySourceMutationApplied(context.Background(), createPlan, nil))
}

func TestBatchWriteReplayCancellationAndSelectiveRollback(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	firstAbs := filepath.Join(root, "first.txt")
	secondAbs := filepath.Join(root, "second.txt")

	firstBefore, firstAfter := []byte("first-before"), []byte("first-after!")
	secondBefore, secondAfter := []byte("second-before"), []byte("second-after!")

	makePlan := func() *sourceMutationPlan {
		return &sourceMutationPlan{
			Kind:    "batch_write",
			Changed: true,
			Writes: []sourceMutationPlan{
				{
					Kind:     "write",
					RootPath: root,
					Path:     "first.txt",
					AbsPath:  firstAbs,
					Changed:  true,
					sourceMutationContent: sourceMutationContent{
						BaseSHA256: textfile.SHA256(firstBefore),
						AfterSHA:   textfile.SHA256(firstAfter),
						Before:     firstBefore,
						After:      firstAfter,
						AfterSize:  int64(len(firstAfter)),
					},
				},
				{
					Kind:     "write",
					RootPath: root,
					Path:     "second.txt",
					AbsPath:  secondAbs,
					Changed:  true,
					sourceMutationContent: sourceMutationContent{
						BaseSHA256: textfile.SHA256(secondBefore),
						AfterSHA:   textfile.SHA256(secondAfter),
						Before:     secondBefore,
						After:      secondAfter,
						AfterSize:  int64(len(secondAfter)),
					},
				},
			},
		}
	}

	// Case 1: First write was ALREADY applied before replay; second write diverges.
	// Replay must NOT roll back first.txt because this batch did not apply it.
	testutil.FailErr(t, "seed first after", os.WriteFile(firstAbs, firstAfter, 0o600))
	testutil.FailErr(t, "seed second conflicted", os.WriteFile(secondAbs, []byte("external-edit"), 0o600))
	if err := applySourceBatchWrite(context.Background(), makePlan()); !errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("replay with conflict err = %v, want ErrSourceWriteConflict", err)
	}
	gotFirst, err := os.ReadFile(firstAbs)
	testutil.FailErr(t, "read first after replay conflict", err)
	if !bytes.Equal(gotFirst, firstAfter) {
		t.Fatalf("already-applied first.txt was rolled back: %q", gotFirst)
	}

	// Case 2: Both start at before-image; second write conflicts -> first.txt IS rolled back.
	testutil.FailErr(t, "seed first before", os.WriteFile(firstAbs, firstBefore, 0o600))
	testutil.FailErr(t, "seed second conflicted", os.WriteFile(secondAbs, []byte("external-edit"), 0o600))
	if err := applySourceBatchWrite(context.Background(), makePlan()); !errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("batch with second conflict err = %v, want ErrSourceWriteConflict", err)
	}
	gotFirst, err = os.ReadFile(firstAbs)
	testutil.FailErr(t, "read first after rollback", err)
	if !bytes.Equal(gotFirst, firstBefore) {
		t.Fatalf("first.txt was not rolled back: %q", gotFirst)
	}

	// Case 3: Cancelled context before batch starts fails with context.Canceled and leaves files intact.
	testutil.FailErr(t, "seed second before", os.WriteFile(secondAbs, secondBefore, 0o600))
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := applySourceBatchWrite(canceledCtx, makePlan()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled batch err = %v, want context.Canceled", err)
	}
	gotFirst, err = os.ReadFile(firstAbs)
	testutil.FailErr(t, "read first after cancel", err)
	if !bytes.Equal(gotFirst, firstBefore) {
		t.Fatalf("first.txt changed on canceled batch: %q", gotFirst)
	}

	// Case 4: Clean restored batch replay succeeds and passes verification.
	testutil.FailErr(t, "clean batch replay", applySourceBatchWrite(context.Background(), makePlan()))
	testutil.FailErr(t, "verify batch applied", verifySourceMutationApplied(context.Background(), makePlan(), nil))
}

func TestOutsideParentAuthorityCarriedThroughReplayAndRollback(t *testing.T) {
	t.Parallel()
	outsideDir := t.TempDir()
	outsideDir, err := filepath.EvalSymlinks(outsideDir)
	testutil.FailErr(t, "eval outside dir", err)
	abs := filepath.Join(outsideDir, "external.txt")
	before := []byte("ext-before")
	after := []byte("ext-after!")
	testutil.FailErr(t, "seed outside file", os.WriteFile(abs, before, 0o600))

	rel, ok := projectroot.OutsideRel(abs)
	if !ok {
		t.Fatalf("OutsideRel(%q) failed", abs)
	}
	parentID, err := fspath.EntryIdentity(outsideDir)
	testutil.FailErr(t, "outside parent identity", err)

	plan := &sourceMutationPlan{
		Kind:                  "write",
		RootPath:              projectroot.OutsidePath,
		OutsideParentIdentity: parentID,
		Path:                  rel,
		AbsPath:               abs,
		Changed:               true,
		sourceMutationContent: sourceMutationContent{
			BaseSHA256: textfile.SHA256(before),
			AfterSHA:   textfile.SHA256(after),
			Before:     before,
			After:      after,
			AfterSize:  int64(len(after)),
		},
	}

	testutil.FailErr(t, "apply outside write", applySourceMutation(context.Background(), plan))
	testutil.FailErr(t, "verify outside write", verifySourceMutationApplied(context.Background(), plan, nil))

	// Rollback carries OutsideParentIdentity and restores before-image even when the forward context is cancelled.
	batch := &sourceMutationPlan{Kind: "batch_write", Changed: true, Writes: []sourceMutationPlan{*plan}}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	testutil.FailErr(t, "rollback outside write", rollbackSourceBatch(canceledCtx, batch, []int{0}))
	got, err := os.ReadFile(abs)
	testutil.FailErr(t, "read outside file after rollback", err)
	if !bytes.Equal(got, before) {
		t.Fatalf("outside file after rollback = %q, want %q", got, before)
	}

	// Wrong parent identity fails verification.
	badPlan := *plan
	badPlan.OutsideParentIdentity = "wrong-identity"
	if err := verifySourceMutationApplied(context.Background(), &badPlan, nil); !errors.Is(err, ErrSourceMutationDiverged) {
		t.Fatalf("verify with wrong outside identity = %v, want ErrSourceMutationDiverged", err)
	}
}

func TestForwardWriteCancellationPreventsPublicationAndPreservesError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	abs := filepath.Join(root, "doc.txt")
	before := []byte("original-content")
	after := []byte("should-not-publish")
	testutil.FailErr(t, "seed original file", os.WriteFile(abs, before, 0o600))

	plan := &sourceWritePlan{
		RootPath:   root,
		BaseSHA256: textfile.SHA256(before),
		Result: SourceWriteResult{
			Path:      "doc.txt",
			AbsPath:   abs,
			SizeBytes: int64(len(after)),
			SHA256:    textfile.SHA256(after),
			Before:    before,
			After:     after,
			Changed:   true,
		},
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := applyProjectSourceWrite(canceledCtx, plan)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled forward write err = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("canceled forward write was misclassified as ErrSourceWriteConflict: %v", err)
	}
	got, readErr := os.ReadFile(abs)
	testutil.FailErr(t, "read file after canceled write", readErr)
	if !bytes.Equal(got, before) {
		t.Fatalf("file changed after canceled forward write: %q, want %q", got, before)
	}
}
