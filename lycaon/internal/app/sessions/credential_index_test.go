package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
)

func attachCredentialRoot(t *testing.T, files *credentialFiles) string {
	t.Helper()
	root := t.TempDir()
	testutil.FailErr(t, "attach fixture root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{ID: "r1", ProjectID: "proj-1", Path: root, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached"}))
	return root
}

func awaitCredentials(ctx context.Context, files *credentialFiles) error {
	return files.Await(ctx, tools.CredentialWait{ProjectID: "proj-1"})
}

func TestCredentialStartupDefersDiscoveryUntilProviderAdmission(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	path := filepath.Join(root, ".env")
	testutil.FailErr(t, "write startup credential", os.WriteFile(path, []byte("TOKEN=before-admission-4411"), 0600))
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	if len(files.index.roots) != 0 || len(files.harvest.FileValues("proj-1")) != 0 || repochange.Coverage(root).Watching {
		t.Fatal("startup discovered project files or registered a filesystem watcher")
	}
	// A change before admission must be captured even without an active watcher.
	testutil.FailErr(t, "change credential before admission", os.WriteFile(path, []byte("TOKEN=at-admission-5522"), 0600))
	runtime := &security.Runtime{CredentialFiles: files}
	_, err := runtime.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "chat"})
	testutil.FailErr(t, "admit provider evidence", err)
	values := files.harvest.FileValues("proj-1")
	if len(values) != 1 || values[0].Secret() != "at-admission-5522" {
		t.Fatal("provider admission did not capture current credential evidence")
	}
	testutil.FailErr(t, "rotate admitted credential", os.WriteFile(path, []byte("TOKEN=after-admission-6633"), 0600))
	testutil.FailErr(t, "settle refresh", awaitCredentials(t.Context(), files))
	for _, value := range files.harvest.FileValues("proj-1") {
		if value.Secret() == "after-admission-6633" && !value.Retired {
			return
		}
	}
	t.Fatal("admission did not refresh the project's evidence")
}

func TestCredentialIndexPrecedesAnyDelivery(t *testing.T) {
	files := credentialFilesFixture(t, "managed-value-4411")
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	testutil.FailErr(t, "record model authorship", files.Authored(t.Context(), tools.AuthoredCredentialValues{ProjectID: "proj-1", RootID: "r1", Path: ".env", RootSessionID: "chat", SessionID: "chat", ToolCallID: "authored", Values: []string{"model-authored-5533"}}))
	body := "DB_PASSWORD=person-value-6622\nOTHER=managed-value-4411\nMODEL=model-authored-5533\n"
	testutil.FailErr(t, "write credential fixture", os.WriteFile(filepath.Join(root, ".env"), []byte(body), 0600))
	testutil.FailErr(t, "write template", os.WriteFile(filepath.Join(root, ".env.example"), []byte("DB_PASSWORD=template-value-9944"), 0600))
	exposure := 0
	files.exposure = func(context.Context, string, string) error { exposure++; return nil }
	testutil.FailErr(t, "admit project", awaitCredentials(t.Context(), files))
	got := files.harvest.FileValues("proj-1")
	if len(got) != 1 || got[0].Secret() != "person-value-6622" || exposure != 0 {
		t.Fatalf("evidence=%+v exposure=%d", got, exposure)
	}
	if len(files.harvest.FileValues("another-project")) != 0 {
		t.Fatal("file evidence crossed project scope")
	}
	if len(files.harvest.AllValues()) != 1 || len(files.harvest.ValuesForProject("proj-1")) != 1 {
		t.Fatal("unattributed or project screening omitted file evidence")
	}
}

func TestCredentialIndexRetainsRemovedBindings(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	path := filepath.Join(root, ".env")
	testutil.FailErr(t, "write first binding", os.WriteFile(path, []byte("DB_PASSWORD=first-value-4411"), 0600))
	testutil.FailErr(t, "admit root", awaitCredentials(t.Context(), files))
	testutil.FailErr(t, "rotate file binding", os.WriteFile(path, []byte("DB_PASSWORD=second-value-5533"), 0600))
	testutil.FailErr(t, "observe changed credential", awaitCredentials(t.Context(), files))
	values := files.harvest.FileValues("proj-1")
	retired, active := false, false
	for _, value := range values {
		retired = retired || value.Secret() == "first-value-4411" && value.Retired
		active = active || value.Secret() == "second-value-5533" && !value.Retired
	}
	if !retired || !active || len(values) != 2 {
		t.Fatalf("rotation evidence = %+v", values)
	}
	testutil.FailErr(t, "delete credential fixture", os.Remove(path))
	testutil.FailErr(t, "observe deletion", awaitCredentials(t.Context(), files))
	afterDelete := files.harvest.FileValues("proj-1")
	if len(afterDelete) != 2 {
		t.Fatalf("after deletion retained %d bindings, want exact 2: %+v", len(afterDelete), afterDelete)
	}
	retiredFirst, retiredSecond := false, false
	for _, value := range afterDelete {
		if !value.Retired {
			t.Fatalf("deleted file retained active binding: %+v", value)
		}
		if value.Secret() == "first-value-4411" {
			retiredFirst = true
		}
		if value.Secret() == "second-value-5533" {
			retiredSecond = true
		}
	}
	if !retiredFirst || !retiredSecond {
		t.Fatalf("after deletion missing retired original bindings (first=%v second=%v): %+v", retiredFirst, retiredSecond, afterDelete)
	}
}

