package database

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordAnswer is what one statement must say about a record in some state.
// Lacks is the reason the answer is incomplete, empty for a complete one.
// Refused is the code of a statement that must not answer at all.
type recordAnswer struct {
	state, sql string
	rows       int
	first      string
	lacks      recordrelations.IncompleteReason
	refused    policycode.Code
}

// checkRecordAnswers runs each statement. An empty complete answer passes only
// where the table says there is nothing.
func checkRecordAnswers(t *testing.T, readers *recordrelations.Readers, recordsOnly bool, cases []recordAnswer) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.state+"/"+tc.sql, func(t *testing.T) {
			out, res, err := queryRecords(t.Context(), readers, recordsOnly, tc.sql)
			if !tc.refused.IsZero() {
				var coded recordrelations.CodedError
				if !errors.As(err, &coded) || coded.RejectCode() != tc.refused || out != "" {
					t.Fatalf("answered %q, err %v; want %s", out, err, tc.refused)
				}
				return
			}
			testutil.FailErr(t, "query", err)
			var rows []string
			if out != "" {
				rows = strings.Split(out, "\n")
			}
			if len(rows) != tc.rows || tc.first != "" && rows[0] != tc.first {
				t.Errorf("rows = %q, want %d starting with %q", rows, tc.rows, tc.first)
			}
			var reasons []recordrelations.IncompleteReason
			for _, entry := range res.Coverage {
				reasons = append(reasons, entry.Reason)
			}
			if tc.lacks == "" && (len(reasons) > 0 || res.Status != 0) {
				t.Errorf("status %d, lacks %v; want a complete answer", res.Status, reasons)
			}
			if tc.lacks != "" && (!slices.Contains(reasons, tc.lacks) || res.Status != 3) {
				t.Errorf("status %d, lacks %v; want status 3 and %s", res.Status, reasons, tc.lacks)
			}
		})
	}
}

type recordsBroker struct {
	readers     *recordrelations.Readers
	recordsOnly bool
}

type noSourceGraph struct{}

func (noSourceGraph) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, nil
}

func (b recordsBroker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

func (b recordsBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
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

func queryRecords(ctx context.Context, readers *recordrelations.Readers, recordsOnly bool, sql string) (string, shell.Result, error) {
	var out bytes.Buffer
	operand := "app.db"
	if recordsOnly {
		operand = "records.db"
	}
	res, err := shell.Run(ctx, shell.Invocation{
		Args: []string{"-readonly", operand, sql}, Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard,
		Broker: recordsBroker{readers: readers, recordsOnly: recordsOnly}, Budget: freeBudget{},
	})
	return strings.TrimSpace(out.String()), res, err
}

// sessionFloor places the session's start in a history that records no turns.
type sessionFloor struct {
	tools.SourceFileHistory
	ordinal int64
}

func (f *sessionFloor) SessionActivityFloor(context.Context, string, string) (int64, bool, error) {
	return f.ordinal, true, nil
}

type openWindows []sourceledger.SessionWindow

func (w openWindows) OpenSessionWindows(string, string) []sourceledger.SessionWindow { return w }

// sourceHistory records files of one folder in the states a file can be in.
type sourceHistory struct {
	t      *testing.T
	store  *sourceledger.Store
	db     db.Handle
	root   projectroot.RootRef
	floor  *sessionFloor
	clock  time.Time
	allows func(string) bool
}

func newSourceHistory(t *testing.T) *sourceHistory {
	t.Helper()
	handle := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "app.db"))
	h := &sourceHistory{
		t: t, db: handle, store: sourceledger.New(handle, filepath.Join(t.TempDir(), "blobs"), sourceledger.Timing{}),
		root: projectroot.RootRef{ID: "r1", Label: "app", Path: t.TempDir(), IsPrimary: true}, clock: time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC),
		allows: func(path string) bool { return !strings.HasPrefix(path, "private/") },
	}
	h.exec(`INSERT INTO projects (id, name, last_opened_at, created_at) VALUES ('p1', 'demo', ?1, ?1)`, h.clock.Format(time.RFC3339))
	h.exec(`INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES ('r1', 'p1', ?1, 'app', 1, ?2)`, h.root.Path, h.clock.Format(time.RFC3339))
	h.floor = &sessionFloor{SourceFileHistory: h.store.History}
	return h
}

func (h *sourceHistory) exec(sql string, args ...any) {
	h.t.Helper()
	_, err := h.db.ExecContext(h.t.Context(), sql, args...)
	testutil.FailErr(h.t, "prepare history", err)
}

