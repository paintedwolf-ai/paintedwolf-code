package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/editoroutbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// SeedEditorOutbox writes one committed native transaction and returns its record log path and bytes.
func SeedEditorOutbox(t *testing.T, root string) (string, []byte) {
	t.Helper()
	return SeedEditorOutboxWithUpdate(t, root, "AAA=")
}

// SeedEditorOutboxWithUpdate writes one committed native transaction carrying updatePayload.
func SeedEditorOutboxWithUpdate(t *testing.T, root, updatePayload string) (string, []byte) {
	t.Helper()
	frame := func(record string, offset int) (map[string]any, []byte) {
		raw := []byte(record + "\n")
		var identity struct {
			Kind        string `json:"kind"`
			ClientID    string `json:"clientId"`
			OperationID string `json:"operationId"`
		}
		testutil.FailErr(t, "decode record identity", json.Unmarshal(raw, &identity))
		if identity.Kind == "checkpoint" {
			identity.OperationID = "checkpoint"
		}
		name := sha256.Sum256([]byte(identity.ClientID + "\x00" + identity.Kind + "\x00" + identity.OperationID))
		sum := sha256.Sum256(raw)
		return map[string]any{"name": hex.EncodeToString(name[:]), "kind": identity.Kind, "offset": offset, "length": len(raw), "sha256": hex.EncodeToString(sum[:])}, raw
	}
	checkpoint, checkpointRaw := frame(`{"kind":"checkpoint","documentId":"document","clientId":"window","state":"AAA=","history":{"doc":"","history":{"done":[],"undone":[]}},"synchronized":false}`, 0)
	checkpoint["pending"], checkpoint["synchronized"] = []string{"pending"}, false
	update, updateRaw := frame(`{"kind":"update","documentId":"document","clientId":"window","operationId":"pending","update":"`+updatePayload+`","acknowledged":false}`, len(checkpointRaw))
	records := slices.Concat(checkpointRaw, updateRaw)
	header, err := json.Marshal(map[string]any{"format": 1, "address": map[string]string{"documentId": "document", "projectId": "project", "rootId": "root", "fileId": "file", "path": "file.txt"}, "updatedAt": 1, "synchronized": false, "log": "records-1.log", "logBytes": len(records), "frames": []map[string]any{checkpoint, update}})
	testutil.FailErr(t, "encode native header", err)
	id := sha256.Sum256([]byte("document"))
	directory := filepath.Join(editoroutbox.Directory(), hex.EncodeToString(id[:]))
	testutil.FailErr(t, "create outbox", os.MkdirAll(filepath.Join(root, directory), 0o700))
	testutil.FailErr(t, "preserve pending update and undo", os.WriteFile(filepath.Join(root, directory, "records-1.log"), records, 0o600))
	testutil.FailErr(t, "publish native transaction", os.WriteFile(filepath.Join(root, directory, "header.json"), header, 0o600))
	return filepath.Join(directory, "records-1.log"), records
}
