package shell

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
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

// verify checks that each mapping names the bytes its source delivered.
func (b *mappedBuffer) verify(t *testing.T, want []string) {
	t.Helper()
	if len(b.mappings) != len(want) {
		t.Fatalf("got %d mappings, want %d: %+v", len(b.mappings), len(want), b.mappings)
	}
	for i, m := range b.mappings {
		if m.Source.SourceID != want[i] {
			t.Fatalf("mapping %d source=%q want %q", i, m.Source.SourceID, want[i])
		}
		slice := b.Bytes()[m.OutputStartByte:m.OutputEndByte]
		sum := sha256.Sum256(slice)
		if hex.EncodeToString(sum[:]) != m.Source.SHA256 {
			t.Fatalf("mapping %d digest mismatch for slice %q", i, string(slice))
		}
		if m.SourceStartByte != 0 || m.SourceEndByte != int64(len(slice)) || m.Source.EndByte != int64(len(slice)) {
			t.Fatalf("mapping %d span mismatch: %+v", i, m)
		}
	}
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
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "first secret-free body"},
				{MessageId: "M2", Ord: 2, Role: "assistant", CreatedAt: "2026-12-20T00:01:00Z", SourceSeq: 2, Body: "second body line"},
			}, nil, nil
		},
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "read#3", SessionId: "sess-1", Tool: "read", Kind: "read"},
				{HandleId: "other#9", SessionId: "sess-1", Tool: "read", Kind: "read"},
			}, nil, nil
		},
		ObservationLines: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationLinesRow{
				{HandleId: "read#3", SessionId: "sess-1", LineNo: 10, Text: "func Alpha() {}"},
			}, nil, nil
		},
		SourceLines: func(context.Context, recordrelations.Request) ([]recordrelations.SourceLinesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.SourceLinesRow{
				{RootId: "root-1", Path: "src/a.go", StartLine: 1, EndLine: 2, Actor: "coordinator"},
			}, nil, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanFindingsRow{
				{Fingerprint: "fp-1", ScanId: "scan-1", Scanner: "gosec", Kind: "sast", RuleId: "G101", Level: "error", Severity: "high", SeverityRank: 1, State: "open", Summary: "hardcoded check"},
			}, nil, nil
		},
	}
}

func TestRecordCreditDirectReadsAndFormattingModes(t *testing.T) {
	h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}
	h.records = seededRecordReaders()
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
			args: []string{"-readonly", mainPath, "SELECT root_id, path, start_line, actor FROM source_lines"},
			want: []string{"record:source_lines/root-1/src%2Fa.go/1"},
		},
		{
			name: "scan_findings scan identity",
			args: []string{"-readonly", mainPath, "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings"},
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
			out.verify(t, tc.want)
		})
	}
}

// Output held for a commit is credited at the bytes where it is delivered,
// however much was delivered or held around it.
func TestRecordCreditFollowsHeldOutput(t *testing.T) {
	const (
		lines    = "SELECT root_id, path, start_line, actor FROM source_lines;"
		findings = "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings;"
		write    = "INSERT INTO kept VALUES(1);"
		line     = "record:source_lines/root-1/src%2Fa.go/1"
		finding  = "record:scan_findings/scan-1/fp-1"
	)
	for name, tc := range map[string]struct {
		sql  string
		want []string
	}{
		"two held":            {"BEGIN;" + write + lines + findings + "COMMIT;", []string{line, finding}},
		"held after delivery": {"SELECT 'before';" + "BEGIN;" + write + findings + lines + "COMMIT;" + "SELECT 'after';", []string{finding, line}},
		"dropped in between":  {"BEGIN;" + write + lines + "SAVEPOINT s;" + findings + "ROLLBACK TO s;" + findings + lines + "COMMIT;", []string{line, finding, line}},
		"dropped entirely":    {"BEGIN;" + write + lines + findings + "ROLLBACK;" + findings, []string{finding}},
	} {
		t.Run(name, func(t *testing.T) {
			h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}
			h.records = seededRecordReaders()
			invoke(t, h.testHost, "seed", 0, "", mainPath, "CREATE TABLE kept(n)")
			var out mappedBuffer
			_, err := Run(t.Context(), Invocation{Args: []string{mainPath, tc.sql}, Broker: h, Budget: h, OperationID: "credit", AdmitWrite: admitAll, Stdout: &out, Stderr: io.Discard})
			testutil.FailErr(t, "run", err)
			out.verify(t, tc.want)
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
		{
			name:       "outer projection from grouped inner select",
			sql:        "SELECT message_id, body FROM (SELECT message_id, body FROM messages GROUP BY message_id)",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "outer projection from distinct inner select",
			sql:        "SELECT message_id, body FROM (SELECT DISTINCT message_id, body FROM messages)",
			wantReason: UncreditedAggregated,
		},
		{
			name:       "window function in order by",
			sql:        "SELECT message_id, body FROM messages ORDER BY row_number() OVER ()",
			wantReason: UncreditedAggregated,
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
			found := false
			for _, u := range res.UncreditedRecordReads {
				if u.Relation == "messages" && u.Reason == tc.wantReason && u.EvidenceKind == "recall" && u.DirectQuery != "" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("uncredited=%+v want messages/recall/%s with DirectQuery", res.UncreditedRecordReads, tc.wantReason)
			}
		})
	}
}

