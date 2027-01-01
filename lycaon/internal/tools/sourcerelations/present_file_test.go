package sourcerelations_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// startState is a worker's folder at its start. It compares that with files the
// test holds as the folder now.
type startState struct {
	start, now map[string]string
	// noText are paths that the start holds no text for.
	noText map[string]bool
	err    error
	// stall ignores the context until closed, like a filesystem call that hung.
	stall chan struct{}
}

func (s *startState) wait() {
	if s.stall != nil {
		<-s.stall
	}
}

func (s *startState) TreeChanges(context.Context, tools.SourceTree) ([]workspacebaseline.Change, error) {
	s.wait()
	var out []workspacebaseline.Change
	paths := maps.Clone(s.start)
	maps.Copy(paths, s.now)
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		if kind := s.kind(path); kind != "" {
			out = append(out, workspacebaseline.Change{Path: path, Kind: kind})
		}
	}
	return out, s.err
}

func (s *startState) kind(path string) workspacebaseline.ChangeKind {
	before, held := s.start[path]
	after, holds := s.now[path]
	switch {
	case held && !holds:
		return workspacebaseline.ChangeDeleted
	case !held && holds:
		return workspacebaseline.ChangeCreated
	case before != after:
		return workspacebaseline.ChangeModified
	}
	return ""
}

func (s *startState) TreePathChange(_ context.Context, _ tools.SourceTree, path string) (workspacebaseline.PathComparison, error) {
	s.wait()
	_, held := s.start[path]
	_, holds := s.now[path]
	out := workspacebaseline.PathComparison{Kind: s.kind(path), Absent: !held && !holds}
	if out.Kind != "" {
		out.Before, out.HasBefore = s.start[path], !s.noText[path]
		out.After, out.HasAfter = s.now[path], true
	}
	return out, s.err
}

func (s *startState) TreeMovesUnchanged(_ context.Context, _ tools.SourceTree, moves []workspacebaseline.PathMove) (map[workspacebaseline.PathMove]bool, error) {
	out := map[workspacebaseline.PathMove]bool{}
	for _, move := range moves {
		out[move] = s.start[move.From] == s.now[move.To]
	}
	return out, s.err
}

// presentCase is a history and the folder as it is now, for one kind of reader.
type presentCase struct {
	t      *testing.T
	store  *sourceledger.Store
	tctx   tools.ToolContext
	worker bool
	state  *startState
	shown  []recordrelations.FileText
	refuse error
	ops    int
}

func newPresentCase(t *testing.T, worker bool, state *startState) *presentCase {
	t.Helper()
	store, _, _, tctx := newLedgerFixture(t)
	for path, text := range state.now {
		abs := filepath.Join(tctx.Source.Roots[0].Path, filepath.FromSlash(path))
		testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "file", os.WriteFile(abs, []byte(text), 0o644))
	}
	return &presentCase{t: t, store: store, tctx: tctx, worker: worker, state: state}
}

func (c *presentCase) branch() sourcebranch.ID {
	if c.worker {
		return "job-1"
	}
	return sourcebranch.Trunk
}

func (c *presentCase) record(session string, branch sourcebranch.ID, in sourceledger.RecordInput) {
	c.t.Helper()
	c.ops++
	in.RootID, in.ProjectID, in.BranchID, in.SessionID = "r1", "p1", branch, session
	in.Origin, in.OperationID = api.SourceChangeOriginAgent, fmt.Sprintf("op-%d", c.ops)
	in.TS = time.Date(2026, 12, 22, 1, 0, c.ops, 0, time.UTC)
	testutil.FailErr(c.t, "record", c.store.Record(c.t.Context(), in))
}

// before records a file that was there when the session began.
func (c *presentCase) before(path, text string) {
	c.record("earlier", sourcebranch.Trunk, sourceledger.RecordInput{RecordLocation: sourceledger.RecordLocation{Path: path}, Op: api.SourceChangeOpCreate, After: []byte(text)})
}

func (c *presentCase) begin() {
	_, err := c.store.Checkpoints.CreateStructuralCheckpoint(c.t.Context(), sourceledger.StructuralCheckpointInput{
		ProjectID: "p1", Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
	})
	testutil.FailErr(c.t, "begin", err)
}

