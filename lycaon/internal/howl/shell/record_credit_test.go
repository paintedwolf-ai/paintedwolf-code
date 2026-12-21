package shell

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type mappedBuffer struct {
	bytes.Buffer
	mappings []toolcontract.StreamSourceMapping
}

func (b *mappedBuffer) RecordSourceMapping(m toolcontract.StreamSourceMapping) error {
	b.mappings = append(b.mappings, m)
	return nil
}

type creditRecordsHost struct {
	*testHost
	readers *recordrelations.Readers
}

func (h creditRecordsHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	if op != recordsPath {
		return h.testHost.Open(ctx, op, ro)
	}
	h.holds++
	valid := func(ctx context.Context, id string) error {
		return h.Guard(ctx, []string{id}, func() error { return nil })
	}
	return &Lease{
		RootID:        "records",
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       true,
		RecordReaders: h.readers,
		Authorize:     valid,
		Validate:      func(ctx context.Context) error { return valid(ctx, "records") },
		Close:         func() error { h.holds--; return nil },
	}, nil
}

func seededRecordReaders() *recordrelations.Readers {
	return &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first secret-free body"},
				{MessageId: "M2", Ord: 2, Role: "assistant", CreatedAt: "2026-12-20T00:01:00Z", SourceSeq: 2, Body: "second body line"},
			}, nil
		},
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "read#3", SessionId: "sess-1", Tool: "read", Kind: "read"},
				{HandleId: "other#9", SessionId: "sess-1", Tool: "read", Kind: "read"},
			}, nil
		},
		ObservationLines: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationLinesRow, error) {
			return []recordrelations.ObservationLinesRow{
				{HandleId: "read#3", SessionId: "sess-1", LineNo: 10, Text: "func Alpha() {}"},
			}, nil
		},
		SourceLines: func(context.Context, recordrelations.Request) ([]recordrelations.SourceLinesRow, error) {
			return []recordrelations.SourceLinesRow{
				{RootId: "root-1", Path: "src/a.go", StartLine: 1, EndLine: 2, Actor: "coordinator"},
			}, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, error) {
			return []recordrelations.ScanFindingsRow{
				{Fingerprint: "fp-1", ScanId: "scan-1", Scanner: "gosec", Kind: "sast", RuleId: "G101", Level: "error", Severity: "high", SeverityRank: 1, State: "open", Summary: "hardcoded check"},
			}, nil
		},
	}
}

func TestRecordCreditDirectReadsAndFormattingModes(t *testing.T) {
	h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "messages default mode with header excludes header bytes",
			args: []string{"-readonly", "-header", recordsPath, "SELECT message_id, body FROM messages"},
			want: []string{"record:messages/m1", "record:messages/M2"},
		},
		{
			name: "messages column mode with header",
			args: []string{"-readonly", "-header", "-column", recordsPath, "SELECT message_id, body FROM messages"},
			want: []string{"record:messages/m1", "record:messages/M2"},
		},
		{
			name: "messages json mode",
			args: []string{"-readonly", "-json", recordsPath, "SELECT message_id, body FROM messages"},
			want: []string{"record:messages/m1", "record:messages/M2"},
		},
		{
			name: "observation_lines composite identity",
			args: []string{"-readonly", recordsPath, "SELECT session_id, handle_id, line_no, text FROM observation_lines WHERE handle_id = 'read#3'"},
			want: []string{"record:observation_lines/sess-1/read%233/10"},
		},
		{
			name: "source_lines provenance identity with slash path",
			args: []string{"-readonly", recordsPath, "SELECT root_id, path, start_line, actor FROM source_lines"},
			want: []string{"record:source_lines/root-1/src%2Fa.go/1"},
		},
		{
			name: "scan_findings scan identity",
			args: []string{"-readonly", recordsPath, "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings"},
			want: []string{"record:scan_findings/scan-1/fp-1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out mappedBuffer
			res, err := Run(t.Context(), Invocation{Args: tc.args, Broker: h, Budget: h, OperationID: "credit", Stdout: &out, Stderr: io.Discard})
			if err != nil || res.Status != 0 {
				t.Fatalf("run failed: res=%+v err=%v", res, err)
			}
			if len(res.UncreditedRecordReads) != 0 {
				t.Fatalf("unexpected uncredited reads: %+v", res.UncreditedRecordReads)
			}
			if len(out.mappings) != len(tc.want) {
				t.Fatalf("got %d mappings, want %d: %+v", len(out.mappings), len(tc.want), out.mappings)
			}
			raw := out.Bytes()
			for i, m := range out.mappings {
				if m.Source.SourceID != tc.want[i] {
					t.Fatalf("mapping %d source=%q want %q", i, m.Source.SourceID, tc.want[i])
				}
				slice := raw[m.OutputStartByte:m.OutputEndByte]
				sum := sha256.Sum256(slice)
				if hex.EncodeToString(sum[:]) != m.Source.SHA256 {
					t.Fatalf("mapping %d digest mismatch for slice %q", i, string(slice))
				}
				if m.SourceStartByte != 0 || m.SourceEndByte != int64(len(slice)) || m.Source.EndByte != int64(len(slice)) {
					t.Fatalf("mapping %d span mismatch: %+v", i, m)
				}
			}
		})
	}
}

