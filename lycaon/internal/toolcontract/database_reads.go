package toolcontract

import (
	"encoding/json"
	"fmt"
)

// DatabaseReads is what one sqlite3 execution read, statement by statement.
type DatabaseReads struct {
	Statements []DatabaseStatement `json:"statements"`
	// Omitted counts later statements left out at the receipt's ceiling.
	Omitted int `json:"omitted,omitempty"`
}

// DatabaseStatement holds the facts of one completed statement.
type DatabaseStatement struct {
	Index int `json:"index"`
	// Relations are the host record relations the statement read, in name order.
	Relations []string `json:"relations,omitempty"`
	// OtherTables reports a read of any table that is not a record relation.
	OtherTables bool `json:"other_tables,omitempty"`
	// Reshaped reports a statement whose rows are not rows of its relations,
	// such as an aggregate, a DISTINCT or a compound query.
	Reshaped bool `json:"reshaped,omitempty"`
	// Uncredited lists evidence relations whose rows earned no credit.
	Uncredited []UncreditedRelation `json:"uncredited,omitempty"`
	Missing    []MissingEvidence    `json:"missing,omitempty"`
	// OutputCut reports rows that the output limit left out.
	OutputCut bool `json:"output_cut,omitempty"`
	Rows      int  `json:"rows"`
	// Totals sums a relation's count column by its level column. It is absent
	// unless every row says that it counts the whole scope.
	Totals map[string]int64 `json:"totals,omitempty"`
}

// UncreditedRelation is an evidence relation read without credit and why.
type UncreditedRelation struct {
	Relation string `json:"relation"`
	Reason   string `json:"reason"`
}

// MissingEvidence is one typed gap in what a statement could read. Count is
// zero when the source does not know how much is missing.
type MissingEvidence struct {
	Relation string `json:"relation"`
	Reason   string `json:"reason"`
	Count    int64  `json:"count,omitempty"`
}

// Partial reports a statement whose rows are not all there are.
func (s DatabaseStatement) Partial() bool { return s.OutputCut || len(s.Missing) > 0 }

// maxDatabaseReadBytes keeps the encoding inside a child's settlement reserve.
const maxDatabaseReadBytes = 8 << 10

// Encode returns the receipt encoding, dropping and counting the last
// statements when all of them would not fit. No statements encode as empty.
func (r *DatabaseReads) Encode() (string, error) {
	if r == nil || len(r.Statements) == 0 {
		return "", nil
	}
	kept := len(r.Statements)
	for {
		body, err := json.Marshal(DatabaseReads{Statements: r.Statements[:kept], Omitted: r.Omitted + len(r.Statements) - kept})
		if err != nil {
			return "", err
		}
		if len(body) <= maxDatabaseReadBytes {
			return string(body), nil
		}
		if kept == 0 {
			return "", fmt.Errorf("database reads exceed their receipt ceiling")
		}
		kept /= 2
	}
}

// DecodeDatabaseReads reads the receipt encoding; empty is nil.
func DecodeDatabaseReads(encoded string) (*DatabaseReads, error) {
	if encoded == "" {
		return nil, nil
	}
	var out DatabaseReads
	if err := json.Unmarshal([]byte(encoded), &out); err != nil {
		return nil, fmt.Errorf("decode database reads: %w", err)
	}
	return &out, nil
}