func TestCredentialIndexWaitsForAnAppliedChange(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "admit root", awaitCredentials(t.Context(), files))
	release, err := files.index.access.Acquire(t.Context(), credentialRootKey("proj-1", "r1"))
	testutil.FailErr(t, "hold root access", err)
	defer release()
	testutil.FailErr(t, "write credential", os.WriteFile(filepath.Join(root, ".env"), []byte("DB_PASSWORD=held-value-7788"), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	// The runner holds the change off the queue while it waits for access.
	if err := awaitCredentials(ctx, files); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await during an unapplied change = %v", err)
	}
}

func TestCredentialIndexDoesNotFollowLinks(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	outside := filepath.Join(t.TempDir(), ".env")
	testutil.FailErr(t, "write outside fixture", os.WriteFile(outside, []byte("DB_PASSWORD=outside-value-7733"), 0600))
	testutil.FailErr(t, "link outside fixture", os.Symlink(outside, filepath.Join(root, ".env")))
	testutil.FailErr(t, "index root", awaitCredentials(t.Context(), files))
	if len(files.harvest.FileValues("proj-1")) != 0 {
		t.Fatal("symlink supplied credential evidence outside the root")
	}
}

func TestCredentialIndexFailedPassKeepsReadBindings(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "write readable credential", os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=read-before-failure-3311"), 0600))
	testutil.FailErr(t, "create nested fixture dir", os.Mkdir(filepath.Join(root, "z"), 0700))
	file, err := os.Create(filepath.Join(root, "z", ".env"))
	testutil.FailErr(t, "create oversize fixture", err)
	testutil.FailErr(t, "size fixture", file.Truncate(credentialFileBytes+1))
	testutil.FailErr(t, "close fixture", file.Close())
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	runtime := &security.Runtime{CredentialFiles: files}
	if _, err := runtime.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "chat"}); err == nil {
		t.Fatal("oversize credential capture was admitted")
	}
	if values := files.harvest.FileValues("proj-1"); len(values) != 1 || values[0].Secret() != "read-before-failure-3311" {
		t.Fatalf("failed pass dropped bindings it read: %+v", values)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := awaitCredentials(ctx, files); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled capture = %v", err)
	}
	testutil.FailErr(t, "repair file", os.WriteFile(filepath.Join(root, "z", ".env"), []byte("DB_PASSWORD=recovered-value-4411"), 0600))
	testutil.FailErr(t, "retry capture", awaitCredentials(t.Context(), files))
	recovered := false
	for _, value := range files.harvest.FileValues("proj-1") {
		recovered = recovered || strings.Contains(value.Secret(), "recovered") && !value.Retired
	}
	if !recovered {
		t.Fatal("recovery pass did not admit the repaired file")
	}
}

func TestCredentialIndexAnotherFileCannotRepairFailedCapture(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	file, err := os.Create(filepath.Join(root, ".env"))
	testutil.FailErr(t, "create oversize", err)
	testutil.FailErr(t, "size oversize", file.Truncate(credentialFileBytes+1))
	testutil.FailErr(t, "close oversize", file.Close())
	if err := awaitCredentials(t.Context(), files); err == nil {
		t.Fatal("capture succeeded")
	}
	testutil.FailErr(t, "write another credential", os.WriteFile(filepath.Join(root, ".env.local"), []byte("TOKEN=another-value-4411"), 0600))
	if err := awaitCredentials(t.Context(), files); err == nil {
		t.Fatal("failed root became ready")
	}
}

func TestCredentialIndexDecodesExplicitTextEncodings(t *testing.T) {
	for _, encoding := range []string{textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		t.Run(encoding, func(t *testing.T) {
			files := credentialFilesFixture(t)
			root := attachCredentialRoot(t, files)
			raw, err := textfile.EncodeBounded("TOKEN=encoded-person-value-4411", encoding, textfile.LimitsForRaw(credentialFileBytes))
			testutil.FailErr(t, "encode fixture", err)
			testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(root, ".env"), raw, 0600))
			testutil.FailErr(t, "capture encoded file", awaitCredentials(t.Context(), files))
			values := files.harvest.FileValues("proj-1")
			if len(values) != 1 || values[0].Secret() != "encoded-person-value-4411" {
				t.Fatal("encoded credential binding was not admitted")
			}
		})
	}
}

