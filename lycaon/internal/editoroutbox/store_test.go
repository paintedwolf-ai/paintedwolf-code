package editoroutbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

type seeded struct {
	directory string
	header    string
	log       string
}

func frameFor(record string) (frame, []byte) {
	raw := []byte(record + "\n")
	sum := sha256.Sum256(raw)
	var identity struct {
		Kind        string `json:"kind"`
		ClientID    string `json:"clientId"`
		OperationID string `json:"operationId"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		panic(err)
	}
	if identity.Kind == "checkpoint" {
		identity.OperationID = "checkpoint"
	}
	name := sha256.Sum256([]byte(identity.ClientID + "\x00" + identity.Kind + "\x00" + identity.OperationID))
	return frame{Name: hex.EncodeToString(name[:]), Kind: identity.Kind, Length: int64(len(raw)), SHA256: hex.EncodeToString(sum[:])}, raw
}

// seedEnvelope writes one committed transaction: an unsynchronized checkpoint and a pending update.
func seedEnvelope(t *testing.T, root string) seeded {
	t.Helper()
	unsynchronized := false
	checkpoint, checkpointRaw := frameFor(`{"kind":"checkpoint","documentId":"document","clientId":"window","state":"AAA=","synchronized":false}`)
	pendingOps := []string{"pending"}
	checkpoint.Pending, checkpoint.Synchronized = &pendingOps, &unsynchronized
	update, updateRaw := frameFor(`{"kind":"update","documentId":"document","clientId":"window","operationId":"pending","update":"AAA=","acknowledged":false}`)
	update.Offset = checkpoint.Length
	log := slices.Concat(checkpointRaw, updateRaw)
	h := header{Format: format.Version, Address: address{DocumentID: "document", ProjectID: "project", RootID: "root", FileID: "file", Path: "file.txt"},
		Log: format.LogPrefix + "1" + format.LogSuffix, LogBytes: int64(len(log)), Frames: []frame{checkpoint, update}}
	raw, err := json.Marshal(h)
	testutil.FailErr(t, "encode header", err)
	id := sha256.Sum256([]byte("document"))
	directory := filepath.Join(root, format.Directory, hex.EncodeToString(id[:]))
	testutil.FailErr(t, "create document directory", os.MkdirAll(directory, 0o700))
	testutil.FailErr(t, "write records", os.WriteFile(filepath.Join(directory, h.Log), log, 0o600))
	testutil.FailErr(t, "write header", os.WriteFile(filepath.Join(directory, format.Header), raw, 0o600))
	return seeded{directory: directory, header: filepath.Join(directory, format.Header), log: filepath.Join(directory, h.Log)}
}

func TestValidateAcceptsAnUnpublishedTailAndCompactedGenerations(t *testing.T) {
	root := t.TempDir()
	envelope := seedEnvelope(t, root)
	testutil.FailErr(t, "validate seeded envelope", Validate(t.Context(), root))
	log, err := os.OpenFile(envelope.log, os.O_APPEND|os.O_WRONLY, 0o600)
	testutil.FailErr(t, "open records", err)
	_, err = log.WriteString(`{"kind":"format","documentId":"document","clientId":"win`)
	testutil.FailErr(t, "append an interrupted transaction", err)
	testutil.FailErr(t, "close records", log.Close())
	testutil.FailErr(t, "validate with an unpublished tail", Validate(t.Context(), root))
	testutil.FailErr(t, "leave a retired generation temporary", os.WriteFile(filepath.Join(envelope.directory, format.LogPrefix+"2"+format.LogSuffix+".tmp"), []byte("partial"), 0o600))
	testutil.FailErr(t, "validate beside a compaction temporary", Validate(t.Context(), root))
}

func TestValidateRefusesCorruptionAndFutureFormatsWithoutChangingWork(t *testing.T) {
	for _, change := range []string{"format", "body", "identity", "acknowledgement", "frame", "short"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			envelope := seedEnvelope(t, root)
			testutil.FailErr(t, "validate native envelope", Validate(t.Context(), root))
			rawHeader, err := os.ReadFile(envelope.header)
			testutil.FailErr(t, "read header", err)
			rawLog, err := os.ReadFile(envelope.log)
			testutil.FailErr(t, "read records", err)
			var h header
			testutil.FailErr(t, "decode header", json.Unmarshal(rawHeader, &h))
			modifiedLog := append([]byte(nil), rawLog...)
			switch change {
			case "format":
				h.Format++
			case "body":
				// The record stays well-formed and as long as before.
				modifiedLog = bytes.Replace(modifiedLog, []byte(`"update":"AAA="`), []byte(`"update":"BAA="`), 1)
			case "identity":
				h.Address.DocumentID = "other"
			case "acknowledgement":
				h.Synchronized = true
			case "frame":
				h.Frames[1].Offset++
			case "short":
				modifiedLog = modifiedLog[:len(modifiedLog)-1]
			}
			modifiedHeader, err := json.Marshal(h)
			testutil.FailErr(t, "encode modified header", err)
			testutil.FailErr(t, "seed incompatible header", os.WriteFile(envelope.header, modifiedHeader, 0o600))
			testutil.FailErr(t, "seed incompatible records", os.WriteFile(envelope.log, modifiedLog, 0o600))
			if err := Validate(t.Context(), root); err == nil {
				t.Fatal("incompatible envelope accepted")
			} else if change == "body" && !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("changed body = %v, want a checksum mismatch", err)
			}
			afterHeader, err := os.ReadFile(envelope.header)
			testutil.FailErr(t, "read original header", err)
			afterLog, err := os.ReadFile(envelope.log)
			testutil.FailErr(t, "read original records", err)
			if string(afterHeader) != string(modifiedHeader) || string(afterLog) != string(modifiedLog) {
				t.Fatal("validation modified pending work")
			}
		})
	}
}