func (h *sourceHistory) record(op api.SourceChangeOp, session, from, path, before, after string) {
	h.t.Helper()
	h.clock = h.clock.Add(time.Second)
	in := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: path, EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: op, Origin: api.SourceChangeOriginUser, SessionID: session, TS: h.clock,
	}
	if session != "" {
		in.Origin, in.Turn, in.ToolName = api.SourceChangeOriginAgent, 1, "edit"
	}
	if from != "" {
		in.FromRootID, in.FromPath = "r1", from
	}
	if op != api.SourceChangeOpCreate {
		in.Before = []byte(before)
	}
	if op != api.SourceChangeOpDelete {
		in.After = []byte(after)
	}
	testutil.FailErr(h.t, string(op)+" "+path, h.store.Record(h.t.Context(), in))
}

func (h *sourceHistory) startSession() {
	h.t.Helper()
	testutil.FailErr(h.t, "newest change", h.db.QueryRowContext(h.t.Context(), "SELECT MAX(ordinal) FROM source_effects").Scan(&h.floor.ordinal))
}

func (h *sourceHistory) readers(windows ...sourceledger.SessionWindow) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: h.root, AllRoots: []projectroot.RootRef{h.root}, Branch: sourcebranch.Trunk,
		History: tools.SourceHistory{Files: h.floor, Comparison: h.store.Comparisons, Git: h.store.Git, Windows: openWindows(windows)},
		Readable: func(context.Context) (func(string) bool, error) {
			return h.allows, nil
		},
	})
	return readers
}

func (h *sourceHistory) versions(path string) []string {
	h.t.Helper()
	out, _, err := queryRecords(h.t.Context(), h.readers(), false, fmt.Sprintf("SELECT version_id FROM source_changes WHERE path = '%s' ORDER BY seq", path))
	testutil.FailErr(h.t, "versions of "+path, err)
	return strings.Split(out, "\n")
}

