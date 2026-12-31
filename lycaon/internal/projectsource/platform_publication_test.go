//go:build darwin || linux

package projectsource

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPlatformPublicationPreservesHeldTargetAndAuthoritativeJournal(t *testing.T) {
	service, journal, path := preparedAgentWrite(t)
	old, err := os.Open(path)
	testutil.FailErr(t, "hold pre-publication file", err)
	defer old.Close()
	result, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path), Source: strings.NewReader("after"), Mode: 0600,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error {
			return os.Rename(path, path+".moved")
		},
	})
	testutil.FailErr(t, "publish through held parent", err)
	if result.Publication != fseffect.PublicationDurable || !result.Verified {
		t.Fatalf("actual publication = %v", result.Publication)
	}
	before, err := io.ReadAll(old)
	testutil.FailErr(t, "read held original", err)
	if string(before) != "before" {
		t.Fatalf("held target changed: %q", before)
	}
	// A caller failure after publication cannot erase the domain's actual effect.
	completionErr := errors.New("fixture completion failure")
	testutil.FailErr(t, "publish later user edit", os.WriteFile(path, []byte("later"), 0o600))
	err = journal.Finish(t.Context(), &result.Publication, completionErr)
	var applied *sourceeffect.AppliedError
	if !errors.As(err, &applied) || applied.OperationID != journal.ID() || !errors.Is(err, completionErr) {
		t.Fatalf("publication completion = %v", err)
	}
	after, err := os.ReadFile(path)
	testutil.FailErr(t, "reread later user edit", err)
	if string(after) != "later" {
		t.Fatalf("later user edit overwritten: %q", after)
	}
	row, found, err := service.Journal.load(t.Context(), journal.ID())
	testutil.FailErr(t, "read authoritative journal", err)
	if !found || row.Status != SourceMutationCommitted {
		t.Fatalf("journal lost completed publication: found=%v row=%+v", found, row)
	}
	var operations int
	testutil.FailErr(t, "count actual source operations", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM source_operations WHERE operation_key=?`, journal.ID()).Scan(&operations))
	if operations != 1 {
		t.Fatalf("source operations = %d", operations)
	}
}

func TestFailedPublicationCannotClaimMatchingBytes(t *testing.T) {
	service, journal, path := preparedAgentWrite(t)
	blocked := errors.New("publication stopped")
	result, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path), Source: strings.NewReader("after"), Mode: 0o600,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error {
			testutil.FailErr(t, "publish competing bytes", os.WriteFile(path, []byte("after"), 0o600))
			return blocked
		},
	})
	if result.Publication.Committed() || !errors.Is(err, blocked) {
		t.Fatalf("unexpected publication result=%+v err=%v", result, err)
	}
	err = journal.Finish(t.Context(), &result.Publication, err)
	var applied *sourceeffect.AppliedError
	if !errors.Is(err, blocked) || errors.As(err, &applied) {
		t.Fatalf("failed publication completion = %v", err)
	}
	row, found, err := service.Journal.load(t.Context(), journal.ID())
	testutil.FailErr(t, "read failed publication", err)
	if !found || row.Status != SourceMutationFailed {
		t.Fatalf("publication found=%v row=%+v", found, row)
	}
	var operations int
	testutil.FailErr(t, "count attributed changes", service.Journal.db.QueryRowContext(t.Context(),
		"SELECT count(*) FROM source_operations WHERE operation_key=?", journal.ID()).Scan(&operations))
	if operations != 0 {
		t.Fatalf("attributed %d changes to an uncommitted publication", operations)
	}
}
