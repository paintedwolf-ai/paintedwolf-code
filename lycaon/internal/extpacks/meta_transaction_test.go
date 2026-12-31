package extpacks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func prepareMetaTransactionFixture(t *testing.T, previous bool) (*metaRootTransaction, string, string, string) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	source := t.TempDir()
	testutil.FailErr(t, "write source meta", os.WriteFile(filepath.Join(source, MetaPackFileName), []byte(
		"manifest_version: 1\nid: acme/kit\nname: Kit\nversion: 1.0.0\ncompatibility:\n  extension_api: ^1.0.0\nmembers:\n  - acme/member\nconflicts_with: []\nextends: []\n",
	), 0o600))
	target, err := CachedMetaPackDir("acme/kit")
	testutil.FailErr(t, "target", err)
	if previous {
		testutil.FailErr(t, "mkdir previous target", os.MkdirAll(target, 0o700))
		testutil.FailErr(t, "write previous meta", os.WriteFile(filepath.Join(target, MetaPackFileName), []byte("previous\n"), 0o600))
	}
	transaction, err := prepareMetaRootTransaction(source, target, PackKindPath, MetaPackMetadata{
		MetaPackID: "acme/kit", Version: "1.0.0", Kind: PackKindPath,
	})
	testutil.FailErr(t, "prepare transaction", err)
	desiredPath := filepath.Join(t.TempDir(), "extensions.yaml")
	lockPath := filepath.Join(filepath.Dir(desiredPath), "extensions.lock.yaml")
	testutil.FailErr(t, "bind transaction", transaction.bind(desiredPath, lockPath, []byte("next desired\n"), []byte("next lock\n")))
	return transaction, target, desiredPath, lockPath
}

func TestRecoverMetaPackTransactionRollsBackWithoutSelectingState(t *testing.T) {
	transaction, target, _, _ := prepareMetaTransactionFixture(t, true)
	testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
	testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))

	data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
	testutil.FailErr(t, "read restored meta", err)
	if string(data) != "previous\n" {
		t.Fatalf("restored meta = %q", data)
	}
	if _, err := os.Stat(transaction.Directory); !os.IsNotExist(err) {
		t.Fatalf("transaction directory survives rollback: %v", err)
	}
}

func TestRecoverMetaPackTransactionFinalizesSelectingState(t *testing.T) {
	t.Run("desired-only-match-rolls-back", func(t *testing.T) {
		transaction, target, desiredPath, lockPath := prepareMetaTransactionFixture(t, true)
		testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
		testutil.FailErr(t, "write matching desired", os.WriteFile(desiredPath, []byte("next desired\n"), 0o600))
		testutil.FailErr(t, "write mismatched lock", os.WriteFile(lockPath, []byte("stale lock\n"), 0o600))
		testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))

		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read restored meta", err)
		if string(data) != "previous\n" {
			t.Fatalf("mismatched lock was finalized instead of rolled back: %q", data)
		}
	})

	t.Run("lock-only-match-rolls-back", func(t *testing.T) {
		transaction, target, desiredPath, lockPath := prepareMetaTransactionFixture(t, true)
		testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
		testutil.FailErr(t, "write mismatched desired", os.WriteFile(desiredPath, []byte("stale desired\n"), 0o600))
		testutil.FailErr(t, "write matching lock", os.WriteFile(lockPath, []byte("next lock\n"), 0o600))
		testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))

		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read restored meta", err)
		if string(data) != "previous\n" {
			t.Fatalf("mismatched desired was finalized instead of rolled back: %q", data)
		}
	})

	t.Run("both-match-finalizes", func(t *testing.T) {
		transaction, target, desiredPath, lockPath := prepareMetaTransactionFixture(t, true)
		testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
		testutil.FailErr(t, "write desired", os.WriteFile(desiredPath, []byte("next desired\n"), 0o600))
		testutil.FailErr(t, "write lock", os.WriteFile(lockPath, []byte("next lock\n"), 0o600))
		testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))

		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read committed meta", err)
		if string(data) == "previous\n" {
			t.Fatal("published meta was rolled back despite matching selecting state")
		}
		if _, err := os.Stat(transaction.Directory); !os.IsNotExist(err) {
			t.Fatalf("transaction directory survives finalize: %v", err)
		}
	})
}

