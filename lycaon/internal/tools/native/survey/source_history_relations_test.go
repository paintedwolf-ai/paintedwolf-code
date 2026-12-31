package survey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func (h *historyHarness) history(args map[string]any) sourceHistoryResponse {
	h.t.Helper()
	out, err := h.tool.Run(h.t.Context(), args, h.tctx)
	testutil.FailErr(h.t, fmt.Sprintf("source_history %v", args), err)
	var resp sourceHistoryResponse
	testutil.FailErr(h.t, "decode source_history", json.Unmarshal([]byte(out), &resp))
	return resp
}

func (h *historyHarness) relations() *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: historyProject, SessionID: historySession,
		Root: h.tctx.Source.Roots[0], AllRoots: h.tctx.Source.Roots,
		Branch: sourcebranch.Trunk, OutputDir: h.tctx.Host.SessionOutputDir, History: h.tctx.Source.History,
		Readable: func(context.Context) (func(string) bool, error) { return func(string) bool { return true }, nil },
	})
	return readers
}

// relationRows reads one relation completely.
func relationRows[T any](t *testing.T, read func(context.Context, recordrelations.Request) ([]T, []recordrelations.Incomplete, error), equal map[string]any) []T {
	t.Helper()
	rows, gaps, err := read(t.Context(), recordrelations.Request{Equal: equal})
	testutil.FailErr(t, fmt.Sprintf("read relation %v", equal), err)
	if len(gaps) != 0 {
		t.Fatalf("read %v is incomplete: %+v", equal, gaps)
	}
	return rows
}

func columnText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func columnNumber(value *int64) int {
	if value == nil {
		return 0
	}
	return int(*value)
}

// stampOf writes a relation's time the way source_history prints one.
func stampOf(t *testing.T, value string) string {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, value)
	testutil.FailErr(t, "parse the relation's time", err)
	return at.UTC().Format(sourceview.StampTimeLayout)
}

func readsFirstRoot() sourcerelations.VersionAuthority {
	return sourcerelations.VersionAuthority{
		Reach:           &recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{VisibleRoots: map[string]bool{"r1": true}}},
		AssertReadScope: func(context.Context, string, string, string) error { return nil },
	}
}

// changedProject holds one file for each way a session finds a file changed:
// edited twice, created, moved and edited, deleted, and written by the user.
func changedProject(t *testing.T) *historyHarness {
	t.Helper()
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{path: "kept.go", content: "one\ntwo\nthree\n", session: "s0", op: api.SourceChangeOpCreate})
	h.record(effectSeed{path: "old.go", content: "body\n", session: "s0", op: api.SourceChangeOpCreate})
	h.record(effectSeed{path: "gone.go", content: "leaves\n", session: "s0", op: api.SourceChangeOpCreate})
	h.beginSession(historySession)
	h.record(effectSeed{path: "kept.go", before: "one\ntwo\nthree\n", content: "one\nTWO\nthree\n"})
	h.record(effectSeed{path: "kept.go", before: "one\nTWO\nthree\n", content: "one\nTWO\nthree\nfour\n"})
	h.record(effectSeed{path: "created.go", content: "first\n", op: api.SourceChangeOpCreate})
	h.record(effectSeed{path: "created.go", before: "first\n", content: "first\nsecond\n"})
	h.record(effectSeed{path: "moved.go", fromPath: "old.go", op: api.SourceChangeOpRename})
	h.record(effectSeed{path: "moved.go", before: "body\n", content: "body changed\n"})
	h.record(effectSeed{path: "user.go", content: "theirs\n", origin: api.SourceChangeOriginUser, op: api.SourceChangeOpCreate})
	h.remove("gone.go", sourcebranch.Trunk)
	for path, content := range map[string]string{"kept.go": "one\nTWO\nthree\nfour\n", "created.go": "first\nsecond\n", "moved.go": "body changed\n", "user.go": "theirs\n"} {
		h.writeFile(path, content)
	}
	return h
}