func TestCaptureLockRefusesCanceledContext(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	release, err := Acquire(ctx, root)
	if release != nil {
		release()
		t.Fatal("canceled request acquired the capture lock")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquisition returned %v, want context.Canceled", err)
	}
	release, err = Acquire(t.Context(), root)
	testutil.FailErr(t, "acquire after canceled request", err)
	release()
}

func TestCaptureLockSurvivesDirectoryReplacementAndCancelsWait(t *testing.T) {
	root := t.TempDir()
	seedEnvelope(t, root)
	release, err := Acquire(t.Context(), root)
	testutil.FailErr(t, "hold native commit lock", err)
	defer release()
	testutil.FailErr(t, "replace outbox tree", os.RemoveAll(filepath.Join(root, format.Directory)))
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = Acquire(ctx, root)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("capture acquired through replacement: %v", err)
	}
	release()
	release, err = Acquire(t.Context(), root)
	testutil.FailErr(t, "acquire after prior writer exits", err)
	release()
}

func TestCapturePreservesEmptyPendingDistinctFromAbsent(t *testing.T) {
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()

	synced := true
	emptyPending := []string{}
	checkpointA, rawA := frameFor(`{"kind":"checkpoint","documentId":"document","clientId":"window-a","state":"AAA=","pendingOperations":["op-1"],"synchronized":false}`)
	checkpointA.Pending = &emptyPending
	checkpointA.Synchronized = &synced

	checkpointB, rawB := frameFor(`{"kind":"checkpoint","documentId":"document","clientId":"window-b","state":"BBB=","synchronized":true}`)
	checkpointB.Offset = checkpointA.Length
	checkpointB.Pending = nil
	checkpointB.Synchronized = &synced

	logBytes := slices.Concat(rawA, rawB)
	h := header{
		Format:       format.Version,
		Address:      address{DocumentID: "document", ProjectID: "project", RootID: "root", FileID: "file", Path: "file.txt"},
		Synchronized: true,
		Log:          format.LogPrefix + "1" + format.LogSuffix,
		LogBytes:     int64(len(logBytes)),
		Frames:       []frame{checkpointA, checkpointB},
	}
	rawHeader, err := json.Marshal(h)
	testutil.FailErr(t, "marshal header", err)

	docHash := sha256.Sum256([]byte("document"))
	dirKey := hex.EncodeToString(docHash[:])
	srcDir := filepath.Join(srcRoot, format.Directory, dirKey)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(srcDir, 0o700))
	testutil.FailErr(t, "write log", os.WriteFile(filepath.Join(srcDir, h.Log), logBytes, 0o600))
	testutil.FailErr(t, "write header", os.WriteFile(filepath.Join(srcDir, format.Header), rawHeader, 0o600))

	testutil.FailErr(t, "capture outbox", Capture(t.Context(), srcRoot, dstRoot, func(string) error { return nil }))
	testutil.FailErr(t, "validate captured outbox", Validate(t.Context(), dstRoot))

	capturedHeaderBytes, err := os.ReadFile(filepath.Join(dstRoot, format.Directory, dirKey, format.Header))
	testutil.FailErr(t, "read captured header", err)
	var decoded struct {
		Frames []map[string]any `json:"frames"`
	}
	testutil.FailErr(t, "decode captured header", json.Unmarshal(capturedHeaderBytes, &decoded))
	if len(decoded.Frames) != 2 {
		t.Fatalf("captured frames = %d, want 2", len(decoded.Frames))
	}
	rawPending, hasPending := decoded.Frames[0]["pending"]
	if !hasPending {
		t.Fatalf("frame 0 dropped empty pending array: %s", capturedHeaderBytes)
	}
	items, ok := rawPending.([]any)
	if !ok || len(items) != 0 {
		t.Fatalf("frame 0 pending = %#v, want empty array []", rawPending)
	}
	if _, absent := decoded.Frames[1]["pending"]; absent {
		t.Fatalf("frame 1 unexpectedly serialized absent pending field: %s", capturedHeaderBytes)
	}
}

