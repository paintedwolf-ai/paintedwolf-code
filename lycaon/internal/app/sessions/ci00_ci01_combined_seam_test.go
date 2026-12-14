package sessions

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCI00CI01DeterministicDualStreamTracingPublicationWaitAndGap(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	envPath := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write initial build env", os.WriteFile(envPath, []byte("TOKEN=det-seam-1111\n"), 0o600))

	// Register a gated credential observer before startCredentialIndex so when
	// step 3 arms it, NotifyCredential blocks before credentialIndex receives
	// the event while CredentialPublicationAfter remains open.
	var (
		armPubHold  atomic.Bool
		pubEntered  = make(chan struct{})
		releasePub  = make(chan struct{})
		releaseOnce sync.Once
		holdOnce    sync.Once
	)
	releasePublication := func() { releaseOnce.Do(func() { close(releasePub) }) }
	t.Cleanup(releasePublication)
	unregBlocker := repochange.RegisterCredentialObserver(func(_ context.Context, _ repochange.Event) {
		if !armPubHold.Load() {
			return
		}
		holdOnce.Do(func() {
			close(pubEntered)
			<-releasePub
		})
	})
	t.Cleanup(unregBlocker)

	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	var (
		mu             sync.Mutex
		records        []credentialStepRecord
		pubWaitEntered = make(chan string, 4)
	)
	files.index.onStep = func(rec credentialStepRecord) {
		mu.Lock()
		records = append(records, rec)
		mu.Unlock()
	}
	files.index.onPubWait = func(stream string) {
		select {
		case pubWaitEntered <- stream:
		default:
		}
	}

	ctx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "sess-det-seam",
		TurnID:    "turn-det-seam",
		AttemptID: "att-det-seam",
		CallID:    "call-det-1",
		Role:      observability.CallRoleCoordinator,
	})
	testutil.FailErr(t, "initial admit", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-1", Role: string(observability.CallRoleCoordinator),
	}))

	// 1. Align both streams to the same numeric epoch so they explicitly coincide,
	// without writing to disk (avoiding live watcher double-delivery).
	sharedNow := repochange.CurrentEpoch(root).Value
	credNow := repochange.CurrentCredentialEpoch(root).Value
	for credNow < sharedNow {
		repochange.NotifyCredential(ctx, repochange.Event{
			ProjectDir:    root,
			Kind:          repochange.WorktreeChanged,
			Paths:         []string{"build/.env"},
			Source:        repochange.SourceWatcher,
			ProducerCause: repochange.CauseWatcherEvent,
		})
		credNow = repochange.CurrentCredentialEpoch(root).Value
	}
	for sharedNow < credNow {
		repochange.Notify(ctx, repochange.Event{
			ProjectDir:    root,
			Kind:          repochange.WorktreeChanged,
			Paths:         []string{"README.md"},
			Source:        repochange.SourceWatcher,
			ProducerCause: repochange.CauseWatcherEvent,
		})
		sharedNow = repochange.CurrentEpoch(root).Value
	}
	testutil.FailErr(t, "settle aligned baseline", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-align", Role: string(observability.CallRoleCoordinator),
	}))

	coincideShared := repochange.CurrentEpoch(root).Value
	coincideCred := repochange.CurrentCredentialEpoch(root).Value
	if coincideShared != coincideCred {
		t.Fatalf("expected coinciding epoch values, shared=%d cred=%d", coincideShared, coincideCred)
	}

	// Inject one credential delta at the coinciding point.
	repochange.NotifyCredential(ctx, repochange.Event{
		ProjectDir:    root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"build/.env"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
	testutil.FailErr(t, "await coinciding credential delta", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-coincide", Role: string(observability.CallRoleCoordinator),
	}))

	// 2. Diverge the shared stream ahead of the credential stream, then inject a
	// credential delta and verify it advances the credential sequence independently.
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
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-diverge", Role: string(observability.CallRoleCoordinator),
	}))
	divergedShared := repochange.CurrentEpoch(root).Value
	divergedCred := repochange.CurrentCredentialEpoch(root).Value
	if divergedShared == divergedCred {
		t.Fatalf("expected diverged epoch sequences, both=%d", divergedShared)
	}

	repochange.NotifyCredential(ctx, repochange.Event{
		ProjectDir:    root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"build/.env"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
	testutil.FailErr(t, "await diverged credential delta", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-diverge-cred", Role: string(observability.CallRoleCoordinator),
	}))

	// 3. Hold an in-flight credential publication via the gated credential
	// observer so beginCredentialPublication advances the credential epoch and
	// holds CredentialPublicationAfter until released, proving publication_wait
	// attribution on the separate credential stream.
	armPubHold.Store(true)
	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		repochange.NotifyCredential(ctx, repochange.Event{
			ProjectDir:    root,
			Kind:          repochange.WorktreeChanged,
			Paths:         []string{"build/.env"},
			Source:        repochange.SourceWatcher,
			ProducerCause: repochange.CauseWatcherEvent,
		})
	}()
	select {
	case <-pubEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for credential publication observer entry")
	}

	awaitDone := make(chan error, 1)
	go func() {
		awaitDone <- files.Await(ctx, tools.CredentialWait{
			ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-pubwait", Role: string(observability.CallRoleCoordinator),
		})
	}()
	select {
	case stream := <-pubWaitEntered:
		if stream != "credential" {
			t.Fatalf("expected credential publication_wait entry, got stream=%q", stream)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for credential_publication_wait entry")
	}
	select {
	case err := <-awaitDone:
		t.Fatalf("Await returned before held credential publication was released: err=%v", err)
	default:
	}
	releasePublication()
	<-pubDone
	unregBlocker()
	testutil.FailErr(t, "await held credential publication", <-awaitDone)

	// 4. Inject an actual credential gap alongside a shared event and verify the
	// full repair preserves trigger_stream="credential" AND both validation cuts.
	sharedBeforeGap := repochange.CurrentEpoch(root).Value
	credBeforeGap := repochange.CurrentCredentialEpoch(root).Value
	repochange.AdvanceCredentialEpoch(root) // unpublished gap on credential stream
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
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-gap", Role: string(observability.CallRoleCoordinator),
	}))

	mu.Lock()
	defer mu.Unlock()
	var sawCoincide, sawDiverged, sawPubWait, sawGap bool
	for _, rec := range records {
		if rec.Stream == "credential" && rec.TriggerStream == "credential" && rec.SelectedScope == scopeDelta {
			if rec.JobSeq == 0 || rec.StepNumber == 0 || rec.ProducerReason == "" {
				t.Fatalf("credential delta missing metadata: %+v", rec)
			}
			if rec.InputEpoch == coincideCred && rec.EndEpoch == coincideCred+1 {
				sawCoincide = true
			}
			if rec.InputEpoch == divergedCred && rec.EndEpoch == divergedCred+1 {
				sawDiverged = true
			}
		}
		if rec.Stream == "credential" && rec.TriggerStream == "credential" && rec.SelectedScope == scopePublicationWait {
			if rec.JobSeq == 0 || rec.StepNumber == 0 || rec.ProducerReason != reasonPublicationWait {
				t.Fatalf("credential publication_wait missing metadata: %+v", rec)
			}
			sawPubWait = true
		}
		if rec.FullFlag && rec.TriggerStream == "credential" && rec.ProducerReason == reasonEpochGap && rec.CoverageCause == "gap" {
			if rec.Stream != "both" || rec.JobSeq == 0 || rec.StepNumber == 0 {
				t.Fatalf("credential gap full repair missing dual-stream metadata: %+v", rec)
			}
			if rec.EndEpoch < sharedBeforeGap || rec.CredEndEpoch <= credBeforeGap || rec.CredInputEpoch != credBeforeGap {
				t.Fatalf("credential gap full repair missing both cuts: shared=%d->%d (before=%d) cred=%d->%d (before=%d)",
					rec.InputEpoch, rec.EndEpoch, sharedBeforeGap, rec.CredInputEpoch, rec.CredEndEpoch, credBeforeGap)
			}
			sawGap = true
		}
	}
	if !sawCoincide {
		t.Fatalf("missing coinciding credential delta (%d->%d)", coincideCred, coincideCred+1)
	}
	if !sawDiverged {
		t.Fatalf("missing diverged credential delta (%d->%d)", divergedCred, divergedCred+1)
	}
	if !sawPubWait {
		t.Fatal("missing credential publication_wait step record")
	}
	if !sawGap {
		t.Fatal("missing credential-gap full repair record with trigger_stream=credential and both cuts")
	}
}

