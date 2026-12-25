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
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// countedHistory counts what a read asks of the ledger.
type countedHistory struct {
	tools.SourceFileHistory
	texts, lookups, files int
}

func (h *countedHistory) ReadRestorableVersion(ctx context.Context, projectID, id string) (sourceledger.RestorableVersion, error) {
	h.texts++
	return h.SourceFileHistory.ReadRestorableVersion(ctx, projectID, id)
}

func (h *countedHistory) StoredVersions(ctx context.Context, projectID string, ids []string) (map[string]sourceledger.StoredVersion, error) {
	h.lookups++
	return h.SourceFileHistory.StoredVersions(ctx, projectID, ids)
}

func (h *countedHistory) QueryAttribution(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.AttributionResult, error) {
	h.files++
	return h.SourceFileHistory.QueryAttribution(ctx, projectID, branch, rootID, path)
}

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
	counted := &countedHistory{SourceFileHistory: store.History}
	history := tctx.Source.History
	history.Files = counted
	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: tctx.Source.Roots[0], AllRoots: tctx.Source.Roots,
		Branch: sourcebranch.Trunk, OutputDir: t.TempDir(), History: history, Readable: everyPath,
	})

	rows, _, err := readers.SourceChanges(t.Context(), recordrelations.Request{Columns: map[string]bool{"seq": true}})
	testutil.FailErr(t, "read the numbers", err)
	if len(rows) != files*edits || counted.texts != 0 || counted.lookups != 0 {
		t.Fatalf("%d rows, %d texts, %d lookups of versions nobody asked for", len(rows), counted.texts, counted.lookups)
	}
	rows, _, err = readers.SourceChanges(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read every column", err)
	if counted.texts != 0 || counted.lookups != 1 {
		t.Fatalf("%d texts and %d lookups for %d rows, want one lookup", counted.texts, counted.lookups, len(rows))
	}
	for _, row := range rows {
		if row.VersionPath == nil || (row.ParentVersionPath == nil) != (row.ChangeClass == "create") {
			t.Fatalf("change %d: version path %v, parent %v", row.Seq, row.VersionPath, row.ParentVersionPath)
		}
	}

	counted.files = 0
	lines, _, err := readers.SourceLines(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read lines", err)
	seen := map[string]bool{}
	for _, line := range lines {
		seen[line.Path] = true
	}
	if len(seen) != files || counted.files != files || counted.texts != files {
		t.Fatalf("lines of %d files from %d reads and %d texts, want %d files each read once", len(seen), counted.files, counted.texts, files)
	}

	for sql, want := range map[string]struct {
		answer string
		texts  int
	}{
		"SELECT path FROM source_lines LIMIT 1":                                         {"p/00.go", 1},
		"SELECT DISTINCT path FROM source_lines ORDER BY path DESC LIMIT 1":             {"p/11.go", files},
		"SELECT path, start_line FROM source_lines ORDER BY path, start_line LIMIT 1":   {"p/00.go|1", 1},
		"SELECT path FROM source_lines ORDER BY path DESC LIMIT 1":                      {"p/11.go", files},
		"SELECT path FROM source_lines WHERE start_line = 3 ORDER BY path LIMIT 1":      {"p/00.go", files},
		"SELECT count(*) FROM source_lines WHERE path = 'p/11.go' AND actor = 'nobody'": {"0", 1},
	} {
		counted.texts = 0
		out, _, err := recordtest.Query(t.Context(), readers, false, sql)
		testutil.FailErr(t, sql, err)
		if out != want.answer || counted.texts != want.texts {
			t.Errorf("%s: %q from %d texts, want %q from %d", sql, out, counted.texts, want.answer, want.texts)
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
