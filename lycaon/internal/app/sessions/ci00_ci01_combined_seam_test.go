package sessions

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type dualStreamSeamFixture struct {
	files        *credentialFiles
	root         string
	ctx          context.Context
	armPubHold   atomic.Bool
	pubEntered   chan struct{}
	releasePub   chan struct{}
	releaseOnce  sync.Once
	holdOnce     sync.Once
	unregBlocker func()
	mu           sync.Mutex
	records      []credentialStepRecord
	logs         *ci01LogCapture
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
		files:      files,
		root:       root,
		pubEntered: make(chan struct{}),
		releasePub: make(chan struct{}),
		logs:       captureRedactedLogs(t),
		ctx: observability.WithCallIdentity(t.Context(), observability.CallIdentity{
			SessionID: "sess-det-seam",
			TurnID:    "turn-det-seam",
			AttemptID: "att-det-seam",
			CallID:    "call-det-1",
			Role:      observability.CallRoleCoordinator,
		}),
	}
	// The gated credential observer registers before the index's, so once
	// armed it holds a watcher-delivered publication before the index sees it.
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
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		f.mu.Lock()
		f.records = append(f.records, rec)
		f.mu.Unlock()
	})
	f.awaitCall(t, "initial admit", "call-det-1")
	return f
}

func (f *dualStreamSeamFixture) releasePublication() {
	f.releaseOnce.Do(func() { close(f.releasePub) })
}

func (f *dualStreamSeamFixture) awaitCall(t *testing.T, label, callID string) {
	t.Helper()
	testutil.FailErr(t, label, f.files.Await(withCallID(f.ctx, callID), tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-det-seam", Role: observability.CallRoleCoordinator,
	}))
}

func (f *dualStreamSeamFixture) exerciseHeldPublicationWait(t *testing.T) {
	t.Helper()
	// A boundary write publishes on the credential stream; holding that
	// publication must attribute the wait to the credential stream.
	f.armPubHold.Store(true)
	testutil.FailErr(t, "rotate build env", os.WriteFile(filepath.Join(f.root, "build", ".env"), []byte("TOKEN=det-seam-2222\n"), 0o600))
	testutil.AwaitClosed(t, "credential publication observer entry", f.pubEntered)

	awaitDone := make(chan error, 1)
	go func() {
		awaitDone <- f.files.Await(withCallID(f.ctx, "call-det-pubwait"), tools.CredentialWait{
			ProjectID: "proj-1", SessionID: "sess-det-seam", Role: observability.CallRoleCoordinator,
		})
	}()
	entered := f.logs.awaitPhase(t, "credential publication wait entry", observability.PhaseCredentialPublicationWait, observability.PhaseStateEntered, nil)
	if entered["stream"] != "credential" {
		t.Fatalf("expected credential publication_wait entry, got stream=%v", entered["stream"])
	}
	select {
	case err := <-awaitDone:
		t.Fatalf("Await returned before held credential publication was released: err=%v", err)
	default:
	}
	f.releasePublication()
	f.unregBlocker()
	testutil.FailErr(t, "await held credential publication", <-awaitDone)
}

func (f *dualStreamSeamFixture) assertPublicationWaitRecord(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range f.records {
		if rec.Stream == "credential" && rec.TriggerStream == "credential" && rec.SelectedScope == scopePublicationWait {
			if rec.JobSeq == 0 || rec.StepNumber == 0 || rec.ProducerReason != reasonPublicationWait {
				t.Fatalf("credential publication_wait missing metadata: %+v", rec)
			}
			return
		}
	}
	t.Fatal("missing credential publication_wait step record")
}

func TestCI00CI01CredentialPublicationWaitTracing(t *testing.T) {
	f := newDualStreamSeamFixture(t)
	f.exerciseHeldPublicationWait(t)
	f.assertPublicationWaitRecord(t)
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
		mu      sync.Mutex
		records []credentialStepRecord
	)
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		mu.Lock()
		records = append(records, rec)
		mu.Unlock()
	})

	ctx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "sess-native-seam",
		TurnID:    "turn-native-seam",
		AttemptID: "att-native-seam",
		CallID:    "call-native-1",
		Role:      observability.CallRoleCoordinator,
	})
	testutil.FailErr(t, "initial admit", files.Await(ctx, tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-native-seam", Role: observability.CallRoleCoordinator,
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
	testutil.FailErr(t, "rotate build env natively", os.WriteFile(envPath, []byte("TOKEN=native-seam-after-2222\n"), 0o600))

	testutil.Receive(t, "fresh native boundary rotation event on build/.env", credEventCh)
	if repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root)).Value <= credBefore.Value {
		t.Fatalf("native boundary rotation did not advance credential epoch (remained %d)", credBefore.Value)
	}

	testutil.FailErr(t, "await native rotation", files.Await(withCallID(ctx, "call-native-2"), tools.CredentialWait{
		ProjectID: "proj-1", SessionID: "sess-native-seam", Role: observability.CallRoleCoordinator,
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
