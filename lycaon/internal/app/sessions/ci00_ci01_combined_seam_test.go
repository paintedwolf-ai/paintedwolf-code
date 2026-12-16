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

type dualStreamSeamFixture struct {
	files          *credentialFiles
	root           string
	ctx            context.Context
	armPubHold     atomic.Bool
	pubEntered     chan struct{}
	releasePub     chan struct{}
	releaseOnce    sync.Once
	holdOnce       sync.Once
	unregBlocker   func()
	mu             sync.Mutex
	records        []credentialStepRecord
	pubWaitEntered chan string
}

func newDualStreamSeamFixture(t *testing.T) *dualStreamSeamFixture {
	t.Helper()
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	envPath := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write initial build env", os.WriteFile(envPath, []byte("TOKEN=det-seam-1111\n"), 0o600))

	f := &dualStreamSeamFixture{
		files:          files,
		root:           root,
		pubEntered:     make(chan struct{}),
		releasePub:     make(chan struct{}),
		pubWaitEntered: make(chan string, 4),
		ctx: observability.WithCallIdentity(t.Context(), observability.CallIdentity{
			SessionID: "sess-det-seam",
			TurnID:    "turn-det-seam",
			AttemptID: "att-det-seam",
			CallID:    "call-det-1",
			Role:      observability.CallRoleCoordinator,
		}),
	}
	// Register a gated credential observer before startCredentialIndex so when
	// phase 3 arms it, NotifyCredential blocks before credentialIndex receives
	// the event while CredentialPublicationAfter remains open.
	t.Cleanup(f.releasePublication)
	f.unregBlocker = repochange.RegisterCredentialObserver(func(_ context.Context, _ repochange.Event) {
		if !f.armPubHold.Load() {
			return
		}
		f.holdOnce.Do(func() {
			close(f.pubEntered)
			<-f.releasePub
		})
	})
	t.Cleanup(f.unregBlocker)

	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	files.index.onStep = func(rec credentialStepRecord) {
		f.mu.Lock()
		f.records = append(f.records, rec)
		f.mu.Unlock()
	}
	files.index.onPubWait = func(stream string) {
		select {
		case f.pubWaitEntered <- stream:
		default:
		}
	}
	f.awaitCall(t, "initial admit", "call-det-1")
	return f
}

func (f *dualStreamSeamFixture) releasePublication() {
	f.releaseOnce.Do(func() { close(f.releasePub) })
}

func (f *dualStreamSeamFixture) awaitCall(t *testing.T, label, callID string) {
	t.Helper()
	testutil.FailErr(t, label, f.files.Await(f.ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: callID, Role: string(observability.CallRoleCoordinator),
	}))
}

func (f *dualStreamSeamFixture) notifyCred() {
	repochange.NotifyCredential(f.ctx, repochange.Event{
		ProjectDir:    f.root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"build/.env"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
}

func (f *dualStreamSeamFixture) notifyShared() {
	repochange.Notify(f.ctx, repochange.Event{
		ProjectDir:    f.root,
		Kind:          repochange.WorktreeChanged,
		Paths:         []string{"README.md"},
		Source:        repochange.SourceWatcher,
		ProducerCause: repochange.CauseWatcherEvent,
	})
}

func (f *dualStreamSeamFixture) exerciseCoincideAndDiverge(t *testing.T) (coincideCred, divergedCred uint64) {
	t.Helper()
	// 1. Align both streams to the same numeric epoch so they explicitly coincide,
	// without writing to disk (avoiding live watcher double-delivery).
	sharedNow := repochange.CurrentEpoch(f.root).Value
	credNow := repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(f.root)).Value
	for credNow < sharedNow {
		f.notifyCred()
		credNow = repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(f.root)).Value
	}
	for sharedNow < credNow {
		f.notifyShared()
		sharedNow = repochange.CurrentEpoch(f.root).Value
	}
	f.awaitCall(t, "settle aligned baseline", "call-det-align")

	coincideShared := repochange.CurrentEpoch(f.root).Value
	coincideCred = repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(f.root)).Value
	if coincideShared != coincideCred {
		t.Fatalf("expected coinciding epoch values, shared=%d cred=%d", coincideShared, coincideCred)
	}

	// Inject one credential delta at the coinciding point.
	f.notifyCred()
	f.awaitCall(t, "await coinciding credential delta", "call-det-coincide")

	// 2. Diverge the shared stream ahead of the credential stream, then inject a
	// credential delta and verify it advances the credential sequence independently.
	for range 3 {
		f.notifyShared()
	}
	f.awaitCall(t, "await shared divergence", "call-det-diverge")
	divergedShared := repochange.CurrentEpoch(f.root).Value
	divergedCred = repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(f.root)).Value
	if divergedShared == divergedCred {
		t.Fatalf("expected diverged epoch sequences, both=%d", divergedShared)
	}

	f.notifyCred()
	f.awaitCall(t, "await diverged credential delta", "call-det-diverge-cred")
	return coincideCred, divergedCred
}

