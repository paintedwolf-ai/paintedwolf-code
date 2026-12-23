package scratchexport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPublishAndRecoverSyncAfterRenameRetainCustodyAndQuota(t *testing.T) {
	t.Parallel()

	payload := []byte("synthetic-export-payload-sync-custody\n")

	t.Run("publish_sync_after_rename_preserves_custody_and_quota", func(t *testing.T) {
		t.Parallel()
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		quota := NewSessionQuota(1024)
		outcomes := &faultyFileOutcomes{FileOutcomes: FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return hostMetaRoot, nil }}}
		pub := &Publisher{
			Quota:    quota,
			Outcomes: outcomes,
			relocateDest: func(from, to fseffect.Location, expected string) error {
				if err := fseffect.RelocateGuardedExistingParent(from, to, expected); err != nil {
					return err
				}
				return syscall.EIO // simulate fsync error AFTER rename already succeeded
			},
		}

		_, err := pub.Publish(t.Context(), PublishRequest{
			SessionID:              "sess-sync-pub",
			InvocationID:           "inv-sync-pub",
			ScratchRoot:            scratchRoot,
			HostMetaRoot:           hostMetaRoot,
			Destination:            "@scratch/synced.txt",
			ConfiguredSpillCeiling: 1024,
			Origin:                 OriginInput{Custody: CustodyExternal, ExternalUntrusted: true, SourceURLs: []string{"https://example.invalid/sync-custody"}},
			Frame: func(int64) (FramedPayload, error) {
				return FramedPayload{Format: FormatText, Bytes: payload, Complete: true}, nil
			},
		})
		if err == nil {
			t.Fatal("expected sync-after-rename failure")
		}
		// Destination file is visible on disk and MUST NOT be unlinked.
		gotBytes, readErr := os.ReadFile(filepath.Join(scratchRoot, "synced.txt"))
		testutil.FailErr(t, "visible destination after sync error", readErr)
		if string(gotBytes) != string(payload) {
			t.Fatalf("visible destination bytes = %q, want %q", gotBytes, payload)
		}
		// Conservative provenance MUST be durably recorded for the visible destination.
		rec, found, loadErr := (ProvenanceStore{}).Load(hostMetaRoot, "sess-sync-pub", "synced.txt")
		testutil.FailErr(t, "load provenance", loadErr)
		if !found || !rec.ExternalUntrusted || rec.ExactMappingValid {
			t.Fatalf("expected conservative external provenance after sync-after-rename, got found=%t rec=%+v", found, rec)
		}
		// Quota MUST remain charged/held for the visible bytes (not released!).
		avail, availErr := quota.Available(t.Context(), "sess-sync-pub")
		testutil.FailErr(t, "quota available", availErr)
		if avail > 1024-int64(len(payload)) {
			t.Fatalf("quota released despite visible destination: avail=%d, want <= %d", avail, 1024-int64(len(payload)))
		}
		// Recovery reconciles cleanly without unlinking the visible destination.
		rep, recErr := pub.Recover(t.Context(), hostMetaRoot, scratchRoot, "sess-sync-pub")
		testutil.FailErr(t, "recover after sync-after-rename", recErr)
		if len(rep.RejectedOrphans) != 0 {
			t.Fatalf("unexpected rejected orphans: %+v", rep)
		}
		if _, statErr := os.Stat(filepath.Join(scratchRoot, "synced.txt")); statErr != nil {
			t.Fatalf("recovery removed visible destination: %v", statErr)
		}
	})

	t.Run("recover_ready_sync_after_rename_preserves_custody_and_quota", func(t *testing.T) {
		t.Parallel()
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		quota := NewSessionQuota(1024)
		outcomes := &faultyFileOutcomes{FileOutcomes: FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return hostMetaRoot, nil }}}
		pub := &Publisher{
			Quota:    quota,
			Outcomes: outcomes,
			faultHook: func(stage string) error {
				if stage == "after_ready_intent" {
					return errors.New("crash before rename")
				}
				return nil
			},
		}
		_, _ = pub.Publish(t.Context(), PublishRequest{
			SessionID:              "sess-sync-rec",
			InvocationID:           "inv-sync-rec",
			ScratchRoot:            scratchRoot,
			HostMetaRoot:           hostMetaRoot,
			Destination:            "@scratch/recovered.txt",
			ConfiguredSpillCeiling: 1024,
			Origin:                 OriginInput{Custody: CustodyExternal, ExternalUntrusted: true},
			Frame: func(int64) (FramedPayload, error) {
				return FramedPayload{Format: FormatText, Bytes: payload, Complete: true}, nil
			},
		})

		pub.faultHook = nil
		pub.relocateDest = func(from, to fseffect.Location, expected string) error {
			if err := fseffect.RelocateGuardedExistingParent(from, to, expected); err != nil {
				return err
			}
			return syscall.EIO
		}
		_, recErr := pub.Recover(t.Context(), hostMetaRoot, scratchRoot, "sess-sync-rec")
		testutil.FailErr(t, "recover ready with sync-after-rename error", recErr)

		rec, found, loadErr := (ProvenanceStore{}).Load(hostMetaRoot, "sess-sync-rec", "recovered.txt")
		testutil.FailErr(t, "load recovered provenance", loadErr)
		if !found || !rec.ExternalUntrusted || rec.ExactMappingValid {
			t.Fatalf("expected conservative provenance on recovered sync-after-rename, got found=%t rec=%+v", found, rec)
		}
		avail, availErr := quota.Available(t.Context(), "sess-sync-rec")
		testutil.FailErr(t, "quota available after recovery", availErr)
		if avail > 1024-int64(len(payload)) {
			t.Fatalf("quota released after recovery sync-after-rename: avail=%d, want <= %d", avail, 1024-int64(len(payload)))
		}
	})

	t.Run("pre_rename_failure_never_claims_unrelated_destination", func(t *testing.T) {
		t.Parallel()
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		quota := NewSessionQuota(1024)
		unrelated := []byte("existing-unrelated-user-file\n")
		pub := &Publisher{
			Quota:    quota,
			Outcomes: &FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return hostMetaRoot, nil }},
			relocateDest: func(_, to fseffect.Location, _ string) error {
				// Simulate concurrent unrelated file appearing at destination before rename.
				_ = os.WriteFile(filepath.Join(to.Root, to.Rel), unrelated, 0o600)
				return syscall.EEXIST
			},
		}
		_, err := pub.Publish(t.Context(), PublishRequest{
			SessionID:              "sess-unrelated",
			InvocationID:           "inv-unrelated",
			ScratchRoot:            scratchRoot,
			HostMetaRoot:           hostMetaRoot,
			Destination:            "@scratch/taken.txt",
			ConfiguredSpillCeiling: 1024,
			Origin:                 OriginInput{Custody: CustodyExternal, ExternalUntrusted: true},
			Frame: func(int64) (FramedPayload, error) {
				return FramedPayload{Format: FormatText, Bytes: payload, Complete: true}, nil
			},
		})
		if err == nil {
			t.Fatal("expected destination-exists error")
		}
		got, readErr := os.ReadFile(filepath.Join(scratchRoot, "taken.txt"))
		testutil.FailErr(t, "read unrelated destination", readErr)
		if string(got) != string(unrelated) {
			t.Fatalf("unrelated destination modified: got %q, want %q", got, unrelated)
		}
		_, found, loadErr := (ProvenanceStore{}).Load(hostMetaRoot, "sess-unrelated", "taken.txt")
		testutil.FailErr(t, "load provenance for unrelated file", loadErr)
		if found {
			t.Fatal("unrelated pre-existing destination must NOT receive provenance from failed publish")
		}
	})
}

