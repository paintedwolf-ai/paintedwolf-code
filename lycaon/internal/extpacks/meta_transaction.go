package extpacks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	metaTransactionPrefix = ".meta-pack-transaction-"
	metaTransactionMarker = "transaction.json"
	metaTransactionFormat = 1
	metaRemovalPrefix     = ".meta-pack-removal-"
)

type metaRootTransaction struct {
	Format      int    `json:"format"`
	Directory   string `json:"directory"`
	Staged      string `json:"staged"`
	Target      string `json:"target"`
	Backup      string `json:"backup"`
	DesiredPath string `json:"desired_path"`
	LockPath    string `json:"lock_path"`
	DesiredHash string `json:"desired_hash"`
	LockHash    string `json:"lock_hash"`
	Published   bool   `json:"published"`
	HadPrevious bool   `json:"had_previous,omitempty"`
	Restored    bool   `json:"restored,omitempty"`

	bound bool
}

var syncMetaTransactionDir = syncExtensionDirectory

// testHookBeforeMetaDirRemoval lets tests fail the removal that ends a rollback.
var testHookBeforeMetaDirRemoval func() error

func (t *metaRootTransaction) bind(desiredPath, lockPath string, desired, lock []byte) error {
	if t == nil {
		return nil
	}
	t.DesiredPath = desiredPath
	t.LockPath = lockPath
	t.DesiredHash = contentHash(desired)
	t.LockHash = contentHash(lock)
	if err := t.writeMarker(); err != nil {
		return err
	}
	t.bound = true
	return nil
}

func (t *metaRootTransaction) publish(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if !t.bound {
		return fmt.Errorf("meta-pack cache transaction is not bound to state")
	}
	release, err := lockExtensionPath(ctx, t.Target)
	if err != nil {
		return err
	}
	defer release()

	if _, err := os.Stat(t.Target); err == nil {
		t.HadPrevious = true
		if err := t.writeMarker(); err != nil {
			return err
		}
		if err := os.Rename(t.Target, t.Backup); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(t.Staged, t.Target); err != nil {
		_ = restoreMetaRoot(t)
		return err
	}
	if err := syncMetaTransactionDir(filepath.Dir(t.Target)); err != nil {
		_ = restoreMetaRoot(t)
		return err
	}
	t.Published = true
	if err := t.writeMarker(); err != nil {
		t.Published = false
		_ = restoreMetaRoot(t)
		return err
	}
	return nil
}

func (t *metaRootTransaction) writeMarker() error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return writeCacheMetadataFile(filepath.Join(t.Directory, metaTransactionMarker), append(data, '\n'))
}

func (t *metaRootTransaction) rollback(ctx context.Context) error {
	if t == nil {
		return nil
	}
	release, err := lockExtensionPath(ctx, t.Target)
	if err != nil {
		return err
	}
	defer release()
	return restoreMetaRoot(t)
}