func TestSourceRelationsHoldWhatSourceHistoryAnswers(t *testing.T) {
	h := changedProject(t)
	h.tctx.Host.SessionOutputDir = t.TempDir()
	readers := h.relations()
	livePaths := []string{"kept.go", "created.go", "moved.go", "user.go"}
	changes := relationRows(t, readers.SourceChanges, nil)

	t.Run("overview", func(t *testing.T) {
		type file struct {
			path, actor string
			effects     int
			op, at      string
		}
		var fromTool, fromRelation []file
		for _, f := range h.history(map[string]any{"mode": "overview"}).Files {
			fromTool = append(fromTool, file{f.Path, f.Actor, f.Effects, f.Op, f.At})
		}
		for _, f := range relationRows(t, readers.SourceFiles, nil) {
			newest := newestChange(changes, f.Path)
			fromRelation = append(fromRelation, file{f.Path, columnText(f.LastActor), int(f.ChangeCount), string(newest.EffectKind), stampOf(t, newest.Timestamp)})
		}
		expectSameRows(t, 5, fromTool, fromRelation)
	})
	t.Run("effects", func(t *testing.T) {
		for _, path := range livePaths {
			var fromRelation []sourceHistoryEffect
			for _, c := range slices.Backward(changes) {
				if c.Path != path && (path != "moved.go" || c.Path != "old.go") {
					continue
				}
				fromRelation = append(fromRelation, sourceHistoryEffect{
					Actor: c.Actor, Detail: columnText(c.Detail), Op: string(c.EffectKind), At: stampOf(t, c.Timestamp), Turn: columnNumber(c.Turn),
					Tool: columnText(c.Tool), Cause: columnText(c.Cause), VersionID: columnText(c.VersionId), Ordinal: c.Seq, FromPath: columnText(c.FromPath),
				})
			}
			expectSameRows(t, 1, h.history(map[string]any{"mode": "effects", "path": path}).Effects, fromRelation)
		}
	})
	t.Run("lines", func(t *testing.T) {
		for _, path := range livePaths {
			var fromRelation []sourceHistoryInterval
			for _, l := range relationRows(t, readers.SourceLines, map[string]any{"path": path}) {
				if l.Actor == string(sourceledger.ActorUnknown) {
					continue // The tool says this in a note about all lines it leaves out.
				}
				fromRelation = append(fromRelation, sourceHistoryInterval{
					StartLine: int(l.StartLine), EndLine: int(l.EndLine), Actor: l.Actor,
					Detail: columnText(l.Detail), Turn: columnNumber(l.Turn), At: stampOf(t, columnText(l.At)),
				})
			}
			expectSameRows(t, 1, h.history(map[string]any{"mode": "lines", "path": path}).Intervals, fromRelation)
		}
	})
	t.Run("mine", func(t *testing.T) {
		var fromRelation []string
		for _, c := range changes {
			if c.Actor != string(sourceledger.ActorYou) {
				continue
			}
			for _, path := range []string{c.Path, columnText(c.FromPath)} {
				if path != "" && !slices.Contains(fromRelation, path) {
					fromRelation = append(fromRelation, path)
				}
			}
		}
		fromTool := h.history(map[string]any{"mode": "mine"}).Paths
		slices.Sort(fromTool)
		slices.Sort(fromRelation)
		expectSameRows(t, 5, fromTool, fromRelation)
	})
	t.Run("version", func(t *testing.T) {
		compared := map[string]bool{}
		for _, c := range changes {
			if c.VersionPath == nil || !slices.Contains(livePaths, c.Path) {
				continue
			}
			rel, _ := sourcerelations.StoredVersionRel(h.tctx.Host.SessionOutputDir, *c.VersionPath)
			file, _, err := sourcerelations.MaterializeVersionFile(t.Context(), h.tctx, readsFirstRoot(), h.tctx.Host.SessionOutputDir, rel)
			testutil.FailErr(t, "write version file", err)
			text, err := os.ReadFile(file)
			testutil.FailErr(t, "read version file", err)
			page, _, _, _ := PaginateLines(string(text), 1, 200)
			answer := h.history(map[string]any{"mode": "version", "path": c.Path, "version_id": *c.VersionId})
			if want := hostmarker.FormatNumberedLines(page, 1); answer.Content != want {
				t.Errorf("%s at %s: tool %q, version file %q", c.Path, *c.VersionId, answer.Content, want)
			}
			compared[c.Path] = true
		}
		for _, path := range livePaths {
			if !compared[path] {
				t.Fatalf("missing version comparison for %q (compared %v)", path, compared)
			}
		}
	})
	t.Run("diff", func(t *testing.T) {
		for _, path := range append(slices.Clone(livePaths), "gone.go") {
			var removed, added []string
			for _, row := range relationRows(t, readers.SourceDiff, map[string]any{"path": path, "base_version_id": "baseline", "head_version_id": "head"}) {
				if row.Op == "-" {
					removed = append(removed, row.Text)
				} else {
					added = append(added, row.Text)
				}
			}
			toolRemoved, toolAdded := diffChanges(h.history(map[string]any{"mode": "diff", "path": path}).Diff)
			if len(toolRemoved)+len(toolAdded) == 0 {
				t.Fatalf("%s: source_history states no change", path)
			}
			if !slices.Equal(removed, toolRemoved) || !slices.Equal(added, toolAdded) {
				t.Errorf("%s: relation -%q +%q, tool -%q +%q", path, removed, added, toolRemoved, toolAdded)
			}
		}
	})
}

