// Package evidencetest builds confirmed evidence for tests.
package evidencetest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// NumberedRead returns the record of a command that printed lines of path
// beside their own numbers, starting at first.
func NumberedRead(tb testing.TB, handle, path string, first int, lines ...string) evidence.Record {
	tb.Helper()
	before := strings.Repeat("\n", first-1)
	captured := []byte(before + strings.Join(lines, "\n") + "\n")
	digest := sha256.Sum256(captured)
	pin := toolcontract.SourcePin{
		SourceID: "disk:/" + path, Revision: hex.EncodeToString(digest[:]), SHA256: hex.EncodeToString(digest[:]),
		Representation: toolcontract.LogicalUTF8LF, EndByte: int64(len(captured)),
	}
	start := int64(len(before))
	delivered := make([]evidence.DeliveredLine, len(lines))
	for i, line := range lines {
		body := []byte(line + "\n")
		end := start + int64(len(body))
		delivered[i] = evidence.DeliveredLine{Bytes: body, Mapping: toolcontract.StreamSourceMapping{
			Source: pin, SourceStartByte: start, SourceEndByte: end, PrintedLine: int64(first + i),
		}}
		start = end
	}
	observation, err := evidence.ConfirmDeliveredLines(path, pin, captured, delivered, "response-"+handle, "delivery-"+handle)
	testutil.FailErr(tb, "confirm numbered read", err)
	record := observation.Record()
	record.Handle = handle
	return record
}
