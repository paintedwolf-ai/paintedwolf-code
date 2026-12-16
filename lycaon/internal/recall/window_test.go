package recall_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
)

func intPtr(v int) *int { return &v }

func TestSplitPhysicalLinesMultipartSemantics(t *testing.T) {
	cases := []struct {
		name  string
		parts []string
		want  []string
	}{
		{"empty slice", nil, []string{}},
		{"single empty part", []string{""}, []string{}},
		{"leading and interior empty parts", []string{"", "a", "", "b", ""}, []string{"", "a", "", "b"}},
		{"two empty parts", []string{"", ""}, []string{""}},
		{"single line no newline", []string{"alpha"}, []string{"alpha"}},
		{"single line terminal newline", []string{"alpha\n"}, []string{"alpha"}},
		{"two parts lacking terminator", []string{"alpha", "beta"}, []string{"alpha", "beta"}},
		{"two parts with terminator", []string{"alpha\n", "beta\n"}, []string{"alpha", "beta"}},
		{"mixed terminators and interior blank line", []string{"a\n\nb", "c\nd\n"}, []string{"a", "", "b", "c", "d"}},
		{"trailing double newline preserves one blank line", []string{"a\n\n"}, []string{"a", ""}},
		{"single newline is one blank line", []string{"\n"}, []string{""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := recall.SplitPhysicalLines(tc.parts)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SplitPhysicalLines(%q) = %q, want %q", tc.parts, got, tc.want)
			}
		})
	}
}

func TestWindow11KBSingleLineJSONBody(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)

	// Build an ~11 KB single-line JSON document without newlines.
	payload := `{"items":[` + strings.Repeat(`{"key":"alpha","token":"needle-7711","pad":"0123456789abcdef"},`, 190) + `{"key":"omega"}]}`
	if len(payload) < 11*1024 {
		t.Fatalf("fixture payload too small: %d bytes", len(payload))
	}
	testutil.FailErr(t, "store 11KB json body", st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
		Handle: "read#json11k", Kind: "read", Path: "big.json", Body: []string{payload},
	}))
	f.seed(t, evidenceRow("ev-json11k", workerSession, "read#json11k", "big.json", "items"))

	res, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "handle:read#json11k",
		Window: &recall.WindowRequest{Terms: []string{"needle-7711", `"omega"`}},
		Caller: coordinator(),
	})
	testutil.FailErr(t, "window 11KB json", err)
	if res.Window == nil || res.Window.Status != recall.WindowStatusOK {
		t.Fatalf("unexpected window result: %+v", res.Window)
	}
	if res.Window.TotalLines != 1 || res.Window.TotalMatchingLines != 1 || res.Window.HitsInPage != 1 {
		t.Fatalf("unexpected counts: %+v", res.Window)
	}
	if !res.Window.CaptureComplete || res.Window.CaptureStatus != "complete" {
		t.Fatalf("unexpected capture completeness: %+v", res.Window)
	}
	// Follow any continuation if JSON escaping pushed serialized size past 16 KiB,
	// and verify raw text bytes match payload exactly without JSON re-encoding.
	var reassembled strings.Builder
	cur := res
	for {
		for _, seg := range cur.Window.Segments {
			for _, ln := range seg.Lines {
				if ln.Line != 1 {
					t.Fatalf("expected only line 1, got line %d", ln.Line)
				}
				reassembled.WriteString(ln.Text)
			}
		}
		if cur.Window.NextRequest == nil {
			break
		}
		cur, err = f.svc.Answer(t.Context(), recall.Request{
			Query:  cur.Window.NextRequest.Query,
			Widen:  cur.Window.NextRequest.Widen,
			Window: &cur.Window.NextRequest.Window,
			Caller: coordinator(),
		})
		testutil.FailErr(t, "continue 11KB json", err)
	}
	if reassembled.String() != payload {
		t.Fatalf("reassembled 11KB line length=%d, want %d", reassembled.Len(), len(payload))
	}
}