func (f *dualStreamSeamFixture) exerciseHeldPublicationWait(t *testing.T) {
	t.Helper()
	// 3. Hold an in-flight credential publication via the gated credential
	// observer so beginCredentialPublication advances the credential epoch and
	// holds CredentialPublicationAfter until released, proving publication_wait
	// attribution on the separate credential stream.
	f.armPubHold.Store(true)
	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		f.notifyCred()
	}()
	select {
	case <-f.pubEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for credential publication observer entry")
	}

	awaitDone := make(chan error, 1)
	go func() {
		awaitDone <- f.files.Await(f.ctx, tools.CredentialWait{
			ProjectID: "proj-1", SessionID: "sess-det-seam", CallID: "call-det-pubwait", Role: string(observability.CallRoleCoordinator),
		})
	}()
	select {
	case stream := <-f.pubWaitEntered:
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
	f.releasePublication()
	<-pubDone
	f.unregBlocker()
	testutil.FailErr(t, "await held credential publication", <-awaitDone)
}

func (f *dualStreamSeamFixture) exerciseCredentialGap(t *testing.T) (sharedBeforeGap, credBeforeGap uint64) {
	t.Helper()
	// 4. Inject an actual credential gap alongside a shared event and verify the
	// full repair preserves trigger_stream="credential" AND both validation cuts.
	sharedBeforeGap = repochange.CurrentEpoch(f.root).Value
	credBeforeGap = repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(f.root)).Value
	repochange.AdvanceCredentialEpoch(f.root) // unpublished gap on credential stream
	f.notifyCred()
	f.notifyShared()
	f.awaitCall(t, "await gap recovery", "call-det-gap")
	return sharedBeforeGap, credBeforeGap
}

func (f *dualStreamSeamFixture) assertTracedRecords(t *testing.T, coincideCred, divergedCred, sharedBeforeGap, credBeforeGap uint64) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var sawCoincide, sawDiverged, sawPubWait, sawGap bool
	for _, rec := range f.records {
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

func TestCI00CI01DeterministicDualStreamTracingPublicationWaitAndGap(t *testing.T) {
	f := newDualStreamSeamFixture(t)
	coincideCred, divergedCred := f.exerciseCoincideAndDiverge(t)
	f.exerciseHeldPublicationWait(t)
	sharedBeforeGap, credBeforeGap := f.exerciseCredentialGap(t)
	f.assertTracedRecords(t, coincideCred, divergedCred, sharedBeforeGap, credBeforeGap)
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

	credBefore := repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root))
	credEventCh := make(chan repochange.Event, 1)
	unregCredObs := repochange.RegisterCredentialObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) != filepath.Clean(root) {
			return
		}
		fresh := (credBefore.BootID != "" && ev.EpochBootID != "" && ev.EpochBootID != credBefore.BootID) || ev.WorktreeEpoch > credBefore.Value
		if !fresh {
			return
		}
		matched := len(ev.Changes) == 0 && len(ev.Paths) == 0
		for _, ch := range ev.Changes {
			if filepath.ToSlash(ch.Path) == "build/.env" || ch.Path == "." {
				matched = true
				break
			}
		}
		for _, p := range ev.Paths {
			if filepath.ToSlash(p) == "build/.env" || p == "." {
				matched = true
				break
			}
		}
		if matched {
			select {
			case credEventCh <- ev:
			default:
			}
		}
	})
	t.Cleanup(unregCredObs)
	// Real filesystem write ONLY — zero synthetic NotifyCredential calls.
	testutil.FailErr(t, "rotate build env natively", os.WriteFile(envPath, []byte("TOKEN=native-seam-after-2222\n"), 0o600))

	select {
	case <-credEventCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for fresh native boundary rotation event on build/.env (credBefore=%d)", credBefore.Value)
	}
	if repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root)).Value <= credBefore.Value {
		t.Fatalf("native boundary rotation did not advance credential epoch (remained %d)", credBefore.Value)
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
		if rec.Stream == "credential" && rec.TriggerStream == "credential" && rec.EndEpoch > credBefore.Value {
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