func TestCI00CI01NativeBoundaryRotationTracing(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	envPath := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write initial build env", os.WriteFile(envPath, []byte("TOKEN=native-seam-before-1111\n"), 0o600))

	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	var (
		mu             sync.Mutex
		records        []credentialStepRecord
		pubWaitEntered = make(chan string, 4)
	)
	files.index.onStep = func(rec credentialStepRecord) {
		mu.Lock()
		records = append(records, rec)
		mu.Unlock()
	}
	files.index.onPubWait = func(stream string) {
		select {
		case pubWaitEntered <- stream:
		default:
		}
	}

	ctx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "sess-native-seam",
		TurnID:    "turn-native-seam",
		AttemptID: "att-native-seam",
		CallID:    "call-native-1",
		Role:      observability.CallRoleCoordinator,
	})
	testutil.FailErr(t, "initial admit", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-native-seam", CallID: "call-native-1", Role: string(observability.CallRoleCoordinator),
	}))

	credBefore := repochange.CurrentCredentialEpoch(root).Value
	// Real filesystem write ONLY — zero synthetic NotifyCredential calls.
	testutil.FailErr(t, "rotate build env natively", os.WriteFile(envPath, []byte("TOKEN=native-seam-after-2222\n"), 0o600))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if repochange.CurrentCredentialEpoch(root).Value > credBefore {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if repochange.CurrentCredentialEpoch(root).Value <= credBefore {
		t.Fatalf("native boundary rotation did not advance credential epoch (remained %d)", credBefore)
	}

	testutil.FailErr(t, "await native rotation", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-native-seam", CallID: "call-native-2", Role: string(observability.CallRoleCoordinator),
	}))

	// Verify rotated evidence: new value active, old value retired.
	var sawNewActive, sawOldActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "native-seam-after-2222" && !v.Retired {
			sawNewActive = true
		}
		if v.Secret() == "native-seam-before-1111" && !v.Retired {
			sawOldActive = true
		}
	}
	if !sawNewActive || sawOldActive {
		t.Fatalf("rotated evidence mismatch: sawNewActive=%v sawOldActive=%v", sawNewActive, sawOldActive)
	}

	// Verify traced credential-stream step record.
	mu.Lock()
	defer mu.Unlock()
	var sawCredRecord bool
	for _, rec := range records {
		if rec.Stream == "credential" && rec.TriggerStream == "credential" && rec.EndEpoch > credBefore {
			if rec.JobSeq == 0 || rec.StepNumber == 0 || rec.ProducerReason == "" {
				t.Fatalf("native credential record missing metadata: %+v", rec)
			}
			sawCredRecord = true
		}
	}
	if !sawCredRecord {
		t.Fatal("expected traced credential-stream step record for native boundary rotation")
	}
}