func TestWindowLongLineUTF8BoundarySplitAndFollowToEnd(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)

	// > 36 KB single line filled with multi-byte UTF-8 runes (3-byte CJK + 4-byte emoji).
	unit := "狼🐺alpha-needle-"
	longLine := strings.Repeat(unit, 2000)
	if len(longLine) <= recall.WindowMaxBytes*2 {
		t.Fatalf("longLine too short: %d", len(longLine))
	}
	testutil.FailErr(t, "store long line", st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
		Handle: "read#long", Kind: "read", Path: "long.txt", Body: []string{"header\n", longLine + "\n", "footer"},
	}))
	f.seed(t, evidenceRow("ev-long", workerSession, "read#long", "long.txt", "header"))

	// Page all 3 lines using search matching only line 2 with context=1.
	req := recall.Request{
		Query:  "handle:read#long",
		Window: &recall.WindowRequest{Terms: []string{"alpha-needle"}, Context: 1},
		Caller: coordinator(),
	}

	collected := map[int]*strings.Builder{}
	pages := 0
	var seenLine2Pages int
	for {
		pages++
		if pages > 20 {
			t.Fatal("too many pages while following next_request")
		}
		res, err := f.svc.Answer(t.Context(), req)
		testutil.FailErr(t, fmt.Sprintf("page %d", pages), err)
		if res.Window == nil || res.Window.Status != recall.WindowStatusOK {
			t.Fatalf("page %d status: %+v", pages, res.Window)
		}
		if res.Window.TotalLines != 3 {
			t.Fatalf("total_lines = %d, want 3", res.Window.TotalLines)
		}
		for _, seg := range res.Window.Segments {
			for _, ln := range seg.Lines {
				if !utf8.ValidString(ln.Text) {
					t.Fatalf("page %d line %d split invalid UTF-8", pages, ln.Line)
				}
				if ln.Line == 2 {
					seenLine2Pages++
					// Each matching line counts once even across multiple pages.
					if res.Window.TotalMatchingLines != 1 {
						t.Fatalf("page %d total_matching_lines = %d, want 1", pages, res.Window.TotalMatchingLines)
					}
				}
				b, ok := collected[ln.Line]
				if !ok {
					b = &strings.Builder{}
					collected[ln.Line] = b
				}
				b.WriteString(ln.Text)
			}
		}
		if res.Window.NextRequest == nil {
			break
		}
		if res.Window.NextRequest.Window.BodyDigest == "" {
			t.Fatalf("page %d next_request missing body_digest", pages)
		}
		req = recall.Request{
			Query:  res.Window.NextRequest.Query,
			Widen:  res.Window.NextRequest.Widen,
			Window: &res.Window.NextRequest.Window,
			Caller: coordinator(),
		}
	}
	if seenLine2Pages < 2 {
		t.Fatalf("expected long line 2 to span multiple pages, saw %d", seenLine2Pages)
	}
	if collected[1].String() != "header" || collected[2].String() != longLine || collected[3].String() != "footer" {
		t.Fatalf("reassembled lines mismatch: line1=%q line2_len=%d (want %d) line3=%q",
			collected[1].String(), collected[2].Len(), len(longLine), collected[3].String())
	}
}

