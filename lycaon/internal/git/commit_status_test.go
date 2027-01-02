package git

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCommitStatusPreservesPathsAndStructuredStates(t *testing.T) {
	t.Parallel()
	raw := strings.Join([]string{
		"# branch.oid abc123", "# branch.head main",
		"1 .M N... 100644 100644 100644 aaa aaa  leading and trailing ",
		"2 R. N... 100644 100644 100644 aaa aaa R100 new\nname", "old\tname",
		"u UU N... 100644 100644 100644 100644 aaa bbb ccc conflict",
		"1 .M S.MU 160000 160000 160000 aaa aaa submodule",
		"? :(glob)*.txt", "",
	}, "\x00")
	status, err := parseCommitStatus([]byte(raw))
	testutil.FailErr(t, "parse status", err)
	if status.Head != "abc123" || len(status.Files) != 5 {
		t.Fatalf("status=%+v", status)
	}
	if status.Files[0].Path != " leading and trailing " || status.Files[1].Path != "new\nname" || status.Files[1].FromPath != "old\tname" {
		t.Fatalf("paths changed: %+v", status.Files)
	}
	if status.Files[2].Status != "UU" || status.Files[3].Submodule != "S.MU" || status.Files[4].Path != ":(glob)*.txt" {
		t.Fatalf("facts changed: %+v", status.Files)
	}
}

func TestCommitStatusRejectsIncompleteProtocol(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"? file\x00", "# branch.oid abc\x00x unknown\x00", "# branch.oid abc\x002 R. N... 100644 100644 100644 a a R100 dest\x00"} {
		if _, err := parseCommitStatus([]byte(raw)); err == nil {
			t.Fatalf("accepted incomplete status %q", raw)
		}
	}
	status, err := parseCommitStatus([]byte("# branch.oid (initial)\x00? new\x00"))
	testutil.FailErr(t, "parse unborn", err)
	if status.Head != "" || len(status.Files) != 1 {
		t.Fatalf("unborn=%+v", status)
	}
}

func parseCommitStatus(raw []byte) (CommitStatus, error) {
	var p commitStatusParser
	for _, record := range strings.Split(string(raw), "\x00") {
		if err := p.record([]byte(record)); err != nil {
			return CommitStatus{}, err
		}
	}
	return p.finish()
}

func TestOperationStatusIgnoresUnchangedPreexistingConflictsOnFailure(t *testing.T) {
	t.Parallel()
	before := RepositoryState{
		Head:      "aaa",
		Index:     "idx1",
		Conflicts: []string{"old.txt"},
	}
	after := RepositoryState{
		Head:      "aaa",
		Index:     "idx1",
		Conflicts: []string{"old.txt"},
	}
	if got := operationStatus(before, after, 128, nil); got != OperationFailed {
		t.Fatalf("operationStatus with unchanged preexisting conflict and exit 128 = %v, want %v", got, OperationFailed)
	}
	// A new conflict in the same file with changed conflict entries must report OperationConflicts.
	beforeSame := RepositoryState{
		Head:            "aaa",
		Index:           "idx1",
		Conflicts:       []string{"same.txt"},
		ConflictEntries: []string{"100644 1111 1\tsame.txt"},
	}
	afterSame := RepositoryState{
		Head:            "aaa",
		Index:           "idx2",
		Conflicts:       []string{"same.txt"},
		ConflictEntries: []string{"100644 2222 1\tsame.txt"},
	}
	if got := operationStatus(beforeSame, afterSame, 0, nil); got != OperationConflicts {
		t.Fatalf("operationStatus with changed conflict entry in same file = %v, want %v", got, OperationConflicts)
	}
}

func TestOperationStatusSucceededContract(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status OperationStatus
		want   bool
	}{
		{OperationCompleted, true},
		{OperationNoOp, true},
		{OperationConflicts, false},
		{OperationFailed, false},
		{OperationStatus(""), false},
		{OperationStatus("undeclared"), false},
	}
	for _, tc := range cases {
		if got := tc.status.Succeeded(); got != tc.want {
			t.Errorf("OperationStatus(%q).Succeeded() = %v, want %v", tc.status, got, tc.want)
		}
	}
}
