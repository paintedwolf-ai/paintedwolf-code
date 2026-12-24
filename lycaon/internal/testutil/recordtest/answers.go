package recordtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Answer is what one statement must say about a record in some state.
// Lacks is the reason the answer is incomplete, empty for a complete one.
// Refused is the code of a statement that must not answer at all.
type Answer struct {
	State, SQL string
	Rows       int
	First      string
	Lacks      recordrelations.IncompleteReason
	Refused    policycode.Code
}

// CheckAnswers runs each statement. An empty complete answer passes only
// where the table says there is nothing.
func CheckAnswers(t *testing.T, readers *recordrelations.Readers, recordsOnly bool, cases []Answer) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.State+"/"+tc.SQL, func(t *testing.T) {
			out, res, err := Query(t.Context(), readers, recordsOnly, tc.SQL)
			if !tc.Refused.IsZero() {
				var coded recordrelations.CodedError
				if !errors.As(err, &coded) || coded.RejectCode() != tc.Refused || out != "" {
					t.Fatalf("answered %q, err %v; want %s", out, err, tc.Refused)
				}
				return
			}
			testutil.FailErr(t, "query", err)
			var rows []string
			if out != "" {
				rows = strings.Split(out, "\n")
			}
			if len(rows) != tc.Rows || tc.First != "" && rows[0] != tc.First {
				t.Errorf("rows = %q, want %d starting with %q", rows, tc.Rows, tc.First)
			}
			var reasons []recordrelations.IncompleteReason
			for _, entry := range res.Coverage {
				reasons = append(reasons, entry.Reason)
			}
			if tc.Lacks == "" && (len(reasons) > 0 || res.Status != 0) {
				t.Errorf("status %d, lacks %v; want a complete answer", res.Status, reasons)
			}
			if tc.Lacks != "" && (!slices.Contains(reasons, tc.Lacks) || res.Status != 3) {
				t.Errorf("status %d, lacks %v; want status 3 and %s", res.Status, reasons, tc.Lacks)
			}
		})
	}
}

type broker struct {
	readers     *recordrelations.Readers
	recordsOnly bool
}

type noSourceGraph struct{}

func (noSourceGraph) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, nil
}

func (b broker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

func (b broker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	lease := &shell.Lease{
		Acquire:     func(context.Context) (func(), error) { return func() {}, nil },
		Publish:     func(context.Context, int64, func() error) error { return nil },
		Initialized: func(context.Context) error { return nil },
		Authorize:   func(context.Context, string) error { return nil },
		Validate:    func(context.Context) error { return nil },
		Close:       func() error { return nil },
		New:         true, Memory: true, ReadOnly: true,
		Records: b.recordsOnly, RootID: operand, RecordReaders: b.readers,
	}
	if !b.recordsOnly {
		lease.Source = noSourceGraph{}
	}
	return lease, nil
}

type freeBudget struct{}

func (freeBudget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

// Query runs one read-only statement over the readers, in records.db or in a
// folder's database.
func Query(ctx context.Context, readers *recordrelations.Readers, recordsOnly bool, sql string) (string, shell.Result, error) {
	var out bytes.Buffer
	operand := "app.db"
	if recordsOnly {
		operand = "records.db"
	}
	res, err := shell.Run(ctx, shell.Invocation{
		Args: []string{"-readonly", operand, sql}, Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard,
		Broker: broker{readers: readers, recordsOnly: recordsOnly}, Budget: freeBudget{},
	})
	return strings.TrimSpace(out.String()), res, err
}
