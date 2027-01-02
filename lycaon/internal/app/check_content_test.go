package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// The host says that a check's subject is as it was only where it read that
// subject now, and it reads it once for a statement.
func TestCheckContentIsWhatIsThereNow(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	write("report.txt", "one\n")
	write("gone.txt", "one\n")
	write(".env", "one\n")
	write(".ENV", "one\n")
	testutil.FailErr(t, "symlink to .env", os.Symlink(".env", filepath.Join(dir, "link.txt")))

	ledger := sourceledger.New(testdbfixture.Open(t, "store.db"), t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true}},
	})
	var tctx tools.ToolContext
	tctx.Identity.Agent, tctx.Identity.SessionID = toolprofiles.DefaultToolProfileID, "session"
	tctx.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	tctx.Source.ActiveRootID, tctx.Source.SourceWorkspaceKind = "r1", api.SourceWorkspaceKindProject
	tctx.Source.Observations = ledger.Inventory

	revision, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, dir)
	if revision == "" || root == "" {
		t.Fatal("the fixture's source tree has no identity")
	}
	file := func(name string) progress.VerificationArtifact {
		return progress.VerificationArtifact{Kind: progress.VerificationArtifactFile, Identity: name, Version: textfile.SHA256([]byte("one\n"))}
	}
	tree := progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: root, Version: revision}
	deployment := progress.VerificationArtifact{Kind: progress.VerificationArtifactDeployment, Identity: "site", Version: "1"}

	now := checkContent(boundary, tctx)
	statement := recordrelations.WithStatementScope(t.Context())
	t.Cleanup(recordrelations.StatementScopeFrom(statement).Close)
	for step, want := range []map[progress.VerificationArtifact][2]bool{
		{file("report.txt"): {true, true}, file("gone.txt"): {true, true}, file(".env"): {false, false}, file(".ENV"): {false, false}, file("link.txt"): {false, false}, tree: {true, true}, deployment: {false, false}},
		{file("report.txt"): {true, false}, file("gone.txt"): {true, false}, file(".env"): {false, false}, file(".ENV"): {false, false}, file("link.txt"): {false, false}, tree: {true, false}, deployment: {false, false}},
	} {
		if step == 1 {
			write("report.txt", "two\n")
			testutil.FailErr(t, "remove a subject", os.Remove(filepath.Join(dir, "gone.txt")))
		}
		for declared, state := range want {
			found, known, err := now(t.Context(), declared)
			testutil.FailErr(t, "read "+declared.Identity, err)
			if known != state[0] || known && (found == declared) != state[1] {
				t.Errorf("step %d, %s %s: known=%v found=%+v, want known, same = %v", step, declared.Kind, declared.Identity, known, found, state)
			}
			found, known, err = now(statement, declared)
			testutil.FailErr(t, "read "+declared.Identity+" in the statement", err)
			if known != want[declared][0] || known && found != declared {
				t.Errorf("step %d, %s %s: the statement's answer changed to %+v", step, declared.Kind, declared.Identity, found)
			}
		}
	}
}