func (c *presentCase) edit(path, before, after string) {
	c.record("s1", c.branch(), sourceledger.RecordInput{RecordLocation: sourceledger.RecordLocation{Path: path}, Op: api.SourceChangeOpWrite, Before: []byte(before), After: []byte(after)})
}

func (c *presentCase) move(from, to, text, kind string) {
	in := sourceledger.RecordInput{RecordLocation: sourceledger.RecordLocation{Path: to, FromPath: from, EntryKind: kind}, Op: api.SourceChangeOpRename}
	if text != "" {
		in.After = []byte(text)
	}
	c.record("s1", c.branch(), in)
}

func (c *presentCase) readers(budget time.Duration) *recordrelations.Readers {
	readers := &recordrelations.Readers{FileTextShown: func(_ context.Context, file recordrelations.FileText) error {
		c.shown = append(c.shown, file)
		return c.refuse
	}}
	cfg := sourcerelations.RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: c.tctx.Source.Roots[0], AllRoots: c.tctx.Source.Roots, Branch: c.branch(),
		OutputDir: c.tctx.Host.SessionOutputDir, History: c.tctx.Source.History, Readable: everyPath, TreeBudget: budget,
	}
	if c.worker {
		cfg.WorkspaceKind = api.SourceWorkspaceKindWorker
		cfg.WorkerTree = tools.SourceTree{BaselinePath: "start.db", BranchRoot: cfg.Root.Path, Roots: cfg.AllRoots}
		cfg.History.Tree = c.state
	}
	sourcerelations.BindRoot(readers, cfg)
	return readers
}

// diff is the change of a file as "-old +new" and the reasons of its gaps.
func (c *presentCase) diff(path, base, head string) (string, []string, error) {
	c.t.Helper()
	rows, gaps, err := c.readers(0).ReadRows(c.t.Context(), recordrelations.SourceDiff, recordrelations.Request{
		Equal: map[string]any{"path": path, "base_version_id": base, "head_version_id": head},
	})
	rel, _ := recordrelations.Lookup("source_diff")
	op, text := slices.Index(rel.Columns, "op"), slices.Index(rel.Columns, "text")
	var lines, reasons []string
	for _, row := range rows {
		lines = append(lines, fmt.Sprint(row.Values[op], row.Values[text]))
	}
	for _, gap := range gaps {
		reasons = append(reasons, string(gap.Reason))
	}
	return strings.Join(lines, " "), reasons, err
}

// A comparison with the present is one with the file in the reader's folder,
// through every move it made, for the main chat and for a worker.
func TestADiffToTheHeadIsTheFileAsItIsNow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start, now map[string]string
		history    func(c *presentCase)
		path       string
		want, back string
	}{
		{"its last recorded version", map[string]string{"a.go": "one\n"}, map[string]string{"a.go": "two\n"},
			func(c *presentCase) { c.edit("a.go", "one\n", "two\n") }, "a.go", "-one +two", "-two +one"},
		{"changed after its last recorded version", map[string]string{"a.go": "one\n"}, map[string]string{"a.go": "three\n"},
			func(c *presentCase) { c.edit("a.go", "one\n", "two\n") }, "a.go", "-one +three", "-three +one"},
		{"changed without any record", map[string]string{"a.go": "one\n"}, map[string]string{"a.go": "two\n"},
			func(*presentCase) {}, "a.go", "-one +two", "-two +one"},
		{"removed after its last recorded version", map[string]string{"a.go": "one\n"}, nil,
			func(c *presentCase) { c.edit("a.go", "one\n", "two\n") }, "a.go", "-one", "+one"},
		{"moved, then changed without a record", map[string]string{"old.go": "one\n"}, map[string]string{"new.go": "two\n"},
			func(c *presentCase) { c.move("old.go", "new.go", "one\n", "") }, "new.go", "-one +two", "-two +one"},
		{"moved and the same", map[string]string{"old.go": "one\n"}, map[string]string{"new.go": "one\n"},
			func(c *presentCase) { c.move("old.go", "new.go", "one\n", "") }, "new.go", "", ""},
	} {
		for _, worker := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/worker=%t", tc.name, worker), func(t *testing.T) {
				c := newPresentCase(t, worker, &startState{start: tc.start, now: tc.now})
				for path, text := range tc.start {
					c.before(path, text)
				}
				c.begin()
				tc.history(c)
				for direction, want := range map[[2]string]string{{"baseline", "head"}: tc.want, {"head", "baseline"}: tc.back, {"baseline", "current"}: tc.want, {"head", "current"}: ""} {
					got, gaps, err := c.diff(tc.path, direction[0], direction[1])
					testutil.FailErr(t, "source_diff", err)
					if got != want || len(gaps) > 0 {
						t.Errorf("%v = %q with gaps %v, want %q", direction, got, gaps, want)
					}
				}
			})
		}
	}
}

