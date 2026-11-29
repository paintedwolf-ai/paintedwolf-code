package wiring

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

func observeCrashStagingDeletes(deleting chan<- struct{}) Option {
	return WithStoreCommitObserver(func(writes []db.TableWrite) {
		for _, write := range writes {
			if write.Table != "source_manifest_staging" || write.Op != "delete" {
				continue
			}
			select {
			case deleting <- struct{}{}:
			default:
			}
			return
		}
	})
}

func waitForCrashStaging(t *testing.T, h *Harness, crashed map[string]string, deleting <-chan struct{}) {
	t.Helper()
	type stagingKey struct {
		BuildID string `json:"build_id"`
		Path    string `json:"path"`
	}
	keys := make([]stagingKey, 0, len(crashed))
	for _, raw := range crashed {
		var key stagingKey
		testutil.FailErr(t, "read crashed staging key", json.Unmarshal([]byte(raw), &key))
		keys = append(keys, key)
	}
	settled := func() bool {
		for _, key := range keys {
			var remains bool
			err := h.DB.QueryRowContext(t.Context(), `SELECT EXISTS (
				SELECT 1 FROM source_manifest_staging WHERE build_id = ? AND path = ?
			)`, key.BuildID, key.Path).Scan(&remains)
			testutil.FailErr(t, "read committed source staging", err)
			if remains {
				return false
			}
		}
		return true
	}
	if settled() {
		return
	}
	testutil.Receive(t, "source snapshot sweep deletes staging", deleting)
	// Commit observation can precede visibility through the read pool.
	testutil.WaitFor(t, "source snapshot sweep commits staging cleanup", settled)
}

// checkCrashedSourceStaging verifies disposal of unpublished rows from the exited child.
func checkCrashedSourceStaging(t *testing.T, crashed map[string]string, run crashRun) {
	t.Helper()
	for key := range crashed {
		_, first := run.boot1["source_manifest_staging"][key]
		_, second := run.boot2["source_manifest_staging"][key]
		if first || second {
			t.Errorf("orphan source staging row %s remains after boot (first: %t, second: %t)", key, first, second)
		}
	}
}