func TestWindowOverlappingContextAndMultiPageFollowNoGapsNoRepeats(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)

	var bodyParts []string
	for i := 1; i <= 210; i++ {
		text := fmt.Sprintf("line-%03d normal content", i)
		if i == 5 || i == 7 || i == 90 || i == 195 {
			text = fmt.Sprintf("line-%03d MATCH alpha beta", i)
		}
		bodyParts = append(bodyParts, text)
	}
	testutil.FailErr(t, "store 210-line body", st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
		Handle: "read#many", Kind: "read", Path: "many.log", Body: bodyParts,
	}))
	f.seed(t, evidenceRow("ev-many", workerSession, "read#many", "many.log", "line-001"))

	// 1. Follow no-search paging from line 1 to 210 without gaps or repeats.
	req := recall.Request{
		Query:  "handle:read#many",
		Window: &recall.WindowRequest{},
		Caller: coordinator(),
	}
	var gotLines []int
	pages := 0
	for {
		pages++
		res, err := f.svc.Answer(t.Context(), req)
		testutil.FailErr(t, "page all lines", err)
		for _, seg := range res.Window.Segments {
			for _, ln := range seg.Lines {
				gotLines = append(gotLines, ln.Line)
			}
		}
		if res.Window.NextRequest == nil {
			break
		}
		req = recall.Request{
			Query:  res.Window.NextRequest.Query,
			Widen:  res.Window.NextRequest.Widen,
			Window: &res.Window.NextRequest.Window,
			Caller: coordinator(),
		}
	}
	if pages != 3 || len(gotLines) != 210 {
		t.Fatalf("pages=%d lines=%d, want 3 pages and 210 lines", pages, len(gotLines))
	}
	for i, ln := range gotLines {
		if ln != i+1 {
			t.Fatalf("gap or repeat at idx %d: got line %d, want %d", i, ln, i+1)
		}
	}

	// 2. Overlapping context: hits at lines 5 and 7 with context=2 merge into one segment [3..9].
	searchRes, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "handle:read#many",
		Window: &recall.WindowRequest{Terms: []string{"MATCH", "alpha", "beta"}, Context: 2},
		Caller: coordinator(),
	})
	testutil.FailErr(t, "search overlapping context", err)
	if searchRes.Window.TotalMatchingLines != 4 || searchRes.Window.HitsInPage != 4 {
		t.Fatalf("unexpected match counts: %+v", searchRes.Window)
	}
	if len(searchRes.Window.Segments) != 3 {
		t.Fatalf("expected 3 merged segments ([3..9], [88..92], [193..197]), got %d: %+v", len(searchRes.Window.Segments), searchRes.Window.Segments)
	}
	if searchRes.Window.Segments[0].StartLine != 3 || searchRes.Window.Segments[0].EndLine != 9 {
		t.Fatalf("first merged segment = %d..%d, want 3..9", searchRes.Window.Segments[0].StartLine, searchRes.Window.Segments[0].EndLine)
	}
}

func TestWindowChangedDeletedExpiredAndEdgeCases(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)

	testutil.FailErr(t, "store body", st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
		Handle: "read#edge", Kind: "read", Path: "edge.txt", Body: []string{"one", "two", "three"},
	}))
	f.seed(t, evidenceRow("ev-edge", workerSession, "read#edge", "edge.txt", "one"))

	// Wholly past EOF returns empty page.
	eofRes, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "handle:read#edge",
		Window: &recall.WindowRequest{StartLine: intPtr(50), EndLine: intPtr(60)},
		Caller: coordinator(),
	})
	testutil.FailErr(t, "past EOF", err)
	if eofRes.Window.Status != recall.WindowStatusOK || len(eofRes.Window.Segments) != 0 || eofRes.Window.NextRequest != nil || eofRes.Window.TotalLines != 3 {
		t.Fatalf("unexpected past-EOF page: %+v", eofRes.Window)
	}

	// Changed body_digest returns explicit changed status.
	changedRes, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "handle:read#edge",
		Window: &recall.WindowRequest{StartLine: intPtr(1), BodyDigest: strings.Repeat("a", 64)},
		Caller: coordinator(),
	})
	testutil.FailErr(t, "changed digest", err)
	if changedRes.Window.Status != recall.WindowStatusChanged {
		t.Fatalf("expected status=changed, got %+v", changedRes.Window)
	}

	// Missing blob bytes returns explicit expired status.
	var sha string
	testutil.FailErr(t, "query sha", f.db.QueryRowContext(t.Context(),
		`SELECT content_blob_sha256 FROM evidence_records WHERE session_id = ? AND handle = ?`,
		workerSession, "read#edge").Scan(&sha))
	rel, err := contentblob.RelPath(sha)
	testutil.FailErr(t, "blob relpath", err)
	blobAbs := filepath.Join(contentblob.StoreFor(f.dataDir, projectID).Root, filepath.FromSlash(rel))
	testutil.FailErr(t, "remove blob", os.Remove(blobAbs))

	expiredRes, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "handle:read#edge",
		Window: &recall.WindowRequest{StartLine: intPtr(1)},
		Caller: coordinator(),
	})
	testutil.FailErr(t, "missing blob", err)
	if expiredRes.Window.Status != recall.WindowStatusExpired {
		t.Fatalf("expected status=expired, got %+v", expiredRes.Window)
	}

	// Deleted (tombstoned) record returns explicit deleted status.
	_, err = f.db.ExecContext(t.Context(), `UPDATE evidence_index SET tombstoned = 1 WHERE session_id = ? AND handle = ?`, workerSession, "read#edge")
	testutil.FailErr(t, "tombstone row", err)

	deletedRes, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "handle:read#edge",
		Window: &recall.WindowRequest{StartLine: intPtr(1)},
		Caller: coordinator(),
	})
	testutil.FailErr(t, "deleted record", err)
	if deletedRes.Window == nil || deletedRes.Window.Status != recall.WindowStatusDeleted || deletedRes.Resolution != recall.ResolutionRecordDeleted {
		t.Fatalf("expected deleted status, got %+v (res=%s)", deletedRes.Window, deletedRes.Resolution)
	}
}