func TestDestinationPlatformEscapesAndEffectIdentity(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"@scratch/report.txt:ads",
		"@scratch/sub:stream/out.txt",
		"@scratch/trailing-dot.",
		"@scratch/trailing-space ",
		"@scratch/dir./out.txt",
		"@scratch/dir /out.txt",
		"@scratch/a/../b.txt",
		`@scratch/a\b.txt`,
		"C:out.txt",
	} {
		if _, err := scratch.NormalizeDestination(bad); err == nil {
			t.Errorf("NormalizeDestination(%q) succeeded, want rejection", bad)
		}
		if _, err := scratch.BuildDestinationEffect("search", bad); err == nil {
			t.Errorf("BuildDestinationEffect(%q) succeeded, want rejection", bad)
		}
	}

	effA, err := scratch.BuildDestinationEffect("search", "@scratch/reports/out.json")
	testutil.FailErr(t, "build effect A", err)
	effB, err := scratch.BuildDestinationEffect("search", "reports/out.json")
	testutil.FailErr(t, "build effect B", err)
	if effA.NormalizedPath != "@scratch/reports/out.json" || effA.RelPath != "reports/out.json" {
		t.Fatalf("unexpected effect A: %+v", effA)
	}
	if effA.BatchConflictKey != effB.BatchConflictKey || effA.GrantIdentity != effB.GrantIdentity {
		t.Fatalf("equivalent destinations diverged: A=%+v B=%+v", effA, effB)
	}
	effDistinct, err := scratch.BuildDestinationEffect("search", "@scratch/reports/other.json")
	testutil.FailErr(t, "build distinct effect", err)
	if effA.BatchConflictKey == effDistinct.BatchConflictKey || effA.GrantIdentity == effDistinct.GrantIdentity {
		t.Fatalf("distinct destinations collided: A=%+v distinct=%+v", effA, effDistinct)
	}
}