func TestRecordCreditRejectsInferredIdentityAggregatesAndTransforms(t *testing.T) {
	h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}
	cases := []struct {
		name       string
		sql        string
		wantReason string
	}{
		{
			name:       "where equality without projecting identity",
			sql:        "SELECT body FROM messages WHERE message_id = 'm1'",
			wantReason: UncreditedNotIdentified,
		},
		{
			name:       "case-folded equality without projecting identity",
			sql:        "SELECT body FROM messages WHERE lower(message_id) = 'm2'",
			wantReason: UncreditedNotIdentified,
		},
		{
			name:       "case-folded identity expression projected",
			sql:        "SELECT lower(message_id) AS message_id, body FROM messages",
			wantReason: UncreditedNotIdentified,
		},
		{
			name:       "projected constant in identity position",
			sql:        "SELECT 'm1' AS message_id, body FROM messages",
			wantReason: UncreditedNotIdentified,
		},
		{
			name:       "self-join with two aliases",
			sql:        "SELECT a.message_id, b.body FROM messages a JOIN messages b ON a.message_id != b.message_id",
			wantReason: UncreditedNotIdentified,
		},
		{
			name:       "null-extended left outer join",
			sql:        "SELECT m.message_id, m.body FROM observations o LEFT JOIN messages m ON o.handle_id = m.message_id",
			wantReason: UncreditedNotIdentified,
		},
		{
			name:       "aggregate query",
			sql:        "SELECT message_id, body, count(*) FROM messages",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "distinct query",
			sql:        "SELECT DISTINCT message_id, body FROM messages",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "group by query",
			sql:        "SELECT message_id, body FROM messages GROUP BY message_id",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "window function query",
			sql:        "SELECT message_id, body, row_number() OVER () FROM messages",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "compound union query",
			sql:        "SELECT message_id, body FROM messages UNION SELECT message_id, body FROM messages",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "expression over content column",
			sql:        "SELECT message_id, substr(body, 1, 5) FROM messages",
			wantReason: UncreditedTransformed,
		},
		{
			name:       "identity only projection",
			sql:        "SELECT message_id FROM messages",
			wantReason: UncreditedTransformed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out mappedBuffer
			res, err := Run(t.Context(), Invocation{Args: []string{"-readonly", recordsPath, tc.sql}, Broker: h, Budget: h, OperationID: "no-credit", Stdout: &out, Stderr: io.Discard})
			if err != nil || res.Status != 0 {
				t.Fatalf("run failed: res=%+v err=%v", res, err)
			}
			if len(out.mappings) != 0 {
				t.Fatalf("expected 0 mappings, got %+v", out.mappings)
			}
			if !slices.Contains(res.UncreditedRecordReads, UncreditedRecordRead{Relation: "messages", Reason: tc.wantReason}) {
				t.Fatalf("uncredited=%+v want messages/%s", res.UncreditedRecordReads, tc.wantReason)
			}
		})
	}
}

func TestRecordCreditHeaderOnlyAndPythonReaderEarnNothing(t *testing.T) {
	h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}
	var out mappedBuffer
	res, err := Run(t.Context(), Invocation{
		Args:        []string{"-readonly", "-header", recordsPath, "SELECT message_id, body FROM messages LIMIT 0"},
		Broker:      h,
		Budget:      h,
		OperationID: "header-only",
		Stdout:      &out,
		Stderr:      io.Discard,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("header-only failed: res=%+v err=%v", res, err)
	}
	if len(out.mappings) != 0 {
		t.Fatalf("header-only earned mappings: %+v", out.mappings)
	}

	// Python reader consumes rows without emitting StreamSourceMappings.
	reader, err := OpenReader(t.Context(), ReaderInvocation{
		Operand:     recordsPath,
		ReadOnly:    true,
		Broker:      h,
		Budget:      h,
		OperationID: "python-reader",
	})
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = reader.Close(t.Context()) }()
	rows, err := reader.Query(t.Context(), "SELECT message_id, body FROM messages", nil)
	if err != nil {
		t.Fatalf("python query: %v", err)
	}
	// Leave cursor unread and close: earns nothing and does not panic.
	if err := rows.Close(); err != nil {
		t.Fatalf("close unread cursor: %v", err)
	}
}
