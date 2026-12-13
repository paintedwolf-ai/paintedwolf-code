//go:build fieldfixture && darwin

package checkpoint

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/sourceoutage"
)

// The source sits on a soft NFS mount whose transport the fixture cuts; this
// is not a hard-mount cancellation or power-loss test. Checkpoint storage
// stays on local storage.
func TestSourceTransportOutagePreservesCheckpointAndRetry(t *testing.T) {
	volume := sourceoutage.Mount(t, sourceoutage.Soft)
	source := filepath.Join(volume.Dir, "source")
	testutil.FailErr(t, "create network source", os.Mkdir(source, 0o750))
	for i := range 3 {
		testutil.FailErr(t, "seed network source", os.WriteFile(filepath.Join(source, fmt.Sprintf("f%02d.txt", i)), []byte("base\n"), 0640))
	}
	// Darwin can revalidate cached files and then block in flistxattr even
	// on a soft mount. Include a create so the mount's nonegnamecache
	// forces revalidation to reach the unavailable server before writes.
	store, promoter, preview := publishManyChanges(t, source, 4)
	before, err := store.LoadManifest("cp-scale")
	testutil.FailErr(t, "load complete checkpoint", err)
	volume.Stop()
	defer volume.Restore()
	// Require actual filesystem failure before interpreting the application result;
	// an all-cached success is not evidence of outage handling. A preview may still
	// answer from the client's cache; applying a promotion cannot.
	if _, err := os.Stat(filepath.Join(source, "uncached-outage-probe")); err == nil || os.IsNotExist(err) {
		t.Fatalf("source did not report transport failure: %v", err)
	}
	if _, err := promoteAndCommit(t, promoter, ApplyRequest{Preview: preview}); err == nil {
		t.Fatal("promotion accepted unavailable source")
	}
	after, err := store.LoadManifest("cp-scale")
	testutil.FailErr(t, "reopen retained checkpoint during outage", err)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("outage changed published checkpoint")
	}
	volume.Restore()
	if _, err := os.Lstat(filepath.Join(source, "f03.txt")); !os.IsNotExist(err) {
		t.Fatalf("failed promotion created a file or left the source unreadable: %v", err)
	}
	for i := range 3 {
		body, err := os.ReadFile(filepath.Join(source, fmt.Sprintf("f%02d.txt", i)))
		testutil.FailErr(t, "read source after failed promotion", err)
		if string(body) != "base\n" {
			t.Fatalf("failed promotion changed source: %q", body)
		}
	}
	preview, err = promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-scale"})
	testutil.FailErr(t, "renew preview after reconnect", err)
	_, err = promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
	testutil.FailErr(t, "retry retained checkpoint", err)
	for i := range 4 {
		body, err := os.ReadFile(filepath.Join(source, fmt.Sprintf("f%02d.txt", i)))
		testutil.FailErr(t, "read promoted source", err)
		if string(body) != "worker\n" {
			t.Fatalf("retry lost checkpoint content: %q", body)
		}
	}
}

// A hard mount holds the preview inside the kernel until the transport
// returns; the preview then completes from the same retained checkpoint.
func TestHardSourceTransportResumesWithoutLosingCheckpoint(t *testing.T) {
	volume := sourceoutage.Mount(t, sourceoutage.Hard)
	source := filepath.Join(volume.Dir, "source")
	testutil.FailErr(t, "create hard-mounted source", os.Mkdir(source, 0o750))
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(source, "f00.txt"), []byte("base\n"), 0640))
	store, promoter, _ := publishManyChanges(t, source, 1)
	before, err := store.LoadManifest("cp-scale")
	testutil.FailErr(t, "load checkpoint before outage", err)
	var preview *PromotionPreview
	assertHeldCheckpoint(t, volume, store, before, func() error {
		var previewErr error
		preview, previewErr = promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-scale"})
		return previewErr
	})
	body, err := os.ReadFile(filepath.Join(source, "f00.txt"))
	testutil.FailErr(t, "read original source", err)
	if string(body) != "base\n" {
		t.Fatalf("preview mutated source: %q", body)
	}
	// An existing file can be served from cache until the transaction
	// captures its metadata. Hold the transport again through apply.
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "promotion"})
	testutil.FailErr(t, "begin promotion", err)
	assertHeldCheckpoint(t, volume, store, before, func() error {
		_, applyErr := txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
		return applyErr
	})
	testutil.FailErr(t, "commit after hard-mount recovery", txn.Commit())
	record, found, err := store.LoadPromotionRecord("tx-cp-scale")
	testutil.FailErr(t, "read committed promotion", err)
	if !found || record.State != PromotionStateApplied || len(record.AppliedPaths) != 1 {
		t.Fatalf("committed promotion found=%v record=%+v", found, record)
	}
	body, err = os.ReadFile(filepath.Join(source, "f00.txt"))
	testutil.FailErr(t, "read promoted source", err)
	if string(body) != "worker\n" {
		t.Fatalf("recovery lost checkpoint bytes: %q", body)
	}
}

func assertHeldCheckpoint(t *testing.T, volume *sourceoutage.Volume, store *Store, before Manifest, operation func() error) {
	t.Helper()
	volume.Stop()
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = operation()
	}()
	defer func() {
		volume.Restore()
		<-done
		testutil.FailErr(t, "resume after hard-mount recovery", err)
	}()
	select {
	case <-volume.HeldCall():
	case <-done:
		t.Fatalf("operation completed before a source call was held: %v", err)
	}
	after, readErr := store.LoadManifest(before.CheckpointID)
	testutil.FailErr(t, "read retained checkpoint while source waits", readErr)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("waiting operation changed checkpoint")
	}
	if _, found, readErr := store.LoadPromotionRecord("tx-" + before.CheckpointID); readErr != nil || found {
		t.Fatalf("waiting promotion record found=%v err=%v", found, readErr)
	}
	select {
	case <-done:
		t.Fatalf("operation completed while its source call was held: %v", err)
	default:
	}
}
