package toolcontract

import (
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

// maxDatabaseReadBytes keeps the encoding inside a child's settlement reserve.
const maxDatabaseReadBytes = 8 << 10

// EncodeDatabaseReads returns the stored form, dropping and counting the last
// statements when all of them would not fit. Empty text means not recorded, which
// is not the same as an execution without a completed statement.
func EncodeDatabaseReads(reads *api.CommandDatabaseReads) (string, error) {
	if reads == nil {
		return "", nil
	}
	for kept := len(reads.Statements); ; kept /= 2 {
		body, err := json.Marshal(api.CommandDatabaseReads{Statements: reads.Statements[:kept], Omitted: reads.Omitted + len(reads.Statements) - kept, Writes: reads.Writes})
		if err != nil {
			return "", err
		}
		if len(body) <= maxDatabaseReadBytes {
			return string(body), nil
		}
		if kept == 0 {
			return "", fmt.Errorf("database reads exceed their receipt ceiling")
		}
	}
}

// DecodeDatabaseReads reads the stored form; nil means not recorded.
func DecodeDatabaseReads(encoded string) (*api.CommandDatabaseReads, error) {
	if encoded == "" {
		return nil, nil
	}
	var out api.CommandDatabaseReads
	if err := json.Unmarshal([]byte(encoded), &out); err != nil {
		return nil, fmt.Errorf("decode database reads: %w", err)
	}
	return &out, nil
}

// PartialRead reports a statement whose rows need not be all there are.
func PartialRead(s api.CommandDatabaseStatement) bool {
	return s.OutputCut || s.Limited || len(s.Missing) > 0
}