// What moved with its folder has no record of its own. Its start is at the place
// the folder came from.
func TestAWorkersFolderMoveIsFollowed(t *testing.T) {
	c := newPresentCase(t, true, &startState{
		start: map[string]string{"a/same.go": "same\n", "a/edited.go": "one\n", "gone.go": "x\n"},
		now:   map[string]string{"c/same.go": "same\n", "c/edited.go": "two\n", "c/new.go": "new\n"},
	})
	c.begin()
	c.move("a", "b", "", sourceledger.EntryKindDirectory)
	c.move("b", "c", "", sourceledger.EntryKindDirectory)
	for path, want := range map[string]string{"c/same.go": "", "c/edited.go": "-one +two", "c/new.go": "+new"} {
		if got, gaps, err := c.diff(path, "baseline", "head"); err != nil || got != want || len(gaps) > 0 {
			t.Errorf("%s = %q, gaps %v, %v, want %q", path, got, gaps, err, want)
		}
	}
	rows, gaps, err := c.readers(0).SourceFiles(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "source_files", err)
	unrecorded := map[string]int64{}
	for _, row := range rows {
		unrecorded[row.Path] = row.Unrecorded
	}
	want := map[string]int64{"c": 0, "a/edited.go": 1, "c/edited.go": 1, "c/new.go": 1, "gone.go": 1}
	if len(gaps) > 0 || !maps.Equal(unrecorded, want) {
		t.Errorf("files = %v, gaps %v, want %v", unrecorded, gaps, want)
	}
}

// A folder that cannot be compared is a gap with its reason, never a wait and
// never an answer that looks complete.
func TestAFolderThatCannotBeComparedIsAGap(t *testing.T) {
	for name, tc := range map[string]struct {
		state  *startState
		reason recordrelations.IncompleteReason
	}{
		"unreadable": {&startState{err: errors.New("unreadable")}, recordrelations.ReasonLedgerUnavailable},
		"stalled":    {&startState{stall: make(chan struct{})}, recordrelations.ReasonBudget},
		"no text":    {&startState{start: map[string]string{"a.go": "?"}, now: map[string]string{"a.go": "x\n"}, noText: map[string]bool{"a.go": true}}, recordrelations.ReasonLedgerUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.state.stall != nil {
				defer close(tc.state.stall)
			}
			c := newPresentCase(t, true, tc.state)
			c.begin()
			rows, gaps, err := c.readers(time.Millisecond).SourceDiff(t.Context(), recordrelations.Request{Equal: map[string]any{"path": "a.go", "base_version_id": "baseline", "head_version_id": "head"}})
			if err != nil || len(rows) > 0 || len(gaps) != 1 || gaps[0].Reason != tc.reason {
				t.Errorf("rows %v gaps %+v, %v, want %s", rows, gaps, err, tc.reason)
			}
		})
	}
}

