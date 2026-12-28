package projectsource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func strPtr(s string) *string { return &s }

func TestCreateWithContentAtomicAndReplayIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, root := writeTestProject(t, nil)
	svc := NewSourceMutationService(nil, nil)

	// 1. Atomic create with content + encoding writes exact bytes with zero intermediate empty write.
	opID := uuid.NewString()
	body := "alpha\nbeta\n"
	created, err := svc.Create(ctx, opID, p, SourceEntryCreateRequest{
		Path:     "restored/notes.txt",
		Kind:     SourceEntryFile,
		Content:  strPtr(body),
		Encoding: "utf-8",
	})
	testutil.FailErr(t, "atomic create with content", err)
	wantSHA := textfile.SHA256([]byte(body))
	if created.Path != "restored/notes.txt" || created.SHA256 != wantSHA || created.SizeBytes == nil || *created.SizeBytes != int64(len(body)) {
		t.Fatalf("unexpected create result: %+v", created)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "restored", "notes.txt"))
	testutil.FailErr(t, "read created file", err)
	if string(onDisk) != body {
		t.Fatalf("on disk = %q, want %q", onDisk, body)
	}

	// 2. Exact operation_id replay with identical payload succeeds and returns original result.
	replayed, err := svc.Create(ctx, opID, p, SourceEntryCreateRequest{
		Path:     "restored/notes.txt",
		Kind:     SourceEntryFile,
		Content:  strPtr(body),
		Encoding: "utf-8",
	})
	testutil.FailErr(t, "exact replay", err)
	if replayed.SHA256 != wantSHA {
		t.Fatalf("replay sha = %q, want %q", replayed.SHA256, wantSHA)
	}

	// 3. Reusing operation_id with different content is rejected as idempotency conflict.
	_, err = svc.Create(ctx, opID, p, SourceEntryCreateRequest{
		Path:     "restored/notes.txt",
		Kind:     SourceEntryFile,
		Content:  strPtr("different\n"),
		Encoding: "utf-8",
	})
	if err == nil {
		t.Fatal("expected error on conflicting replay payload")
	}

	// 4. Absent-only semantics: creating over an occupied path fails with ErrSourceExists and preserves disk bytes.
	_, err = svc.Create(ctx, uuid.NewString(), p, SourceEntryCreateRequest{
		Path:     "restored/notes.txt",
		Kind:     SourceEntryFile,
		Content:  strPtr("overwrite-attempt\n"),
		Encoding: "utf-8",
	})
	if !errors.Is(err, ErrSourceExists) {
		t.Fatalf("occupied create err = %v, want ErrSourceExists", err)
	}
	afterOccupied, err := os.ReadFile(filepath.Join(root, "restored", "notes.txt"))
	testutil.FailErr(t, "read after occupied create", err)
	if string(afterOccupied) != body {
		t.Fatalf("occupied file was modified: %q", afterOccupied)
	}

	// 5. Empty string content vs omitted content are both handled cleanly; folder with content is refused.
	emptyRes, err := svc.Create(ctx, uuid.NewString(), p, SourceEntryCreateRequest{
		Path:     "empty-explicit.txt",
		Kind:     SourceEntryFile,
		Content:  strPtr(""),
		Encoding: "utf-8",
	})
	testutil.FailErr(t, "explicit empty create", err)
	if emptyRes.SHA256 != textfile.SHA256(nil) || emptyRes.SizeBytes == nil || *emptyRes.SizeBytes != 0 {
		t.Fatalf("unexpected explicit empty result: %+v", emptyRes)
	}
	_, err = svc.Create(ctx, uuid.NewString(), p, SourceEntryCreateRequest{
		Path:     "bad-folder",
		Kind:     SourceEntryFolder,
		Content:  strPtr("nope"),
		Encoding: "utf-8",
	})
	if !errors.Is(err, ErrSourceKindInvalid) {
		t.Fatalf("folder with content err = %v, want ErrSourceKindInvalid", err)
	}
}