func restoreMetaRoot(t *metaRootTransaction) error {
	if _, err := os.Stat(t.Directory); os.IsNotExist(err) {
		t.Restored = true
		return nil
	} else if err != nil {
		return err
	}

	if !t.Restored {
		_, stagedErr := os.Stat(t.Staged)
		_, backupErr := os.Stat(t.Backup)
		stagedExists := stagedErr == nil
		backupExists := backupErr == nil
		if stagedErr != nil && !os.IsNotExist(stagedErr) {
			return stagedErr
		}
		if backupErr != nil && !os.IsNotExist(backupErr) {
			return backupErr
		}

		switch {
		case backupExists:
			if _, err := os.Stat(t.Target); err == nil {
				if err := os.RemoveAll(t.Target); err != nil {
					return err
				}
			} else if !os.IsNotExist(err) {
				return err
			}
			if err := os.Rename(t.Backup, t.Target); err != nil {
				return err
			}
		case !stagedExists && !t.HadPrevious:
			// First installation (no earlier version): remove the staged copy
			// that was moved into Target.
			if err := os.RemoveAll(t.Target); err != nil {
				return err
			}
		}

		t.Restored = true
		t.Published = false
		// Record durable completion before directory removal so a failed
		// cleanup or crash before removal can only finish cleanup and never
		// delete a restored target.
		_ = t.writeMarker()
	}

	if testHookBeforeMetaDirRemoval != nil {
		if err := testHookBeforeMetaDirRemoval(); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(t.Directory); err != nil {
		return err
	}
	return syncMetaTransactionDir(filepath.Dir(t.Target))
}

func (t *metaRootTransaction) finalize() error {
	if t == nil {
		return nil
	}
	if err := os.RemoveAll(t.Directory); err != nil {
		return err
	}
	return syncExtensionDirectory(filepath.Dir(t.Target))
}

func (t *metaRootTransaction) closeUnbound() {
	if t != nil && !t.bound {
		_ = os.RemoveAll(t.Directory)
	}
}

// RecoverMetaPackTransactions settles interrupted cache publications before discovery.
func RecoverMetaPackTransactions(ctx context.Context) error {
	root, err := MetaPackCacheRoot()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if strings.HasPrefix(entry.Name(), metaRemovalPrefix) {
			if err := os.RemoveAll(dir); err != nil {
				recoveryErr = errors.Join(recoveryErr, fmt.Errorf("finalize %s: %w", entry.Name(), err))
			}
			continue
		}
		if !strings.HasPrefix(entry.Name(), metaTransactionPrefix) {
			continue
		}
		if err := recoverMetaPackTransaction(ctx, root, dir); err != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("recover %s: %w", entry.Name(), err))
		}
	}
	return recoveryErr
}

func recoverMetaPackTransaction(ctx context.Context, root, dir string) error {
	marker := filepath.Join(dir, metaTransactionMarker)
	data, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return os.RemoveAll(dir)
	}
	if err != nil {
		return err
	}
	var transaction metaRootTransaction
	if err := decodeStrictMetadata(data, &transaction); err != nil {
		return fmt.Errorf("decode marker: %w", err)
	}
	if err := validateMetaTransactionPaths(root, dir, transaction); err != nil {
		return err
	}
	if transaction.Restored {
		return transaction.finalize()
	}
	published, err := transaction.statePublished()
	if err != nil {
		return err
	}
	if transaction.Published && published {
		return transaction.finalize()
	}
	return transaction.rollback(ctx)
}

func validateMetaTransactionPaths(root, dir string, transaction metaRootTransaction) error {
	if transaction.Format != metaTransactionFormat {
		return fmt.Errorf("meta-pack transaction format %d is unsupported", transaction.Format)
	}
	wantDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	actualDir, err := filepath.Abs(transaction.Directory)
	if err != nil || actualDir != wantDir {
		return fmt.Errorf("meta-pack transaction directory is outside its marker")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	targetParent, err := filepath.Abs(filepath.Dir(transaction.Target))
	if err != nil || targetParent != rootAbs {
		return fmt.Errorf("meta-pack transaction target is outside the cache")
	}
	targetKey, err := hex.DecodeString(filepath.Base(transaction.Target))
	if err != nil || len(targetKey) != sha256.Size {
		return fmt.Errorf("meta-pack transaction target is not a package cache key")
	}
	if transaction.Staged != filepath.Join(wantDir, "body") || transaction.Backup != filepath.Join(wantDir, "previous") {
		return fmt.Errorf("meta-pack transaction paths are invalid")
	}
	return nil
}

func (t metaRootTransaction) statePublished() (bool, error) {
	desired, err := os.ReadFile(t.DesiredPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return false, err
		}
		desired = nil
	}
	lock, err := os.ReadFile(t.LockPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return false, err
		}
		lock = nil
	}
	return contentHash(desired) == t.DesiredHash && contentHash(lock) == t.LockHash, nil
}

func contentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