// Every source relation answers for every state of a file: with its rows, with
// what it lacks, or with a refusal.
func TestSourceRecordsSayWhatTheyLack(t *testing.T) {
	const create, write, rename, remove = api.SourceChangeOpCreate, api.SourceChangeOpWrite, api.SourceChangeOpRename, api.SourceChangeOpDelete
	long := strings.Repeat("line\n", 3000)
	h := newSourceHistory(t)
	for path, text := range map[string]string{
		"src/plain.go": "one\ntwo\n", "src/old.go": "one\ntwo\n", "src/again.go": "one\n", "src/newline.txt": "one",
		"src/pruned.go": "one\n", "private/key.go": "one\n", "src/long.txt": long + "tail\n",
	} {
		h.record(create, "", "", path, "", text)
	}
	h.startSession()
	h.record(write, "s1", "", "src/plain.go", "one\ntwo\n", "one\n2\n")
	h.record(write, "s1", "", "src/plain.go", "one\n2\n", "zero\none\n2\n")
	h.record(write, "s1", "", "src/old.go", "one\ntwo\n", "one\n2\n")
	h.record(rename, "s1", "src/old.go", "src/moved.go", "one\n2\n", "one\n2\n")
	h.record(remove, "s1", "", "src/again.go", "one\n", "")
	h.record(create, "s1", "", "src/again.go", "", "new\n")
	h.record(write, "s1", "", "src/newline.txt", "one", "one\n")
	h.record(write, "s1", "", "src/pruned.go", "one\n", "1\n")
	h.record(write, "s1", "", "private/key.go", "one\n", "1\n")
	h.record(write, "s1", "", "src/long.txt", long+"tail\n", long+"end\n")

	plain, pruned, private := h.versions("src/plain.go"), h.versions("src/pruned.go"), ""
	testutil.FailErr(t, "hidden version", h.db.QueryRowContext(t.Context(), "SELECT id FROM source_versions WHERE path = 'private/key.go' LIMIT 1").Scan(&private))
	h.exec("UPDATE source_versions SET capture_state = 'metadata_only' WHERE id = ?1", pruned[0])
	diff := func(path, base, head string) string {
		return fmt.Sprintf("SELECT op, text, actor FROM source_diff('%s', '%s', '%s')", path, base, head)
	}
	files := func(path string) string {
		return fmt.Sprintf("SELECT change_count, baseline_path FROM source_files WHERE path = '%s'", path)
	}
	changes := func(path string) string { return fmt.Sprintf("SELECT op FROM source_changes WHERE path = '%s'", path) }
	lines := func(path string) string {
		return fmt.Sprintf("SELECT start_line, end_line, actor FROM source_lines WHERE path = '%s'", path)
	}
	unreadable := policycode.CommandRecordsVersionUnreadable
	checkRecordAnswers(t, h.readers(), false, []recordAnswer{
		{state: "changed", sql: files("src/plain.go"), rows: 1, first: "2|@output/versions/baseline/app/src/plain.go"},
		{state: "changed", sql: changes("src/plain.go"), rows: 3},
		{state: "changed", sql: lines("src/plain.go"), rows: 3, first: "1|1|you"},
		{state: "changed", sql: diff("src/plain.go", "baseline", "head"), rows: 3, first: "+|zero|you"},
		// The older version's own lines have moved since.
		{state: "older version", sql: diff("src/plain.go", plain[0], plain[1]), rows: 2, first: "-|two|"},
		{state: "older version", sql: diff("src/plain.go", plain[0], plain[1]) + " WHERE op = '+' AND actor = 'you'", rows: 1},
		{state: "no history", sql: files("src/never.go"), lacks: recordrelations.ReasonUnrecordedHistory},
		{state: "no history", sql: changes("src/never.go"), lacks: recordrelations.ReasonUnrecordedHistory},
		{state: "no history", sql: lines("src/never.go"), lacks: recordrelations.ReasonUnrecordedHistory},
		{state: "no history", sql: diff("src/never.go", "baseline", "head"), lacks: recordrelations.ReasonUnrecordedHistory},
		{state: "unknown version", sql: diff("src/plain.go", "missing", "head"), refused: unreadable},
		{state: "version of another file", sql: diff("src/plain.go", pruned[1], "head"), refused: unreadable},
		{state: "version of a hidden file", sql: diff("src/plain.go", private, "head"), refused: unreadable},
		{state: "text not kept", sql: files("src/pruned.go"), rows: 1, first: "1|"},
		{state: "text not kept", sql: diff("src/pruned.go", "baseline", "head"), lacks: recordrelations.ReasonLedgerUnavailable},
		{state: "text not kept", sql: diff("src/pruned.go", pruned[0], "head"), refused: unreadable},
		{state: "hidden", sql: files("private/key.go"), lacks: recordrelations.ReasonWithheld},
		{state: "hidden", sql: changes("private/key.go"), lacks: recordrelations.ReasonWithheld},
		{state: "hidden", sql: lines("private/key.go"), lacks: recordrelations.ReasonWithheld},
		{state: "hidden", sql: diff("private/key.go", "baseline", "head"), lacks: recordrelations.ReasonWithheld},
		{state: "hidden", sql: "SELECT path FROM source_files", rows: 6, lacks: recordrelations.ReasonWithheld},
		{state: "last newline", sql: files("src/newline.txt"), rows: 1},
		{state: "last newline", sql: diff("src/newline.txt", "baseline", "head"), rows: 2, first: "-|one|"},
		{state: "moved", sql: files("src/moved.go"), rows: 1, first: "2|@output/versions/" + h.versions("src/old.go")[0] + "/app/src/old.go"},
		{state: "moved", sql: diff("src/moved.go", "baseline", "head"), rows: 2, first: "-|two|"},
		{state: "moved", sql: diff("src/moved.go", h.versions("src/old.go")[0], "head"), rows: 2, first: "-|two|"},
		{state: "deleted and made again", sql: files("src/again.go"), rows: 1, first: "2|@output/versions/baseline/app/src/again.go"},
		{state: "deleted and made again", sql: diff("src/again.go", "baseline", "head"), rows: 2, first: "-|one|"},
		{state: "long file", sql: diff("src/long.txt", "baseline", "head"), rows: 2, first: "-|tail|"},
	})
	every := []string{"SELECT path FROM source_files", "SELECT op FROM source_changes", "SELECT path FROM source_lines", diff("src/plain.go", "baseline", "head")}
	for state, window := range map[string]struct {
		open  sourceledger.SessionWindow
		lacks recordrelations.IncompleteReason
	}{
		"command running":     {sourceledger.SessionWindow{ID: "w1", Active: true}, recordrelations.ReasonSettling},
		"command not covered": {sourceledger.SessionWindow{ID: "w1", Incomplete: true}, recordrelations.ReasonUnrecordedHistory},
	} {
		readers := h.readers(window.open)
		for _, sql := range every {
			_, res, err := queryRecords(t.Context(), readers, false, sql)
			testutil.FailErr(t, state, err)
			if !slices.ContainsFunc(res.Coverage, func(e recordrelations.CoverageEntry) bool { return e.Reason == window.lacks }) || res.Status != 3 {
				t.Errorf("%s: %s lacks %+v, status %d", state, sql, res.Coverage, res.Status)
			}
		}
	}
}