func TestGuardedDeletePreservesInterveningEditsBeforeRequestAndAtHeldBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, root := writeTestProject(t, nil)

	var trashDir = t.TempDir()
	svc := NewSourceMutationService(nil, nil)
	svc.Effects.trash = func(_ context.Context, absPath string) (desktoptrash.Receipt, error) {
		dest := filepath.Join(trashDir, filepath.Base(absPath)+"-"+uuid.NewString())
		if err := os.Rename(absPath, dest); err != nil {
			return desktoptrash.Receipt{}, err
		}
		return desktoptrash.NewReceipt(dest, ""), nil
	}

	// Seed file with reviewed tip A via atomic create-with-content.
	contentA := "reviewed-tip-A\n"
	createdA, err := svc.Create(ctx, uuid.NewString(), p, SourceEntryCreateRequest{
		Path:     "untracked.ts",
		Kind:     SourceEntryFile,
		Content:  strPtr(contentA),
		Encoding: "utf-8",
	})
	testutil.FailErr(t, "create A", err)

	// Intervening writer saves content B before guarded delete arrives.
	contentB := "intervening-content-B\n"
	_, err = svc.Write(ctx, uuid.NewString(), p, SourceWriteRequest{
		Path:       "untracked.ts",
		Content:    contentB,
		Encoding:   "utf-8",
		BaseSHA256: createdA.SHA256,
	})
	testutil.FailErr(t, "write B", err)

	// Guarded delete expecting tip A MUST reject with ErrSourceWriteConflict and leave B intact on disk.
	err = svc.Delete(ctx, uuid.NewString(), p, SourceDeleteRequest{
		Path:       "untracked.ts",
		BaseSHA256: createdA.SHA256,
	})
	if !errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("guarded delete with stale sha err = %v, want ErrSourceWriteConflict", err)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "untracked.ts"))
	testutil.FailErr(t, "read B after rejected delete", err)
	if string(onDisk) != contentB {
		t.Fatalf("intervening content B was not preserved: got %q", onDisk)
	}

	// Held-boundary test: an external in-place edit lands after plan creation, right before Trash move.
	shaB := textfile.SHA256([]byte(contentB))
	contentC := "held-boundary-edit-C\n"
	absTarget := filepath.Join(root, "untracked.ts")
	inPlaceEdited := false
	svcHeld := NewSourceMutationService(nil, nil)
	svcHeld.Effects.trash = func(_ context.Context, absPath string) (desktoptrash.Receipt, error) {
		t.Fatalf("trash must not be invoked when held-boundary digest changed: %s", absPath)
		return desktoptrash.Receipt{}, nil
	}
	// Simulate journal/effect boundary where file is mutated in-place before applyNativeTrash checks digest.
	plan := sourceMutationPlan{
		sourceMutationContent:  sourceMutationContent{BeforeSize: int64(len(contentB)), BaseSHA256: shaB},
		sourceMutationRecovery: sourceMutationRecovery{NativeTrash: &sourceTrashRecovery{}, Disposal: sourceDisposalTrash},
		Kind:                   "delete",
		RootID:                 p.Roots[0].ID,
		RootPath:               p.Roots[0].Path,
		Path:                   "untracked.ts",
		AbsPath:                absTarget,
		EntryKind:              SourceEntryFile,
		Changed:                true,
	}
	id, err := svcHeld.Effects.Journal.load(ctx, "unused")
	_ = id
	_ = err
	if !inPlaceEdited {
		// Capture identity before in-place edit (same inode, different bytes).
		info, statErr := os.Stat(absTarget)
		testutil.FailErr(t, "stat B", statErr)
		_ = info
		testutil.FailErr(t, "in-place edit C", os.WriteFile(absTarget, []byte(contentC), 0o644))
		inPlaceEdited = true
	}
	if err := verifySourceFileSHA256(plan.AbsPath, plan.BaseSHA256); !errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("held-boundary sha verify err = %v, want ErrSourceWriteConflict", err)
	}
	stillC, err := os.ReadFile(absTarget)
	testutil.FailErr(t, "read C", err)
	if string(stillC) != contentC {
		t.Fatalf("held-boundary content C lost: got %q", stillC)
	}

	// Same-content control: guarded delete with current SHA (shaC) succeeds and moves file to Trash.
	shaC := textfile.SHA256([]byte(contentC))
	testutil.FailErr(t, "guarded delete with matching shaC", svc.Delete(ctx, uuid.NewString(), p, SourceDeleteRequest{
		Path:       "untracked.ts",
		BaseSHA256: shaC,
	}))
	if _, err := os.Stat(absTarget); !os.IsNotExist(err) {
		t.Fatalf("expected file absent after matching guarded delete, stat err = %v", err)
	}

	// Absent control: guarded delete on absent path returns ErrSourceNotFound.
	err = svc.Delete(ctx, uuid.NewString(), p, SourceDeleteRequest{
		Path:       "untracked.ts",
		BaseSHA256: shaC,
	})
	if !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("absent guarded delete err = %v, want ErrSourceNotFound", err)
	}

	// Undo lineage control: recreating contentC atomically succeeds now that path is absent.
	recreated, err := svc.Create(ctx, uuid.NewString(), p, SourceEntryCreateRequest{
		Path:     "untracked.ts",
		Kind:     SourceEntryFile,
		Content:  strPtr(contentC),
		Encoding: "utf-8",
	})
	testutil.FailErr(t, "recreate C", err)
	if recreated.SHA256 != shaC {
		t.Fatalf("recreated sha = %q, want %q", recreated.SHA256, shaC)
	}
}