func TestWindowNegativeValidationAndMultiTargetRejection(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)

	testutil.FailErr(t, "store h1", st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
		Handle: "read#1", Kind: "read", Path: "a.go", Body: []string{"alpha"},
	}))
	testutil.FailErr(t, "store h2", st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
		Handle: "read#2", Kind: "read", Path: "b.go", Body: []string{"alpha"},
	}))
	f.seed(t,
		evidenceRow("ev-1", workerSession, "read#1", "a.go", "alpha"),
		evidenceRow("ev-2", workerSession, "read#2", "b.go", "alpha"),
	)

	// Query matching 2 (session, handle) pairs must be rejected.
	_, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "alpha",
		Window: &recall.WindowRequest{StartLine: intPtr(1)},
		Caller: coordinator(),
	})
	var winErr *recall.ErrWindowInvalid
	if !errors.As(err, &winErr) {
		t.Fatalf("expected ErrWindowInvalid for multi-target query, got %v", err)
	}

	invalidWindows := []struct {
		name string
		win  *recall.WindowRequest
	}{
		{"nonpositive start_line", &recall.WindowRequest{StartLine: intPtr(0)}},
		{"negative start_line", &recall.WindowRequest{StartLine: intPtr(-1)}},
		{"nonpositive end_line", &recall.WindowRequest{EndLine: intPtr(0)}},
		{"reversed interval", &recall.WindowRequest{StartLine: intPtr(10), EndLine: intPtr(5)}},
		{"nonzero start_rune without body_digest", &recall.WindowRequest{StartLine: intPtr(1), StartRune: 12}},
		{"negative start_rune", &recall.WindowRequest{StartRune: -1}},
		{"context negative", &recall.WindowRequest{Context: -1}},
		{"context over 5", &recall.WindowRequest{Context: 6}},
		{"more than 8 terms", &recall.WindowRequest{Terms: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"}}},
		{"empty term", &recall.WindowRequest{Terms: []string{"ok", ""}}},
		{"terms over 256 UTF-8 bytes", &recall.WindowRequest{Terms: []string{strings.Repeat("a", 200), strings.Repeat("b", 57)}}},
	}

	for _, tc := range invalidWindows {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.svc.Answer(t.Context(), recall.Request{
				Query:  "handle:read#1",
				Window: tc.win,
				Caller: coordinator(),
			})
			if !errors.As(err, &winErr) {
				t.Fatalf("case %q: expected ErrWindowInvalid, got %v", tc.name, err)
			}
		})
	}
}
