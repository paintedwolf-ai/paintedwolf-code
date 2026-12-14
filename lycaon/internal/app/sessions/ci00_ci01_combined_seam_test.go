package sessions

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCI00CI01CombinedCredentialStreamTracingAndGap(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	envPath := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write initial build env", os.WriteFile(envPath, []byte("TOKEN=initial-seam-1111\n"), 0o600))

	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	var (
		mu      sync.Mutex
		records []credentialStepRecord
	)
	files.index.onStep = func(rec credentialStepRecord) {
		mu.Lock()
		records = append(records, rec)
		mu.Unlock()
	}

	ctx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "sess-seam",
		TurnID:    "turn-seam",
		AttemptID: "att-seam",
		CallID:    "call-seam-1",
		Role:      observability.CallRoleCoordinator,
	})
	testutil.FailErr(t, "initial admit", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-seam", CallID: "call-seam-1", Role: string(observability.CallRoleCoordinator),
	}))

	// 1. Real boundary rotation on the credential stream when shared and credential
	// epoch numeric values coincide, then diverge via extra shared events.
	testutil.FailErr(t, "rotate build env", os.WriteFile(envPath, []byte("TOKEN=rotated-seam-2222\n"), 0o600))
	repochange.NotifyCredential(ctx, repochange.Event{
		ProjectDir:    root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"build/.env"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
	testutil.FailErr(t, "await boundary rotation (coinciding)", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-seam", CallID: "call-seam-2", Role: string(observability.CallRoleCoordinator),
	}))

	// Advance shared stream multiple times so shared epoch >> credential epoch (diverged).
	for n := 0; n < 3; n++ {
		repochange.Notify(ctx, repochange.Event{
			ProjectDir:    root,
			Kind:          repochange.WorktreeChanged,
			Paths:         []string{"README.md"},
			Source:        repochange.SourceWatcher,
			ProducerCause: repochange.CauseWatcherEvent,
		})
	}
	testutil.FailErr(t, "await shared divergence", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-seam", CallID: "call-seam-2b", Role: string(observability.CallRoleCoordinator),
	}))
	sharedEpochBefore := repochange.CurrentEpoch(root).Value
	credEpochBefore := repochange.CurrentCredentialEpoch(root).Value
	if sharedEpochBefore == credEpochBefore {
		t.Fatalf("expected diverged epoch sequences, both=%d", sharedEpochBefore)
	}

	testutil.FailErr(t, "rotate build env diverged", os.WriteFile(envPath, []byte("TOKEN=rotated-seam-3333\n"), 0o600))
	repochange.NotifyCredential(ctx, repochange.Event{
		ProjectDir:    root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"build/.env"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
	testutil.FailErr(t, "await boundary rotation (diverged)", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-seam", CallID: "call-seam-2c", Role: string(observability.CallRoleCoordinator),
	}))

	mu.Lock()
	var credDeltas []credentialStepRecord
	for _, rec := range records {
		if rec.Stream == "credential" && rec.SelectedScope == scopeDelta {
			if rec.JobSeq == 0 || rec.StepNumber == 0 {
				mu.Unlock()
				t.Fatalf("credential delta missing job/step sequence: %+v", rec)
			}
			if rec.EndEpoch <= rec.InputEpoch || rec.ProducerReason == "" {
				mu.Unlock()
				t.Fatalf("credential delta missing epoch or producer reason: %+v", rec)
			}
			credDeltas = append(credDeltas, rec)
		}
	}
	mu.Unlock()
	if len(credDeltas) < 2 {
		t.Fatalf("expected at least 2 traced credential-stream delta records (coinciding + diverged), got %d", len(credDeltas))
	}
	lastCred := credDeltas[len(credDeltas)-1]
	if lastCred.InputEpoch != credEpochBefore || lastCred.EndEpoch != credEpochBefore+1 {
		t.Fatalf("diverged credential delta used wrong epoch sequence: got %d->%d, want %d->%d (shared=%d)",
			lastCred.InputEpoch, lastCred.EndEpoch, credEpochBefore, credEpochBefore+1, sharedEpochBefore)
	}

	// 2. Actual credential gap alongside shared event sets fullReason=epoch_gap.
	repochange.AdvanceCredentialEpoch(root) // create an unpublished gap on credential stream
	repochange.NotifyCredential(ctx, repochange.Event{
		ProjectDir:    root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"build/.env"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
	repochange.Notify(ctx, repochange.Event{
		ProjectDir:    root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"README.md"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
	testutil.FailErr(t, "await gap recovery", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-seam", CallID: "call-seam-3", Role: string(observability.CallRoleCoordinator),
	}))

	mu.Lock()
	var sawGapRepair bool
	for _, rec := range records {
		if rec.FullFlag && rec.ProducerReason == reasonEpochGap && rec.CoverageCause == "gap" {
			sawGapRepair = true
			if rec.JobSeq == 0 || rec.StepNumber == 0 {
				mu.Unlock()
				t.Fatalf("credential gap repair missing job/step sequence: %+v", rec)
			}
		}
	}
	mu.Unlock()
	if !sawGapRepair {
		t.Fatal("expected full repair step attributed to credential epoch_gap")
	}
}