// A comparison past the work bound is a gap, not a whole-file change.
func TestSourceDiffTooLargeIsAGap(t *testing.T) {
	h := newSourceHistory(t)
	text := func(prefix string) string {
		var b strings.Builder
		for i := range 5000 {
			fmt.Fprintf(&b, "%s %d\n", prefix, i)
		}
		return b.String()
	}
	h.record(api.SourceChangeOpCreate, "", "", "big.txt", "", text("before"))
	h.startSession()
	h.record(api.SourceChangeOpWrite, "s1", "", "big.txt", text("before"), text("after"))
	checkRecordAnswers(t, h.readers(), false, []recordAnswer{
		{state: "too large", sql: "SELECT op FROM source_diff('big.txt', 'baseline', 'head')", lacks: recordrelations.ReasonBudget},
	})
}

type workerRoster struct {
	coordinationrecords.WorkerRosterSource
	tasks        []api.WorkerTask
	reservations []api.BoardReservationEntry
}

func (r workerRoster) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return r.tasks, nil
}

func (r workerRoster) BoardWorkers(context.Context, string) ([]api.BoardWorker, error) {
	return nil, nil
}

func (r workerRoster) WorkerRecords(context.Context, string) ([]workerrecords.Worker, error) {
	return nil, nil
}

func (r workerRoster) Reservations(context.Context, string) ([]api.BoardReservationEntry, error) {
	return r.reservations, nil
}

type overlayPaths []coordinationrecords.OverlayPathEntry

func (o overlayPaths) OverlayPaths(context.Context, string) ([]coordinationrecords.OverlayPathEntry, error) {
	return o, nil
}

type reviewSubjects struct {
	coordinationrecords.ReviewSource
	subjects []coordinationrecords.ReviewSubjectRecord
}

func (r reviewSubjects) Subjects(context.Context, string) ([]coordinationrecords.ReviewSubjectRecord, error) {
	return r.subjects, nil
}

type sessionDrafts struct {
	workflowdrafts.Store
	records []workflowdrafts.Record
}

func (d sessionDrafts) ListBySession(context.Context, string) ([]workflowdrafts.Record, error) {
	return d.records, nil
}

// Coordination records of a folder the reader cannot see, and drafts that
// cannot be read, are reported and not merely left out.
func TestCoordinationRecordsSayWhatTheyLack(t *testing.T) {
	visible := projectroot.RootRef{ID: "r1", Label: "app", Path: t.TempDir(), IsPrimary: true}
	hidden := projectroot.RootRef{ID: "r2", Label: "secret", Path: t.TempDir()}
	bind := func(rootID string, drafts ...workflowdrafts.Record) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, coordinationrecords.Deps{
			SessionID: "s1", Roots: []projectroot.RootRef{visible, hidden}, VisibleRoots: map[string]bool{"r1": true},
			Workers: workerRoster{
				tasks:        []api.WorkerTask{{ID: "job-1", WorkspaceRootID: rootID, Files: []string{"a.go"}}},
				reservations: []api.BoardReservationEntry{{Path: "a.go", JobID: "job-1"}},
			},
			Overlays: overlayPaths{{OverlayID: "o1", WorkerID: "w1", RootID: rootID, Path: "a.go"}},
			Reviews: reviewSubjects{subjects: []coordinationrecords.ReviewSubjectRecord{{
				AssignmentID: "as-1", RunID: "run-1", Facts: []coordinationrecords.ReviewSubjectFact{{ID: "f1", Kind: "file", RootID: rootID, Path: "a.go"}},
			}}},
			WorkflowDrafts: sessionDrafts{records: drafts},
		})
		return readers
	}
	paths := []string{"SELECT path FROM worker_paths", "SELECT path FROM path_reservations", "SELECT path FROM overlay_paths"}
	var seen, unseen []recordAnswer
	for _, sql := range paths {
		seen = append(seen, recordAnswer{state: "visible", sql: sql, rows: 1, first: "a.go"})
		unseen = append(unseen, recordAnswer{state: "hidden", sql: sql, lacks: recordrelations.ReasonWithheld})
	}
	facts := "SELECT json_array_length(facts) FROM review_subjects"
	seen = append(seen, recordAnswer{state: "visible", sql: facts, rows: 1, first: "1"}, recordAnswer{state: "no drafts", sql: "SELECT id FROM workflows"})
	unseen = append(unseen, recordAnswer{state: "hidden", sql: facts, rows: 1, first: "0", lacks: recordrelations.ReasonWithheld},
		recordAnswer{state: "unreadable draft", sql: "SELECT id FROM workflows", lacks: recordrelations.ReasonUnreadable})
	checkRecordAnswers(t, bind("r1"), true, seen)
	checkRecordAnswers(t, bind("r2", workflowdrafts.Record{WorkflowID: "w", ManifestYAML: "id: ["}), true, unseen)
}
