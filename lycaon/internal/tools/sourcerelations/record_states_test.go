package sourcerelations_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

type openWindows []sourceledger.SessionWindow

func (w openWindows) OpenSessionWindows(string, string) []sourceledger.SessionWindow { return w }

// sourceHistory records files of one folder in the states a file can be in.
type sourceHistory struct {
	t      *testing.T
	store  *sourceledger.Store
	db     db.Handle
	blobs  string
	root   projectroot.RootRef
	clock  time.Time
	allows func(string) bool
}

func newSourceHistory(t *testing.T) *sourceHistory {
	t.Helper()
	handle := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "app.db"))
	blobs := filepath.Join(t.TempDir(), "blobs")
	h := &sourceHistory{
		t: t, db: handle, blobs: blobs, store: sourceledger.New(handle, blobs, sourceledger.Timing{}),
		root: projectroot.RootRef{ID: "r1", Label: "app", Path: t.TempDir(), IsPrimary: true}, clock: time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC),
		allows: func(path string) bool { return !strings.HasPrefix(path, "private/") },
	}
	h.exec(`INSERT INTO projects (id, name, last_opened_at, created_at) VALUES ('p1', 'demo', ?1, ?1)`, h.clock.Format(time.RFC3339))
	h.exec(`INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES ('r1', 'p1', ?1, 'app', 1, ?2)`, h.root.Path, h.clock.Format(time.RFC3339))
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
	h.applyDisk(op, from, path, after)
}

func (h *sourceHistory) applyDisk(op api.SourceChangeOp, from, path, after string) {
	h.t.Helper()
	if op == api.SourceChangeOpRename && from != "" {
		_ = os.Remove(filepath.Join(h.root.Path, filepath.FromSlash(from)))
	}
	abs := filepath.Join(h.root.Path, filepath.FromSlash(path))
	if op == api.SourceChangeOpDelete {
		_ = os.Remove(abs)
		return
	}
	testutil.FailErr(h.t, "mkdir "+path, os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(h.t, "write "+path, os.WriteFile(abs, []byte(after), 0o644))
}

// recordOutside is a change that another program made to the file.
func (h *sourceHistory) recordOutside(path, before, after string) {
	h.t.Helper()
	h.clock = h.clock.Add(time.Second)
	testutil.FailErr(h.t, "change outside "+path, h.store.Record(h.t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: path, EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginExternal, TS: h.clock,
		Before: []byte(before), After: []byte(after),
	}))
	h.applyDisk(api.SourceChangeOpWrite, "", path, after)
}

func (h *sourceHistory) startSession() {
	h.t.Helper()
	_, err := h.store.Checkpoints.CreateStructuralCheckpoint(h.t.Context(), sourceledger.StructuralCheckpointInput{
		ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
	})
	testutil.FailErr(h.t, "start session checkpoint", err)
}

func (h *sourceHistory) readers(windows ...sourceledger.SessionWindow) *recordrelations.Readers {
	readers := &recordrelations.Readers{
		FileTextShown: func(context.Context, recordrelations.FileText) error { return nil },
	}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: h.root, AllRoots: []projectroot.RootRef{h.root}, Branch: sourcebranch.Trunk, OutputDir: "/output",
		History: tools.SourceHistory{Files: h.store.History, Comparison: h.store.Comparisons, Git: h.store.Git, Windows: openWindows(windows)},
		Readable: func(context.Context) (func(string) bool, error) {
			return h.allows, nil
		},
	})
	return readers
}

