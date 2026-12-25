package extpacks

import (
	"encoding/json"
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
	testutil.FailErr(t, "bind transaction", transaction.bind(
		StateWrite{Path: desiredPath, Next: []byte("next desired\n")},
		StateWrite{Path: lockPath, Next: []byte("next lock\n")},
	))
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
}

func TestRecoverMetaPackTransactionKeepsTheRootOfAStateEditedSince(t *testing.T) {
	transaction, target, desiredPath, lockPath := prepareMetaTransactionFixture(t, true)
	testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
	testutil.FailErr(t, "write lock", os.WriteFile(lockPath, []byte("next lock\n"), 0o600))
	testutil.FailErr(t, "edit desired by hand", os.WriteFile(desiredPath, []byte("next desired\n# mine\n"), 0o600))
	testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))

	data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
	testutil.FailErr(t, "read selected meta", err)
	if string(data) == "previous\n" {
		t.Fatal("an edit of the desired state rolled the installed suite back")
	}
}

// Releases before 1.1 recorded only what the operation would write.
func TestRecoverMetaPackTransactionSettlesTheReleasedRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		desired, lock string
		installed     bool
	}{
		"nothing written":   {desired: "earlier desired\n", lock: "earlier lock\n"},
		"only lock written": {desired: "earlier desired\n", lock: "next lock\n"},
		"both written":      {desired: "next desired\n", lock: "next lock\n", installed: true},
	} {
		t.Run(name, func(t *testing.T) {
			transaction, target, desiredPath, lockPath := prepareMetaTransactionFixture(t, true)
			testutil.FailErr(t, "publish transaction", transaction.publish(t.Context()))
			record, err := json.Marshal(map[string]any{
				"format": 1, "directory": transaction.Directory, "staged": transaction.Staged,
				"target": transaction.Target, "backup": transaction.Backup,
				"desired_path": desiredPath, "lock_path": lockPath,
				"desired_hash": transaction.DesiredHash, "lock_hash": transaction.LockHash, "published": true,
			})
			testutil.FailErr(t, "encode released record", err)
			testutil.FailErr(t, "write released record", os.WriteFile(filepath.Join(transaction.Directory, metaTransactionMarker), record, 0o600))
			testutil.FailErr(t, "write desired", os.WriteFile(desiredPath, []byte(tc.desired), 0o600))
			testutil.FailErr(t, "write lock", os.WriteFile(lockPath, []byte(tc.lock), 0o600))

			testutil.FailErr(t, "recover transactions", RecoverMetaPackTransactions(t.Context()))
			data, err := os.ReadFile(filepath.Join(target, MetaPackFileName))
			testutil.FailErr(t, "read meta", err)
			if installed := string(data) != "previous\n"; installed != tc.installed {
				t.Fatalf("new suite installed = %t, want %t", installed, tc.installed)
			}
		})
	}
}

func TestStatePublishedWhenDesiredIsUnchanged(t *testing.T) {
	t.Parallel()
	unchangedDesired := NewStateChange([]byte("desired\n"), []byte("desired\n"), []byte("desired\n"))
	for name, tc := range map[string]struct {
		lock StateChange
		want bool
	}{
		"lock unchanged":              {lock: NewStateChange([]byte("lock\n"), []byte("lock\n"), []byte("lock\n")), want: true},
		"lock still previous":         {lock: NewStateChange([]byte("prev\n"), []byte("next\n"), []byte("prev\n")), want: false},
		"lock written next":           {lock: NewStateChange([]byte("prev\n"), []byte("next\n"), []byte("next\n")), want: true},
		"lock hand-edited":            {lock: NewStateChange([]byte("prev\n"), []byte("next\n"), []byte("edited\n")), want: true},
		"lock absent after non-empty": {lock: NewStateChange([]byte("prev\n"), []byte("next\n"), nil), want: true},
		"lock absent when prev empty": {lock: NewStateChange(nil, []byte("next\n"), nil), want: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := StatePublished(unchangedDesired, tc.lock); got != tc.want {
				t.Fatalf("StatePublished = %t, want %t", got, tc.want)
			}
		})
	}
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
