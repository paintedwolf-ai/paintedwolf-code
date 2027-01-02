// Package evidencetest builds confirmed evidence for tests.
package evidencetest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// NumberedDelivery is the record of lines a program printed beside their own
// numbers, starting at line first of path.
func NumberedDelivery(t testing.TB, handle, path string, first int, lines ...string) evidence.Record {
	t.Helper()
	captured := strings.Repeat("\n", first-1)
	digest := sha256.Sum256([]byte(captured + strings.Join(lines, "\n") + "\n"))
	revision := hex.EncodeToString(digest[:])
	pin := toolcontract.SourcePin{
		SourceID: "disk:root/" + path, Revision: revision, SHA256: revision, Representation: toolcontract.UTF8SourceBytes,
		EndByte: int64(len(captured) + len(strings.Join(lines, "\n")) + 1),
	}
	delivered := make([]evidence.DeliveredLine, len(lines))
	for i, line := range lines {
		start := int64(len(captured))
		captured += line + "\n"
		delivered[i] = evidence.DeliveredLine{Bytes: []byte(line + "\n"), Mapping: toolcontract.StreamSourceMapping{
			Source: pin, SourceStartByte: start, SourceEndByte: int64(len(captured)), PrintedLine: int64(first + i),
		}}
	}
	observation, err := evidence.ConfirmDeliveredLines(path, pin, []byte(captured), delivered, "response", "delivery-"+handle)
	if err != nil {
		t.Fatalf("confirm numbered delivery of %s: %v", path, err)
	}
	record := observation.Record()
	record.Handle = handle
	return record
}