func (h *sourceHistory) versions(path string) []string {
	h.t.Helper()
	out, _, err := recordtest.Query(h.t.Context(), h.readers(), false, fmt.Sprintf("SELECT version_id FROM source_changes WHERE path = '%s' ORDER BY seq", path))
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
		"src/outside.go": "one\ntwo\n", "src/partly.go": "one\ntwo\n", "src/lost.go": "one\n", "src/gone.go": "one\n", "src/image.bin": "\x00\x01\n",
		"src/latin.txt": "caf\xe9\n",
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

	h.recordOutside("src/outside.go", "one\ntwo\n", "one\n2\n")
	h.recordOutside("src/partly.go", "one\ntwo\n", "one\n2\n")
	h.record(write, "s1", "", "src/partly.go", "one\n2\n", "one\nthree\n")
	h.record(remove, "s1", "", "src/gone.go", "one\n", "")

	plain, pruned, private := h.versions("src/plain.go"), h.versions("src/pruned.go"), ""
	testutil.FailErr(t, "hidden version", h.db.QueryRowContext(t.Context(), "SELECT id FROM source_versions WHERE path = 'private/key.go' LIMIT 1").Scan(&private))
	h.exec("UPDATE source_versions SET capture_state = 'metadata_only' WHERE id IN (?1, ?2)", pruned[0], h.versions("src/lost.go")[0])
	diff := func(path, base, head string) string {
		return fmt.Sprintf("SELECT op, text, actor FROM source_diff('%s', '%s', '%s')", path, base, head)
	}
	files := func(path string) string {
		return fmt.Sprintf("SELECT change_count, baseline_path FROM source_files WHERE path = '%s'", path)
	}
	changes := func(path string) string {
		return fmt.Sprintf("SELECT effect_kind FROM source_changes WHERE path = '%s'", path)
	}
	lines := func(path string) string {
		return fmt.Sprintf("SELECT start_line, end_line, actor FROM source_lines WHERE path = '%s'", path)
	}
	unreadable := policycode.CommandRecordsVersionUnreadable
	recordtest.CheckAnswers(t, h.readers(), false, []recordtest.Answer{
		{State: "changed", SQL: files("src/plain.go"), Rows: 1, First: "2|/output/versions/baseline/app/src/plain.go"},
		{State: "changed", SQL: changes("src/plain.go"), Rows: 3},
		{State: "changed", SQL: lines("src/plain.go"), Rows: 3, First: "1|1|you"},
		{State: "changed", SQL: diff("src/plain.go", "baseline", "head"), Rows: 3, First: "+|zero|you"},
		// Authors follow the newest version; those of an older one are not known.
		{State: "older version", SQL: diff("src/plain.go", plain[0], plain[1]), Rows: 2, First: "-|two|"},
		{State: "older version", SQL: diff("src/plain.go", plain[0], plain[1]) + " WHERE op = '+' AND actor IS NULL", Rows: 1},
		{State: "changed outside", SQL: files("src/outside.go"), Rows: 1, First: "1|/output/versions/baseline/app/src/outside.go"},
		{State: "changed outside", SQL: changes("src/outside.go"), Rows: 2},
		{State: "changed outside", SQL: lines("src/outside.go"), Rows: 1, First: "1|2|unknown"},
		{State: "changed outside", SQL: diff("src/outside.go", "baseline", "head") + " ORDER BY op", Rows: 2, First: "+|2|unknown"},
		{State: "partly changed outside", SQL: lines("src/partly.go") + " ORDER BY start_line", Rows: 2, First: "1|1|unknown"},
		{State: "deleted", SQL: files("src/gone.go"), Rows: 1},
		{State: "deleted", SQL: changes("src/gone.go"), Rows: 2},
		{State: "deleted", SQL: lines("src/gone.go")},
		{State: "deleted", SQL: diff("src/gone.go", "baseline", "head"), Rows: 1, First: "-|one|"},
		{State: "binary", SQL: lines("src/image.bin")},
		{State: "binary", SQL: diff("src/image.bin", "baseline", "head"), Lacks: recordrelations.ReasonLedgerUnavailable},
		{State: "encoding not supported", SQL: lines("src/latin.txt"), Lacks: recordrelations.ReasonLedgerUnavailable},
		{State: "encoding not supported", SQL: diff("src/latin.txt", "baseline", "head"), Lacks: recordrelations.ReasonLedgerUnavailable},
		{State: "no history", SQL: files("src/never.go"), Lacks: recordrelations.ReasonUnrecordedHistory},
		{State: "no history", SQL: changes("src/never.go"), Lacks: recordrelations.ReasonUnrecordedHistory},
		{State: "no history", SQL: lines("src/never.go"), Lacks: recordrelations.ReasonUnrecordedHistory},
		{State: "no history", SQL: diff("src/never.go", "baseline", "head"), Lacks: recordrelations.ReasonUnrecordedHistory},
		{State: "unknown version", SQL: diff("src/plain.go", "missing", "head"), Refused: unreadable},
		{State: "version of another file", SQL: diff("src/plain.go", pruned[1], "head"), Refused: unreadable},
		{State: "version of a hidden file", SQL: diff("src/plain.go", private, "head"), Refused: unreadable},
		{State: "text not kept", SQL: files("src/pruned.go"), Rows: 1, First: "1|"},
		{State: "text not kept", SQL: lines("src/lost.go"), Rows: 1, First: "1|1|user", Lacks: recordrelations.ReasonLedgerUnavailable},
		{State: "text not kept", SQL: diff("src/pruned.go", "baseline", "head"), Lacks: recordrelations.ReasonLedgerUnavailable},
		{State: "text not kept", SQL: diff("src/pruned.go", pruned[0], "head"), Refused: unreadable},
		{State: "hidden", SQL: files("private/key.go"), Lacks: recordrelations.ReasonWithheld},
		{State: "hidden", SQL: changes("private/key.go"), Lacks: recordrelations.ReasonWithheld},
		{State: "hidden", SQL: lines("private/key.go"), Lacks: recordrelations.ReasonWithheld},
		{State: "hidden", SQL: diff("private/key.go", "baseline", "head"), Lacks: recordrelations.ReasonWithheld},
		{State: "hidden", SQL: "SELECT path FROM source_files", Rows: 9, Lacks: recordrelations.ReasonWithheld},
		{State: "hidden", SQL: "SELECT DISTINCT path FROM source_lines", Rows: 9, Lacks: recordrelations.ReasonWithheld},
		{State: "last newline", SQL: files("src/newline.txt"), Rows: 1},
		{State: "last newline", SQL: diff("src/newline.txt", "baseline", "head"), Rows: 2, First: "-|one|"},
		{State: "moved", SQL: files("src/moved.go"), Rows: 1, First: "2|/output/versions/" + h.versions("src/old.go")[0] + "/app/src/old.go"},
		{State: "moved", SQL: diff("src/moved.go", "baseline", "head"), Rows: 2, First: "-|two|"},
		{State: "moved", SQL: diff("src/moved.go", h.versions("src/old.go")[0], "head"), Rows: 2, First: "-|two|"},
		{State: "deleted and made again", SQL: files("src/again.go"), Rows: 1, First: "2|/output/versions/baseline/app/src/again.go"},
		{State: "deleted and made again", SQL: diff("src/again.go", "baseline", "head"), Rows: 2, First: "-|one|"},
		{State: "long file", SQL: diff("src/long.txt", "baseline", "head"), Rows: 2, First: "-|tail|"},
	})
	every := []string{"SELECT path FROM source_files", "SELECT effect_kind FROM source_changes", "SELECT path FROM source_lines", diff("src/plain.go", "baseline", "head")}
	for state, window := range map[string]struct {
		open  sourceledger.SessionWindow
		lacks recordrelations.IncompleteReason
	}{
		"command running":     {sourceledger.SessionWindow{ID: "w1", Active: true}, recordrelations.ReasonSettling},
		"command not covered": {sourceledger.SessionWindow{ID: "w1", Incomplete: true}, recordrelations.ReasonUnrecordedHistory},
	} {
		readers := h.readers(window.open)
		for _, sql := range every {
			_, res, err := recordtest.Query(t.Context(), readers, false, sql)
			testutil.FailErr(t, state, err)
			if !slices.ContainsFunc(res.Coverage, func(e recordrelations.CoverageEntry) bool { return e.Reason == window.lacks }) || res.Status != 3 {
				t.Errorf("%s: %s lacks %+v, status %d", state, sql, res.Coverage, res.Status)
			}
		}
	}
}