func TestMetaRootTransactionSecondRollbackPreservesRestoredSuite(t *testing.T) {
	t.Run("explicit-second-rollback", func(t *testing.T) {
		transaction, target, _, _ := prepareMetaTransactionFixture(t, true)
		testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
		testutil.FailErr(t, "first rollback", transaction.rollback(t.Context()))
		testutil.FailErr(t, "second rollback", transaction.rollback(t.Context()))

		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read restored meta after second rollback", err)
		if string(data) != "previous\n" {
			t.Fatalf("restored meta = %q, want previous\\n", data)
		}
	})

	t.Run("publish-marker-failure-then-rollback", func(t *testing.T) {
		transaction, target, _, _ := prepareMetaTransactionFixture(t, true)
		markerPath := filepath.Join(transaction.Directory, metaTransactionMarker)
		origSync := syncMetaTransactionDir
		syncMetaTransactionDir = func(dir string) error {
			// Replace marker with directory right before writeMarker runs inside publish.
			_ = os.Remove(markerPath)
			_ = os.Mkdir(markerPath, 0o700)
			return origSync(dir)
		}
		t.Cleanup(func() { syncMetaTransactionDir = origSync })

		if err := transaction.publish(t.Context()); err == nil {
			t.Fatal("expected publish to fail when marker path is a directory")
		}
		testutil.FailErr(t, "follow-up rollback", transaction.rollback(t.Context()))

		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read restored meta after failed publish + rollback", err)
		if string(data) != "previous\n" {
			t.Fatalf("restored meta = %q, want previous\\n", data)
		}
	})

	t.Run("failed-dir-removal-then-second-rollback-preserves-restored-suite", func(t *testing.T) {
		transaction, target, _, _ := prepareMetaTransactionFixture(t, true)
		origSync := syncMetaTransactionDir
		origRemove := removeMetaTransactionDir
		t.Cleanup(func() {
			syncMetaTransactionDir = origSync
			removeMetaTransactionDir = origRemove
		})

		syncCalls := 0
		syncMetaTransactionDir = func(dir string) error {
			syncCalls++
			if syncCalls == 1 {
				return errors.New("injected folder sync failure")
			}
			return origSync(dir)
		}
		removeCalls := 0
		removeMetaTransactionDir = func(path string) error {
			removeCalls++
			if removeCalls == 1 {
				return errors.New("injected transaction dir removal failure")
			}
			return origRemove(path)
		}

		if err := transaction.publish(t.Context()); err == nil {
			t.Fatal("expected publish to fail on injected folder sync error")
		}
		// Transaction folder still exists after the failed cleanup, while both
		// staged and backup are gone and Target holds the restored earlier version.
		if _, err := os.Stat(transaction.Directory); err != nil {
			t.Fatalf("expected transaction directory to remain after first failed removal: %v", err)
		}
		if _, err := os.Stat(transaction.Staged); !os.IsNotExist(err) {
			t.Fatalf("expected staged copy gone, got %v", err)
		}
		if _, err := os.Stat(transaction.Backup); !os.IsNotExist(err) {
			t.Fatalf("expected backup copy gone, got %v", err)
		}

		testutil.FailErr(t, "second rollback", transaction.rollback(t.Context()))
		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read restored meta after second rollback", err)
		if string(data) != "previous\n" {
			t.Fatalf("restored meta = %q, want previous\\n", data)
		}
		if _, err := os.Stat(transaction.Directory); !os.IsNotExist(err) {
			t.Fatalf("transaction directory survives second rollback: %v", err)
		}
	})

	t.Run("failed-dir-removal-then-recover-preserves-restored-suite", func(t *testing.T) {
		transaction, target, _, _ := prepareMetaTransactionFixture(t, true)
		origSync := syncMetaTransactionDir
		origRemove := removeMetaTransactionDir
		t.Cleanup(func() {
			syncMetaTransactionDir = origSync
			removeMetaTransactionDir = origRemove
		})

		syncCalls := 0
		syncMetaTransactionDir = func(dir string) error {
			syncCalls++
			if syncCalls == 1 {
				return errors.New("injected folder sync failure")
			}
			return origSync(dir)
		}
		removeCalls := 0
		removeMetaTransactionDir = func(path string) error {
			removeCalls++
			if removeCalls == 1 {
				return errors.New("injected transaction dir removal failure")
			}
			return origRemove(path)
		}

		if err := transaction.publish(t.Context()); err == nil {
			t.Fatal("expected publish to fail on injected folder sync error")
		}
		if _, err := os.Stat(transaction.Directory); err != nil {
			t.Fatalf("expected transaction directory to remain on disk before recovery: %v", err)
		}

		// Simulate restart: RecoverMetaPackTransactions reads the marker from disk
		// and finishes cleanup without removing the restored target.
		testutil.FailErr(t, "recover transactions after restore", RecoverMetaPackTransactions(t.Context()))
		data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
		testutil.FailErr(t, "read restored meta after recovery", err)
		if string(data) != "previous\n" {
			t.Fatalf("restored meta = %q, want previous\\n", data)
		}
		if _, err := os.Stat(transaction.Directory); !os.IsNotExist(err) {
			t.Fatalf("transaction directory survives recovery: %v", err)
		}
	})

	t.Run("first-install-failed-publish-removes-target", func(t *testing.T) {
		transaction, target, _, _ := prepareMetaTransactionFixture(t, false)
		origSync := syncMetaTransactionDir
		t.Cleanup(func() { syncMetaTransactionDir = origSync })

		syncCalls := 0
		syncMetaTransactionDir = func(dir string) error {
			syncCalls++
			if syncCalls == 1 {
				return errors.New("injected folder sync failure")
			}
			return origSync(dir)
		}

		if err := transaction.publish(t.Context()); err == nil {
			t.Fatal("expected publish to fail on injected folder sync error")
		}
		testutil.FailErr(t, "follow-up rollback", transaction.rollback(t.Context()))
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("failed first installation left target behind: %v", err)
		}
	})
}

