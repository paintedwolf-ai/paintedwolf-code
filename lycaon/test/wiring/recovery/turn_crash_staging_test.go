package recovery

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func observeCrashStagingDeletes(deleting chan<- struct{}) wiring.Option {
	return wiring.WithStoreCommitObserver(func(writes []db.TableWrite) {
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

func waitForCrashStaging(t *testing.T, h *wiring.Harness, crashed map[string]string, deleting <-chan struct{}) {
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

// waitForBlobQueueDrained returns once the background blob sweep settled every
// queued blob, including those the snapshot sweep released during this boot.
func waitForBlobQueueDrained(t *testing.T, h *wiring.Harness) {
	t.Helper()
	testutil.WaitFor(t, "source blob sweep drains its queue", func() bool {
		var queued bool
		testutil.FailErr(t, "read queued source blobs", h.DB.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM source_blob_reclaim_queue)`).Scan(&queued))
		return !queued
	})
}

// unpublishedCrashRows identifies partial capture data from the exited turn.
// Snapshot roots retain manifests, and their layouts retain chunks. A chunk
// shared with a published manifest must survive even if another capture died.
func unpublishedCrashRows(t *testing.T, crashed storeDump) map[string]map[string]bool {
	t.Helper()
	if len(crashed["source_manifest_staging"]) == 0 {
		return nil
	}
	return unpublishedRows(t, crashed)
}

func unpublishedRows(t *testing.T, crashed storeDump) map[string]map[string]bool {
	t.Helper()
	orphan := map[string]map[string]bool{}
	manifests := map[string]bool{}
	for _, root := range rowsOf(t, crashed, "source_snapshot_roots") {
		manifests[root["manifest_id"].(string)] = true
	}
	chunks := map[string]bool{}
	for _, layout := range rowsOf(t, crashed, "source_manifest_layout") {
		if manifests[layout["manifest_id"].(string)] {
			chunks[layout["chunk_id"].(string)] = true
		}
	}
	for table, column := range map[string]string{
		"source_manifest_staging": "",
		"source_manifests":        "id",
		"source_manifest_layout":  "manifest_id",
		"source_manifest_chunks":  "id",
		"source_manifest_entries": "chunk_id",
	} {
		retained := manifests
		if table == "source_manifest_entries" || table == "source_manifest_chunks" {
			retained = chunks
		}
		orphan[table] = map[string]bool{}
		for key, raw := range crashed[table] {
			if column != "" {
				var row map[string]any
				testutil.FailErr(t, "decode crashed "+table, json.Unmarshal([]byte(raw), &row))
				if retained[row[column].(string)] {
					continue
				}
			}
			orphan[table][key] = true
		}
	}
	return orphan
}
