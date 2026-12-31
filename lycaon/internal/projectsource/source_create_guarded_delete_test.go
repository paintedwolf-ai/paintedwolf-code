package projectsource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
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
	if !errors.Is(err, ErrSourceMutationConflict) {
		t.Fatalf("conflicting replay err = %v, want ErrSourceMutationConflict", err)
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

	// 5. Empty string content vs omitted content are distinguished in replay identity; folder with content is refused.
	emptyOpID := uuid.NewString()
	emptyRes, err := svc.Create(ctx, emptyOpID, p, SourceEntryCreateRequest{
		Path:     "empty-explicit.txt",
		Kind:     SourceEntryFile,
		Content:  strPtr(""),
		Encoding: "utf-8",
	})
	testutil.FailErr(t, "explicit empty create", err)
	if emptyRes.SHA256 != textfile.SHA256(nil) || emptyRes.SizeBytes == nil || *emptyRes.SizeBytes != 0 {
		t.Fatalf("unexpected explicit empty result: %+v", emptyRes)
	}
	// Replaying explicit empty opID with omitted content (nil) must conflict.
	if _, err := svc.Create(ctx, emptyOpID, p, SourceEntryCreateRequest{
		Path: "empty-explicit.txt",
		Kind: SourceEntryFile,
	}); !errors.Is(err, ErrSourceMutationConflict) {
		t.Fatalf("explicit empty vs omitted replay err = %v, want ErrSourceMutationConflict", err)
	}
	// Omitted-content create preserves legacy digest compatibility.
	legacyOpID := uuid.NewString()
	legacyRes, err := svc.Create(ctx, legacyOpID, p, SourceEntryCreateRequest{
		Path: "legacy-empty.txt",
		Kind: SourceEntryFile,
	})
	testutil.FailErr(t, "legacy omitted-content create", err)
	if legacyRes.Path != "legacy-empty.txt" {
		t.Fatalf("legacy path = %q", legacyRes.Path)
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
	contentB := "intervening-edit-BB!\n"
	_, err = svc.Write(ctx, uuid.NewString(), p, SourceWriteRequest{
		Path:       "untracked.ts",
		Content:    contentB,
		Encoding:   "utf-8",
		BaseSHA256: createdA.SHA256,
	})
	testutil.FailErr(t, "write B", err)

	// Guarded delete expecting tip A MUST reject with ErrSourceWriteConflict before entering the effect boundary.
	precheckCtx := WithSourceEffect(ctx, func() error {
		t.Fatal("stale guarded delete must reject before entering startSourceEffect")
		return nil
	})
	err = svc.Delete(precheckCtx, uuid.NewString(), p, SourceDeleteRequest{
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

	// Held-boundary test: an equal-length external in-place edit lands at the actual startSourceEffect
	// mutation boundary inside svc.Delete (after planning and before Trash move).
	shaB := textfile.SHA256([]byte(contentB))
	contentC := "held-boundary-ed-CC!\n"
	if len(contentB) != len(contentC) {
		t.Fatalf("test invariant: contentB (%d) and contentC (%d) must have equal length", len(contentB), len(contentC))
	}
	absTarget := filepath.Join(root, "untracked.ts")
	svcHeld := NewSourceMutationService(nil, nil)
	svcHeld.Effects.trash = func(_ context.Context, absPath string) (desktoptrash.Receipt, error) {
		t.Fatalf("trash must not be invoked when held-boundary digest changed: %s", absPath)
		return desktoptrash.Receipt{}, nil
	}
	heldCtx := WithSourceEffect(ctx, func() error {
		return os.WriteFile(absTarget, []byte(contentC), 0o644)
	})
	err = svcHeld.Delete(heldCtx, uuid.NewString(), p, SourceDeleteRequest{
		Path:       "untracked.ts",
		BaseSHA256: shaB,
	})
	if !errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("held-boundary svc.Delete err = %v, want ErrSourceWriteConflict", err)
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

func TestGuardedDeleteReturnsFileSavedDuringTheMove(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		occupied bool
	}{
		{"path still free", false},
		{"path taken again", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			service, p, root, _ := sourceMutationFixture(t)
			path, trash := filepath.Join(root, "note.txt"), filepath.Join(t.TempDir(), "note.txt")
			testutil.FailErr(t, "seed reviewed file", os.WriteFile(path, []byte("reviewed"), 0o600))
			service.Effects.SetTrashMover(func(context.Context, string) (desktoptrash.Receipt, error) {
				testutil.FailErr(t, "save during the move", os.WriteFile(path, []byte("saved late"), 0o600))
				receipt, err := testTrashRelocate(path, trash)
				if tc.occupied {
					testutil.FailErr(t, "create new file", os.WriteFile(path, []byte("new file"), 0o600))
				}
				return receipt, err
			})
			err := service.Delete(t.Context(), uuid.NewString(), p, SourceDeleteRequest{
				RootID: p.Roots[0].ID, Path: "note.txt", BaseSHA256: textfile.SHA256([]byte("reviewed"))})
			if !errors.Is(err, ErrSourceWriteConflict) {
				t.Fatalf("delete error = %v, want ErrSourceWriteConflict", err)
			}
			history, err := service.History.State(t.Context(), p.ID)
			testutil.FailErr(t, "read history", err)
			if tc.occupied {
				assertSourceHistoryFile(t, root, "note.txt", "new file")
				assertSourceHistoryFile(t, filepath.Dir(trash), "note.txt", "saved late")
				return
			}
			assertSourceHistoryFile(t, root, "note.txt", "saved late")
			if _, err := os.Lstat(trash); !os.IsNotExist(err) || history.Undo != nil {
				t.Fatalf("returned file left trash=%v undo=%+v", err, history.Undo)
			}
		})
	}
}

// A deletion whose file changed during the move gives it back. Stopping at any
// step of that return must end with the file at its path or in Trash, and with
// a history that says the same.
func TestInterruptedReturnOfAChangedFileIsFinished(t *testing.T) {
	const saved = "saved late"
	stops := []struct {
		name     string
		atReturn func(finish func() error) // interrupts the move back
		arrange  func(t *testing.T, row *sourceMutationRow, path string)
		want     string
		deleted  bool
	}{
		{name: "before the return is recorded", arrange: func(_ *testing.T, row *sourceMutationRow, _ string) {
			row.Plan.NativeTrash.Returning = false
		}, deleted: true},
		{name: "before the file moves back", want: saved},
		{name: "after the file moved back", atReturn: func(finish func() error) { _ = finish() }, want: saved},
		{name: "after a later save replaced the returned file", atReturn: func(finish func() error) { _ = finish() },
			arrange: func(t *testing.T, _ *sourceMutationRow, path string) {
				testutil.FailErr(t, "write newer file", os.WriteFile(path+".new", []byte("newer"), 0o600))
				testutil.FailErr(t, "save newer file", os.Rename(path+".new", path))
			}, want: "newer"},
		{name: "before the return, path taken again", arrange: func(t *testing.T, _ *sourceMutationRow, path string) {
			testutil.FailErr(t, "take the path", os.WriteFile(path, []byte("new file"), 0o600))
		}, want: "new file", deleted: true},
	}
	for _, area := range []string{"system Trash", "recovery area"} {
		for _, stop := range stops {
			t.Run(area+"/"+stop.name, func(t *testing.T) {
				service, p, root, _ := sourceMutationFixture(t)
				path := filepath.Join(root, "note.txt")
				testutil.FailErr(t, "seed reviewed file", os.WriteFile(path, []byte("reviewed"), 0o600))
				stopped := errors.New("fixture stop")
				interrupt := func(finish func() error) error {
					if stop.atReturn != nil {
						stop.atReturn(finish)
					}
					panic(stopped)
				}
				func() {
					defer func() {
						if got := recover(); got != stopped { //nolint:errorlint // The panic value itself identifies the stop.
							t.Fatalf("return was not interrupted: %v", got)
						}
					}()
					if area == "system Trash" {
						trash := filepath.Join(t.TempDir(), "note.txt")
						service.Effects.SetTrashMover(func(context.Context, string) (desktoptrash.Receipt, error) {
							testutil.FailErr(t, "write late save", os.WriteFile(path+".new", []byte(saved), 0o600))
							testutil.FailErr(t, "save during the move", os.Rename(path+".new", path))
							return testTrashRelocate(path, trash)
						})
						service.Effects.trashRestore = func(ctx context.Context, receipt desktoptrash.Receipt, to fseffect.Location, relocate func(fseffect.Location, fseffect.Location, string) error) error {
							return interrupt(func() error { return desktoptrash.RestoreWith(ctx, receipt, to, relocate) })
						}
						_ = service.Delete(t.Context(), uuid.NewString(), p, SourceDeleteRequest{RootID: p.Roots[0].ID, Path: "note.txt", BaseSHA256: textfile.SHA256([]byte("reviewed"))})
						return
					}
					service.Effects.relocate = func(from, to fseffect.Location, expected string) error {
						if from.Root != root {
							return interrupt(func() error { return fseffect.RelocateGuarded(from, to, expected) })
						}
						testutil.FailErr(t, "save during the move", os.WriteFile(path, []byte(saved), 0o600))
						return fseffect.RelocateGuarded(from, to, expected)
					}
					_, _ = service.RemoveEntry(t.Context(), agentRemoval(t, p, "note.txt", ""))
				}()
				pending, err := service.Journal.pending(t.Context())
				testutil.FailErr(t, "read interrupted deletion", err)
				if len(pending) != 1 {
					t.Fatalf("interrupted deletion left %d intents", len(pending))
				}
				row := pending[0]
				if stop.arrange != nil {
					stop.arrange(t, row, path)
					testutil.FailErr(t, "persist the stop", service.Journal.update(t.Context(), row))
				}
				restarted := NewSourceMutationService(service.Journal.db, service.settlement.recorder.(*sourceledger.Store))
				installTestTrash(t, restarted)
				testutil.FailErr(t, "recover", restarted.Recover(t.Context()))
				settled, _, err := restarted.Journal.load(t.Context(), row.ID)
				testutil.FailErr(t, "load settled deletion", err)
				history, err := restarted.History.State(t.Context(), p.ID)
				testutil.FailErr(t, "read history", err)
				if stop.want != "" {
					assertSourceHistoryFile(t, root, "note.txt", stop.want)
				}
				if !stop.deleted {
					if settled.Status != SourceMutationFailed || history.Undo != nil {
						t.Fatalf("returned file settled as %s (%s), undo=%+v", settled.Status, settled.Error, history.Undo)
					}
					return
				}
				if settled.Status != SourceMutationCommitted || history.Undo == nil {
					t.Fatalf("file kept in Trash settled as %s (%s), undo=%+v", settled.Status, settled.Error, history.Undo)
				}
				if stop.want != "" {
					testutil.FailErr(t, "free the path", os.Remove(path))
				}
				undoHistoryHead(t, restarted, p, row.ID)
				assertSourceHistoryFile(t, root, "note.txt", saved)
			})
		}
	}
}