// A version whose stored bytes are gone from disk offers no file.
func TestVersionWithLostBytesHasNoPath(t *testing.T) {
	h := newSourceHistory(t)
	h.record(api.SourceChangeOpCreate, "", "", "a.go", "", "one\n")
	h.record(api.SourceChangeOpWrite, "", "", "a.go", "one\n", "two\n")
	var object string
	testutil.FailErr(t, "find the first version's bytes", h.db.QueryRowContext(t.Context(),
		`SELECT object.storage_relpath FROM source_blob_objects object JOIN source_versions v ON v.content_sha256 = object.sha256 WHERE v.id = ?1`,
		h.versions("a.go")[0]).Scan(&object))
	testutil.FailErr(t, "lose the first version's bytes", os.Remove(filepath.Join(h.blobs, object)))
	out, _, err := recordtest.Query(t.Context(), h.readers(), false, "SELECT version_path IS NOT NULL, parent_version_path IS NOT NULL FROM source_changes ORDER BY seq")
	testutil.FailErr(t, "read changes", err)
	if out != "0|0\n1|0" {
		t.Fatalf("offered paths = %q, want only the second version's", out)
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
	recordtest.CheckAnswers(t, h.readers(), false, []recordtest.Answer{
		{State: "too large", SQL: "SELECT op FROM source_diff('big.txt', 'baseline', 'head')", Lacks: recordrelations.ReasonBudget},
	})
}

// When source_diff fails, the real reason reaches the caller rather than only
// an opaque "statement 1: execution".
func TestSourceDiffFailureSurfacesRealReason(t *testing.T) {
	h := newSourceHistory(t)
	h.record(api.SourceChangeOpCreate, "", "", "src/plain.go", "", "one\n")
	h.startSession()
	h.record(api.SourceChangeOpWrite, "s1", "", "src/plain.go", "one\n", "two\n")

	const sql = "SELECT op, text FROM source_diff('src/plain.go', 'baseline', 'head')"

	t.Run("missing FileTextShown", func(t *testing.T) {
		readers := h.readers()
		readers.FileTextShown = nil
		_, _, err := recordtest.Query(t.Context(), readers, false, sql)
		if err == nil {
			t.Fatal("expected error when FileTextShown is unset")
		}
		if !strings.Contains(err.Error(), "FileTextShown is not set") || !strings.Contains(err.Error(), "source_diff") {
			t.Fatalf("error = %q, want real reason naming source_diff and FileTextShown", err.Error())
		}
	})

	t.Run("FileTextShown error", func(t *testing.T) {
		readers := h.readers()
		readers.FileTextShown = func(context.Context, recordrelations.FileText) error {
			return errors.New("credential ledger closed")
		}
		_, _, err := recordtest.Query(t.Context(), readers, false, sql)
		if err == nil {
			t.Fatal("expected error when FileTextShown fails")
		}
		if !strings.Contains(err.Error(), "credential ledger closed") || !strings.Contains(err.Error(), "source_diff") {
			t.Fatalf("error = %q, want real reason naming source_diff and underlying failure", err.Error())
		}
	})
}