func TestRecordCreditSchemaOriginNamesakeAndSingleRefJoin(t *testing.T) {
	h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}

	// Non-record temp.messages namesake earns zero mappings and zero uncredited record reads.
	var tempOut mappedBuffer
	res, err := Run(t.Context(), Invocation{
		Args: []string{
			"-readonly", recordsPath,
			"CREATE TEMP TABLE messages(message_id TEXT, body TEXT); INSERT INTO temp.messages VALUES ('m1', 'temp body'); SELECT message_id, body FROM temp.messages;",
		},
		Broker: h, Budget: h, OperationID: "temp-namesake", Stdout: &tempOut, Stderr: io.Discard,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("temp namesake failed: res=%+v err=%v", res, err)
	}
	if len(tempOut.mappings) != 0 || len(res.UncreditedRecordReads) != 0 {
		t.Fatalf("temp namesake should not touch record credit: mappings=%+v uncredited=%+v", tempOut.mappings, res.UncreditedRecordReads)
	}

	// Legitimate single-reference join of main.messages with temp.messages preserves credit.
	var joinOut mappedBuffer
	res, err = Run(t.Context(), Invocation{
		Args: []string{
			"-readonly", recordsPath,
			"CREATE TEMP TABLE messages(message_id TEXT, body TEXT); INSERT INTO temp.messages VALUES ('m1', 'temp body'); SELECT m.message_id, m.body FROM main.messages m JOIN temp.messages t ON m.message_id = t.message_id;",
		},
		Broker: h, Budget: h, OperationID: "main-join-temp", Stdout: &joinOut, Stderr: io.Discard,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("main join temp failed: res=%+v err=%v", res, err)
	}
	if len(joinOut.mappings) != 1 || joinOut.mappings[0].Source.SourceID != "record:messages/m1" {
		t.Fatalf("main join temp mappings=%+v want [record:messages/m1]", joinOut.mappings)
	}
}

// A view never lends one row's identity to another row's content.
func TestRecordCreditStopsAtViews(t *testing.T) {
	h := creditRecordsHost{testHost: graphHost(t), readers: seededRecordReaders()}
	const direct = "SELECT message_id, body FROM messages"
	const paired = "CREATE TEMP VIEW v AS SELECT a.message_id, b.body FROM messages a JOIN messages b ON a.message_id <> b.message_id; "
	for _, tc := range []struct {
		name, sql string
		credited  int
	}{
		{"direct", direct, 2},
		{"view over a self join", paired + "SELECT message_id, body FROM v", 0},
		{"the same view beside one direct reference", paired + "SELECT v.message_id, v.body FROM v JOIN messages m ON m.message_id = v.message_id", 0},
	} {
		var out mappedBuffer
		res, err := Run(t.Context(), Invocation{Args: []string{"-readonly", recordsPath, tc.sql}, Broker: h, Budget: h, OperationID: "views", Stdout: &out, Stderr: io.Discard})
		if err != nil || res.Status != 0 {
			t.Fatalf("%s: res=%+v err=%v", tc.name, res, err)
		}
		if len(out.mappings) != tc.credited || (tc.credited == 0) != (len(res.UncreditedRecordReads) == 1) {
			t.Errorf("%s: mappings=%+v uncredited=%+v, want %d credited", tc.name, out.mappings, res.UncreditedRecordReads, tc.credited)
		}
	}
}

func TestRecordCreditMultilineModesAndLossyJSONRefusal(t *testing.T) {
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "line one\nline two"},
			}, nil, nil
		},
	}
	h := creditRecordsHost{testHost: graphHost(t), readers: readers}
	for _, flag := range []string{"-list", "-csv", "-column", "-line", "-json"} {
		t.Run("multiline_"+flag, func(t *testing.T) {
			var out mappedBuffer
			res, err := Run(t.Context(), Invocation{
				Args:        []string{"-readonly", flag, recordsPath, "SELECT message_id, body FROM messages"},
				Broker:      h,
				Budget:      h,
				OperationID: "multiline-" + flag,
				Stdout:      &out,
				Stderr:      io.Discard,
			})
			if err != nil || res.Status != 0 {
				t.Fatalf("mode %s failed: res=%+v err=%v", flag, res, err)
			}
			if len(out.mappings) == 0 {
				t.Fatalf("mode %s emitted 0 mappings for multiline row", flag)
			}
			first := out.mappings[0].Source
			var assembled []byte
			var wantSrc int64
			for _, m := range out.mappings {
				if m.Source != first || m.SourceStartByte != wantSrc {
					t.Fatalf("mode %s non-contiguous mapping %+v (want srcStart=%d)", flag, m, wantSrc)
				}
				assembled = append(assembled, out.Bytes()[m.OutputStartByte:m.OutputEndByte]...)
				wantSrc = m.SourceEndByte
			}
			if wantSrc != first.EndByte {
				t.Fatalf("mode %s reassembled %d bytes, want %d", flag, wantSrc, first.EndByte)
			}
			sum := sha256.Sum256(assembled)
			if got := hex.EncodeToString(sum[:]); got != first.SHA256 {
				t.Fatalf("mode %s digest mismatch: got %s want %s", flag, got, first.SHA256)
			}
		})
	}

	// JSON truncates strings at NUL: refuse credit before rowPin and record transformed.
	nulReaders := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m-nul", Ord: 1, Role: "assistant", CreatedAt: "2026-12-20T00:00:00Z", SourceSeq: 1, Body: "before\x00after"},
			}, nil, nil
		},
	}
	hNul := creditRecordsHost{testHost: graphHost(t), readers: nulReaders}
	var nulOut mappedBuffer
	res, err := Run(t.Context(), Invocation{
		Args:        []string{"-readonly", "-json", recordsPath, "SELECT message_id, body FROM messages"},
		Broker:      hNul,
		Budget:      hNul,
		OperationID: "nul-json",
		Stdout:      &nulOut,
		Stderr:      io.Discard,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("nul json failed: res=%+v err=%v", res, err)
	}
	if len(nulOut.mappings) != 0 {
		t.Fatalf("lossy NUL json row unexpectedly emitted mappings: %+v", nulOut.mappings)
	}
	if len(res.UncreditedRecordReads) != 1 || res.UncreditedRecordReads[0].Reason != UncreditedTransformed {
		t.Fatalf("nul json uncredited=%+v want transformed", res.UncreditedRecordReads)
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
	reader, err := OpenReader(t.Context(), Invocation{
		Args:        []string{recordsPath},
		Broker:      h,
		Budget:      h,
		OperationID: "python-reader",
	})
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	cursor, err := reader.Execute("SELECT message_id, body FROM messages", Parameters{})
	if err != nil {
		t.Fatalf("python query: %v", err)
	}
	// Leave cursor unread and close: earns nothing and does not panic.
	if err := cursor.Close(); err != nil {
		t.Fatalf("close unread cursor: %v", err)
	}
}

func TestDirectRecordQueryTargetsActualDatabaseOrOmits(t *testing.T) {
	msgRel, ok := recordrelations.Lookup("messages")
	if !ok {
		t.Fatal("messages relation missing from catalog")
	}
	if q := DirectRecordQuery(msgRel); !strings.Contains(q, `"$db/records.db"`) {
		t.Fatalf("DirectRecordQuery(messages) = %q, want $db/records.db", q)
	}
	if q := DirectRecordQueryForDatabase(msgRel, recordrelations.RootDatabase, "$db/root.db"); q != "" {
		t.Fatalf("RecordsDatabase relation must not target RootDatabase, got %q", q)
	}

	rootRel := recordrelations.Relation{
		Name:     "root_evidence",
		Database: recordrelations.RootDatabase,
		Kind:     recordrelations.RootKind,
		Evidence: recordrelations.Evidence{Kind: "provenance", Identity: []string{"id"}, Content: []string{"body"}},
	}
	if q := DirectRecordQuery(rootRel); q != "" {
		t.Fatalf("RootDatabase relation must not default to records.db, got %q", q)
	}
	if q := DirectRecordQueryForDatabase(rootRel, recordrelations.RecordsDatabase, "$db/records.db"); q != "" {
		t.Fatalf("RootDatabase relation must not target RecordsDatabase, got %q", q)
	}
	if q := DirectRecordQueryForDatabase(rootRel, recordrelations.RootDatabase, "$db/alpha.db"); !strings.Contains(q, `"$db/alpha.db"`) {
		t.Fatalf("DirectRecordQueryForDatabase(rootRel, RootDatabase, $db/alpha.db) = %q, want $db/alpha.db", q)
	}
}