func TestRecoverMetaPackTransactionRemovesNewRootWithoutSelectingState(t *testing.T) {
	transaction, target, _, _ := prepareMetaTransactionFixture(t, false)
	testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
	testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("unselected new meta root survives rollback: %v", err)
	}
}

func TestRecoverMetaPackTransactionDoesNotAdoptUnpublishedMatchingState(t *testing.T) {
	transaction, target, desiredPath, lockPath := prepareMetaTransactionFixture(t, true)
	testutil.FailErr(t, "write matching desired", os.WriteFile(desiredPath, []byte("next desired\n"), 0o600))
	testutil.FailErr(t, "write matching lock", os.WriteFile(lockPath, []byte("next lock\n"), 0o600))
	testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))

	data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
	testutil.FailErr(t, "read unchanged meta", err)
	if string(data) != "previous\n" {
		t.Fatalf("unpublished transaction changed meta root: %q", data)
	}
	if _, err := os.Stat(transaction.Directory); !os.IsNotExist(err) {
		t.Fatalf("unpublished transaction directory survives recovery: %v", err)
	}
}

func TestRecoverMetaPackTransactionsFinalizesRemovalTombstone(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	root, err := MetaPackCacheRoot()
	testutil.FailErr(t, "meta cache root", err)
	tombstone := filepath.Join(root, metaRemovalPrefix+"stale")
	testutil.FailErr(t, "mkdir removal tombstone", os.MkdirAll(tombstone, 0o700))
	testutil.FailErr(t, "write removed body", os.WriteFile(filepath.Join(tombstone, "removed"), []byte("stale"), 0o600))

	testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))
	if _, err := os.Stat(tombstone); !os.IsNotExist(err) {
		t.Fatalf("removal tombstone survives recovery: %v", err)
	}
}
