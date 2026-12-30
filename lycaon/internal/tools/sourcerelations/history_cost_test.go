package sourcerelations_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// Reading the list of changes loads no saved text, however long the list is.
func TestSourceChangesLoadNoText(t *testing.T) {
	const files, edits = 12, 25
	store, _, _, tctx := newLedgerFixture(t)
	at := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	for file := range files {
		var before []byte
		for edit := range edits {
			after := fmt.Appendf(nil, "package p%d\n\nconst N = %d\n", file, edit)
			op := api.SourceChangeOpWrite
			if edit == 0 {
				op = api.SourceChangeOpCreate
			}
			testutil.FailErr(t, "record", store.Record(t.Context(), sourceledger.RecordInput{
				RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: fmt.Sprintf("p/%02d.go", file), EntryKind: sourceledger.EntryKindFile},
				ProjectID:      "p1", Op: op, Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolName: "edit",
				Before: before, After: after, TS: at,
			}))
			before = after
		}
	}
	visitedFiles := 0
	cfg := sourcerelations.RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: tctx.Source.Roots[0], AllRoots: tctx.Source.Roots,
		Branch: sourcebranch.Trunk, OutputDir: t.TempDir(), History: tctx.Source.History,
		Readable: func(context.Context) (func(string) bool, error) {
			return func(string) bool {
				visitedFiles++
				return true
			}, nil
		},
	}
	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, cfg)
	var reads sourcerelations.SnapshotReads
	counted := reads.Readers(cfg)
	seq := recordrelations.Request{Columns: map[string]bool{"seq": true}}

	rows, _, err := readers.SourceChanges(t.Context(), seq)
	testutil.FailErr(t, "read the numbers", err)
	if len(rows) != files*edits {
		t.Fatalf("%d rows, want %d", len(rows), files*edits)
	}
	for _, row := range rows {
		if row.VersionPath != nil || row.ParentVersionPath != nil {
			t.Fatalf("change %d populated version paths when only seq was requested", row.Seq)
		}
	}
	rows, _, err = readers.SourceChanges(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read every column", err)
	if len(rows) != files*edits {
		t.Fatalf("%d rows, want %d", len(rows), files*edits)
	}
	for _, row := range rows {
		if row.VersionPath == nil || (row.ParentVersionPath == nil) != (row.ChangeClass == "create") {
			t.Fatalf("change %d: version path %v, parent %v", row.Seq, row.VersionPath, row.ParentVersionPath)
		}
	}

	for _, tc := range []struct {
		request recordrelations.Request
		lookups int
	}{
		{seq, 0},
		{recordrelations.Request{}, 1},
	} {
		reads = sourcerelations.SnapshotReads{}
		changes, _, err := counted.SourceChanges(t.Context(), tc.request)
		testutil.FailErr(t, "count change reads", err)
		if len(changes) != files*edits || reads.Texts != 0 || reads.Lookups != tc.lookups {
			t.Fatalf("columns %v: %d rows, %+v, want %d rows, no texts and %d lookups", tc.request.Columns, len(changes), reads, files*edits, tc.lookups)
		}
	}

	visitedFiles = 0
	lines, _, err := readers.SourceLines(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read lines", err)
	seen := map[string]bool{}
	for _, line := range lines {
		seen[line.Path] = true
	}
	if len(seen) != files || visitedFiles != files {
		t.Fatalf("lines of %d files from %d visited files, want %d files each visited once", len(seen), visitedFiles, files)
	}

	reads = sourcerelations.SnapshotReads{}
	measured, _, err := counted.SourceLines(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "count line reads", err)
	if len(measured) != len(lines) || reads.Texts != files || reads.Attributions != files {
		t.Fatalf("%d rows, %+v, want %d rows and one text and attribution per file", len(measured), reads, len(lines))
	}

	for sql, want := range map[string]struct {
		answer string
		visits int
	}{
		"SELECT path FROM source_lines LIMIT 1":                                         {"p/00.go", 1},
		"SELECT DISTINCT path FROM source_lines ORDER BY path DESC LIMIT 1":             {"p/11.go", files},
		"SELECT path, start_line FROM source_lines ORDER BY path, start_line LIMIT 1":   {"p/00.go|1", 1},
		"SELECT path FROM source_lines ORDER BY path DESC LIMIT 1":                      {"p/11.go", files},
		"SELECT path FROM source_lines WHERE start_line = 3 ORDER BY path LIMIT 1":      {"p/00.go", files},
		"SELECT count(*) FROM source_lines WHERE path = 'p/11.go' AND actor = 'nobody'": {"0", 1},
	} {
		visitedFiles = 0
		out, _, err := recordtest.Query(t.Context(), readers, false, sql)
		testutil.FailErr(t, sql, err)
		if out != want.answer || visitedFiles != want.visits {
			t.Errorf("%s: %q from %d visits, want %q from %d", sql, out, visitedFiles, want.answer, want.visits)
		}
		reads = sourcerelations.SnapshotReads{}
		got, _, err := recordtest.Query(t.Context(), counted, false, sql)
		testutil.FailErr(t, sql, err)
		if got != want.answer || reads.Texts != want.visits || reads.Attributions != want.visits {
			t.Errorf("%s: %q, %+v, want %q from %d text and attribution reads", sql, got, reads, want.answer, want.visits)
		}
	}
}

// A version is offered only while its bytes are stored.
func TestChangeWithoutStoredBytesHasNoVersionPath(t *testing.T) {
	f := newVersionFixture(t)
	if !strings.Contains(*f.edited.VersionPath, f.edited.Path) {
		t.Fatalf("version path = %q", *f.edited.VersionPath)
	}
	history := f.tctx.Source.History.Files
	stored, err := history.StoredVersions(t.Context(), "p1", []string{*f.edited.VersionId, *f.created.VersionId, "unknown"})
	testutil.FailErr(t, "stored versions", err)
	if len(stored) != 2 {
		t.Fatalf("stored = %+v, want the two recorded versions", stored)
	}
	stored, err = history.StoredVersions(t.Context(), "p2", []string{*f.edited.VersionId})
	testutil.FailErr(t, "stored versions of another project", err)
	if len(stored) != 0 {
		t.Fatalf("another project reads %+v", stored)
	}
}