func TestCapturePreservesSharedEmptyPendingFixture(t *testing.T) {
	rawFixture, err := os.ReadFile(filepath.Join("testdata", "empty_pending_roundtrip.json"))
	testutil.FailErr(t, "read shared fixture", err)
	var fixture struct {
		Header  json.RawMessage `json:"header"`
		LogLine string          `json:"logLine"`
	}
	testutil.FailErr(t, "decode shared fixture", json.Unmarshal(rawFixture, &fixture))

	srcRoot := t.TempDir()
	dstRoot := t.TempDir()
	docHash := sha256.Sum256([]byte("document"))
	dirKey := hex.EncodeToString(docHash[:])
	srcDir := filepath.Join(srcRoot, format.Directory, dirKey)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(srcDir, 0o700))
	testutil.FailErr(t, "write fixture log", os.WriteFile(filepath.Join(srcDir, "records-2.log"), []byte(fixture.LogLine), 0o600))
	testutil.FailErr(t, "write fixture header", os.WriteFile(filepath.Join(srcDir, format.Header), fixture.Header, 0o600))

	testutil.FailErr(t, "capture shared fixture", Capture(t.Context(), srcRoot, dstRoot, func(string) error { return nil }))
	testutil.FailErr(t, "validate captured fixture", Validate(t.Context(), dstRoot))

	dstDir := filepath.Join(dstRoot, format.Directory, dirKey)
	capturedLog, err := os.ReadFile(filepath.Join(dstDir, "records-2.log"))
	testutil.FailErr(t, "read captured log", err)
	if string(capturedLog) != fixture.LogLine {
		t.Fatalf("captured log diverged from shared fixture")
	}

	capturedHeaderBytes, err := os.ReadFile(filepath.Join(dstDir, format.Header))
	testutil.FailErr(t, "read captured header", err)
	var gotHeader, wantHeader map[string]any
	testutil.FailErr(t, "decode captured header", json.Unmarshal(capturedHeaderBytes, &gotHeader))
	testutil.FailErr(t, "decode fixture header", json.Unmarshal(fixture.Header, &wantHeader))

	gotCanon, err := json.Marshal(gotHeader)
	testutil.FailErr(t, "marshal captured header", err)
	wantCanon, err := json.Marshal(wantHeader)
	testutil.FailErr(t, "marshal fixture header", err)
	if string(gotCanon) != string(wantCanon) {
		t.Fatalf("captured header = %s, want %s", gotCanon, wantCanon)
	}
}