func newestChange(changes []recordrelations.SourceChangesRow, path string) recordrelations.SourceChangesRow {
	for _, c := range slices.Backward(changes) {
		if c.Path == path {
			return c
		}
	}
	return recordrelations.SourceChangesRow{}
}

func expectSameRows[T any](t *testing.T, atLeast int, fromTool, fromRelation []T) {
	t.Helper()
	if len(fromTool) < atLeast {
		t.Fatalf("source_history answered %d rows, want at least %d", len(fromTool), atLeast)
	}
	if !reflect.DeepEqual(fromTool, fromRelation) {
		t.Errorf("source_history: %+v\nrelation: %+v", fromTool, fromRelation)
	}
}

// Text that cannot be compared must not read as an empty file.
func TestSourceDiffStatesATextItCannotCompare(t *testing.T) {
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{path: "image.bin", content: "\x00\xff\x00", session: "s0", op: api.SourceChangeOpCreate})
	h.beginSession(historySession)
	h.record(effectSeed{path: "image.bin", content: "now text\n"})
	rows, gaps, err := h.relations().SourceDiff(t.Context(), recordrelations.Request{Equal: map[string]any{
		"path": "image.bin", "base_version_id": "baseline", "head_version_id": "head",
	}})
	testutil.FailErr(t, "read source_diff", err)
	want := []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: "image.bin", Count: 1}}
	if len(rows) != 0 || !reflect.DeepEqual(gaps, want) {
		t.Fatalf("rows = %+v, gaps = %+v, want %+v", rows, gaps, want)
	}
}

// A file this session created had no text when the session began.
func TestBaselineFileOfACreatedFileIsNotItsPresentText(t *testing.T) {
	h := changedProject(t)
	_, _, err := sourcerelations.MaterializeVersionFile(t.Context(), h.tctx, readsFirstRoot(), t.TempDir(), "versions/baseline/root/created.go")
	if _, lost := sourcerelations.IsVersionNotRetained(err); !lost {
		t.Fatalf("baseline of a created file = %v, want no file", err)
	}
}

type failingHeadHistory struct {
	tools.SourceFileHistory
	err error
}

func (f failingHeadHistory) ResolveHead(context.Context, string, sourcebranch.ID, string, string) (sourceledger.BranchHead, error) {
	return sourceledger.BranchHead{}, f.err
}

func TestSourceHistoryDiffPreservesResolveHeadStoreErrors(t *testing.T) {
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{path: "a.go", content: "one\n", session: "s0", op: api.SourceChangeOpCreate})
	first := h.head("a.go").VersionID
	h.writeFile("a.go", "one\n")

	storeErr := errors.New("history database busy")
	h.tctx.Source.History.Files = failingHeadHistory{SourceFileHistory: h.tctx.Source.History.Files, err: storeErr}
	_, err := h.diff(map[string]any{"path": "a.go", "version_id": first, "base_version_id": "head"})
	if !errors.Is(err, storeErr) {
		t.Fatalf("err = %v, want wrapped %v", err, storeErr)
	}
	var reject *toolrejection.ToolReject
	if errors.As(err, &reject) {
		t.Fatalf("store error became tool rejection %+v", reject)
	}
}

func TestSourceHistoryDiffRejectsCrossRootVersionWithSameRelativePath(t *testing.T) {
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{root: "r1", path: "shared.go", content: "root one\n", session: "s0", op: api.SourceChangeOpCreate})
	r1Head := h.head("shared.go").VersionID
	h.record(effectSeed{root: "r2", path: "shared.go", content: "root two\n", session: "s0", op: api.SourceChangeOpCreate})
	r2Head, err := h.store.History.ResolveHead(t.Context(), historyProject, sourcebranch.Trunk, "r2", "shared.go")
	testutil.FailErr(t, "resolve r2 head", err)
	h.writeFile("shared.go", "root one\n")

	_, err = h.diff(map[string]any{"path": "shared.go", "version_id": r2Head.VersionID})
	expectReject(t, err, "SOURCE_VERSION_PATH_MISMATCH")

	_, err = h.diff(map[string]any{"path": "shared.go", "version_id": r1Head, "base_version_id": r2Head.VersionID})
	expectReject(t, err, "SOURCE_VERSION_PATH_MISMATCH")
}