// Text of a file is recorded as shown under the name that it had, also when the
// file has another name or other text now. Without that record it is not given.
func TestEveryTextOfAFileIsRecordedBeforeItIsGiven(t *testing.T) {
	for _, worker := range []bool{false, true} {
		t.Run(fmt.Sprintf("worker=%t", worker), func(t *testing.T) {
			c := newPresentCase(t, worker, &startState{start: map[string]string{".env": "TOKEN=old\n"}, now: map[string]string{"settings.txt": "TOKEN=new\n"}})
			c.before(".env", "TOKEN=old\n")
			c.begin()
			c.move(".env", "settings.txt", "TOKEN=old\n", "")
			got, _, err := c.diff("settings.txt", "baseline", "head")
			testutil.FailErr(t, "source_diff", err)
			want := []recordrelations.FileText{{RootID: "r1", Path: ".env", Text: "TOKEN=old\n"}, {RootID: "r1", Path: "settings.txt", Text: "TOKEN=new\n"}}
			if got != "-TOKEN=old +TOKEN=new" || !slices.Equal(c.shown, want) {
				t.Errorf("diff %q recorded %+v, want %+v", got, c.shown, want)
			}
			c.refuse = errors.New("no record")
			if got, _, err := c.diff("settings.txt", "baseline", "head"); err == nil || got != "" {
				t.Errorf("unrecorded text was given: %q", got)
			}
		})
	}
}

// shownCredentials records each credential file whose text is handed out.
type shownCredentials struct {
	tools.CredentialFiles
	reads []string
	err   error
}

func (s *shownCredentials) Delivered(_ context.Context, read tools.CredentialFileRead) error {
	s.reads = append(s.reads, read.Path+" "+read.Content)
	return s.err
}

// The file now has another value, so only the version can teach the old one.
// Without that record the version is not handed out.
func TestAnOldCredentialIsRecordedBeforeItsVersionIsGiven(t *testing.T) {
	c := newPresentCase(t, false, &startState{now: map[string]string{".env": "TOKEN=new\n"}})
	c.before(".env", "TOKEN=old\n")
	c.begin()
	c.edit(".env", "TOKEN=old\n", "TOKEN=new\n")
	rows, _, err := c.readers(0).SourceChanges(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "source_changes", err)
	first := slices.IndexFunc(rows, func(row recordrelations.SourceChangesRow) bool { return row.EffectKind == api.SourceChangeOpCreate })
	if first < 0 || rows[first].VersionPath == nil {
		t.Fatalf("rows = %+v, want the first version", rows)
	}
	outputDir := c.tctx.Host.SessionOutputDir
	rel, _ := sourcerelations.StoredVersionRel(outputDir, *rows[first].VersionPath)
	shown := &shownCredentials{err: errors.New("no record")}
	c.tctx.Effects.CredentialFiles = shown
	if path, _, err := sourcerelations.MaterializeVersionFile(t.Context(), c.tctx, positiveAuth("r1"), outputDir, rel); err == nil || path != "" {
		t.Errorf("unrecorded version was given: %q", path)
	}
	shown.reads, shown.err = nil, nil
	_, _, err = sourcerelations.MaterializeVersionFile(t.Context(), c.tctx, positiveAuth("r1"), outputDir, rel)
	testutil.FailErr(t, "version", err)
	if want := []string{".env TOKEN=old\n"}; !slices.Equal(shown.reads, want) {
		t.Errorf("recorded %q, want %q", shown.reads, want)
	}
}

// However the branches interleave, a reader is given the changes of its own
// branch.
func TestChangesAreThoseOfTheReadersBranch(t *testing.T) {
	for _, worker := range []bool{false, true} {
		t.Run(fmt.Sprintf("worker=%t", worker), func(t *testing.T) {
			c := newPresentCase(t, worker, &startState{})
			c.begin()
			own, other := c.branch(), sourcebranch.Trunk
			if !worker {
				other = "job-1"
			}
			for n := range 6 {
				path, branch := "own.go", own
				if n%2 == 1 {
					path, branch = "other.go", other
				}
				c.record("s1", branch, sourceledger.RecordInput{RecordLocation: sourceledger.RecordLocation{Path: path}, Op: api.SourceChangeOpWrite, After: fmt.Appendf(nil, "%d\n", n)})
			}
			rows, gaps, err := c.readers(0).SourceChanges(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "source_changes", err)
			for _, row := range rows {
				if row.Path != "own.go" {
					t.Errorf("row of another branch: %+v", row)
				}
			}
			if len(rows) != 3 || len(gaps) > 0 {
				t.Errorf("%d rows, gaps %v, want the 3 own changes", len(rows), gaps)
			}
		})
	}
}