func TestCredentialIndexBatchesLargeRoots(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	for n := range credentialBatchFiles + 3 {
		dir := filepath.Join(root, fmt.Sprintf("d%03d", n))
		testutil.FailErr(t, "create fixture dir", os.Mkdir(dir, 0700))
		testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(dir, ".env"), []byte(fmt.Sprintf("TOKEN=batched-value-%04d", n)), 0600))
	}
	testutil.FailErr(t, "admit root", awaitCredentials(t.Context(), files))
	if got := len(files.harvest.FileValues("proj-1")); got != credentialBatchFiles+3 {
		t.Fatalf("bindings=%d", got)
	}
}

func TestCredentialIndexReplacementRetainsOnlyBindingsStillPresent(t *testing.T) {
	files := credentialFilesFixture(t)
	oldPath := t.TempDir()
	newPath := t.TempDir()
	testutil.FailErr(t, "attach draft root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: oldPath, Label: "draft", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "draft",
	}))
	const live = "TOKEN=active-fixture-4615"
	testutil.FailErr(t, "write old retained file", os.WriteFile(filepath.Join(oldPath, ".env"), []byte(live), 0600))
	testutil.FailErr(t, "write old removed file", os.WriteFile(filepath.Join(oldPath, ".env.local"), []byte("TOKEN=removed-fixture-8531"), 0600))
	testutil.FailErr(t, "admit draft", awaitCredentials(t.Context(), files))
	testutil.FailErr(t, "write retained file", os.WriteFile(filepath.Join(newPath, ".env"), []byte(live), 0600))
	testutil.FailErr(t, "promote draft root", files.queries.PromoteProjectRoot(t.Context(), db.PromoteProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: newPath, Label: "attached",
	}))
	testutil.FailErr(t, "admit promoted root", awaitCredentials(t.Context(), files))
	testutil.FailErr(t, "drain work", files.closeCredentialIndex(t.Context()))

	got := map[string]bool{}
	for _, value := range files.harvest.FileValues("proj-1") {
		got[value.Secret()] = value.Retired
	}
	if retired, found := got["active-fixture-4615"]; len(got) != 2 || !found || retired || !got["removed-fixture-8531"] {
		t.Fatal("the replacement root did not preserve current and removed bindings")
	}
}

func TestCredentialIndexRejectsPreDeletionRootSnapshot(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "write credential", os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=forgotten-fixture-6132"), 0600))
	rows, err := files.queries.ListProjectRoots(t.Context(), "proj-1")
	testutil.FailErr(t, "capture roots before deletion", err)
	testutil.FailErr(t, "forget project", files.ForgetProject(t.Context(), "proj-1"))
	if roots := files.index.reconcileRoots(t.Context(), "proj-1", rows); len(roots) != 0 {
		t.Fatal("deletion did not fence admission from the earlier snapshot")
	}
	testutil.FailErr(t, "drain work", files.closeCredentialIndex(t.Context()))
	if len(files.harvest.FileValues("proj-1")) != 0 {
		t.Fatal("deleted project published credential evidence")
	}
}

func TestCredentialFilesCurrentAnswersWithoutWaiting(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	path := filepath.Join(root, ".env")
	testutil.FailErr(t, "write credential", os.WriteFile(path, []byte("TOKEN=initial-value-4411"), 0600))

	// Before admission, the project is not current and Current must not wait.
	current, err := files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "check before admission", err)
	if current {
		t.Fatal("unadmitted project reported current")
	}

	// After Await, every admitted root is current. A file read in the clock tick
	// of its last change never is, so let that tick pass.
	repochangetest.Settle(t, root)
	testutil.FailErr(t, "admit root", awaitCredentials(t.Context(), files))
	current, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "check after admission", err)
	if !current {
		t.Fatal("admitted settled project reported not current")
	}

	// While an active refresh is blocked on the root access lock, Current
	// returns false immediately without waiting for the refresh to finish.
	release, err := files.index.access.Acquire(t.Context(), credentialRootKey("proj-1", "r1"))
	testutil.FailErr(t, "hold root access", err)
	release = sync.OnceFunc(release)
	defer release()
	testutil.FailErr(t, "update credential", os.WriteFile(path, []byte("TOKEN=updated-value-5522"), 0600))

	refreshDone := make(chan error, 1)
	go func() {
		refreshDone <- awaitCredentials(t.Context(), files)
	}()
	testutil.WaitFor(t, "active refresh waiting on root access", func() bool {
		files.index.mu.Lock()
		defer files.index.mu.Unlock()
		r := files.index.roots[credentialRootKey("proj-1", "r1")]
		return r != nil && r.running
	})

	current, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "check while active refresh blocked", err)
	if current {
		t.Fatal("project with active blocked refresh reported current")
	}
	select {
	case err := <-refreshDone:
		t.Fatalf("refresh finished while root access lock was still held: %v", err)
	default:
	}

	repochangetest.Settle(t, root)
	release()
	testutil.FailErr(t, "settle active refresh", testutil.Receive(t, "active refresh done", refreshDone))
	current, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "check after settle", err)
	if !current {
		t.Fatal("settled project reported not current after refresh")
	}
}
