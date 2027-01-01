package sessions

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func buildEightDirNestedCheckoutFixture(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"a", "b", "c"} {
		checkout := filepath.Join(root, "worktrees", name)
		testutil.FailErr(t, "mkdir checkout", os.MkdirAll(filepath.Join(checkout, "deep"), 0o700))
		testutil.FailErr(t, "write .git pointer", os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: ../main/.git\n"), 0o600))
		testutil.FailErr(t, "write checkout .env", os.WriteFile(filepath.Join(checkout, "deep", ".env"), []byte("TOKEN=checkout-"+name+"-initial-1111\n"), 0o600))
	}
	testutil.FailErr(t, "write status.md", os.WriteFile(filepath.Join(root, "status.md"), []byte("ready\n"), 0o600))
	repochangetest.Settle(t, root)
}

// credentialRootCounters reads a root's completed full passes and cumulative
// walk work.
type credentialRootCounters struct {
	Passes              int
	TotalDirectories    int64
	TotalCandidateOpens int64
}

func rootCounters(files *credentialFiles, projectID, rootID string) credentialRootCounters {
	files.index.mu.Lock()
	defer files.index.mu.Unlock()
	root := files.index.roots[credentialRootKey(projectID, rootID)]
	if root == nil {
		return credentialRootCounters{}
	}
	return credentialRootCounters{
		Passes:              root.passes,
		TotalDirectories:    root.counts.totalDirectories.Load(),
		TotalCandidateOpens: root.counts.totalCandidateOpens.Load(),
	}
}

// A change costs the folders and files it touched, never another full pass.
func TestCredentialAdmissionReadsOnlyWhatChanged(t *testing.T) {
	const initialA = "checkout-a-initial-1111"
	for _, tc := range []struct {
		name           string
		change         func(root string) error
		folders, files int64
		active         string
	}{
		{name: "nothing", change: func(string) error { return nil }, active: initialA},
		{name: "ordinary file rewritten", active: initialA, change: func(root string) error {
			return os.WriteFile(filepath.Join(root, "status.md"), []byte("updated\n"), 0o600)
		}},
		{name: "ordinary file added", folders: 1, active: initialA, change: func(root string) error {
			return os.WriteFile(filepath.Join(root, "notes.md"), []byte("new\n"), 0o600)
		}},
		{name: "credential rewritten", files: 1, active: "checkout-a-rotated-2222", change: func(root string) error {
			return os.WriteFile(filepath.Join(root, "worktrees", "a", "deep", ".env"), []byte("TOKEN=checkout-a-rotated-2222\n"), 0o600)
		}},
		{name: "folder with a credential added", folders: 2, files: 1, active: "added-folder-3333", change: func(root string) error {
			dir := filepath.Join(root, "worktrees", "a", "added")
			return errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, ".env"), []byte("TOKEN=added-folder-3333\n"), 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := credentialFilesFixture(t)
			root := attachCredentialRoot(t, files)
			buildEightDirNestedCheckoutFixture(t, root)
			t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
			testutil.FailErr(t, "first read", awaitCredentials(t.Context(), files))
			want := credentialRootCounters{Passes: 1, TotalDirectories: 8, TotalCandidateOpens: 3}
			if got := rootCounters(files, "proj-1", "r1"); got != want {
				t.Fatalf("first read = %+v, want %+v", got, want)
			}
			testutil.FailErr(t, "change", tc.change(root))
			testutil.FailErr(t, "admit after the change", awaitCredentials(t.Context(), files))
			want.TotalDirectories += tc.folders
			want.TotalCandidateOpens += tc.files
			if got := rootCounters(files, "proj-1", "r1"); got != want {
				t.Fatalf("work after the change = %+v, want %+v", got, want)
			}
			if !activeCredentialSecrets(files, "proj-1")[tc.active] {
				t.Fatal("admission does not screen the value on disk")
			}
		})
	}
}

// A project that never stops changing still gets its answer, without starting
// over.
func TestCredentialAdmissionSettlesWhileFilesKeepChanging(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildEightDirNestedCheckoutFixture(t, root)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	var added atomic.Int64
	walkFSHooks{readDir: func(string) {
		n := added.Add(1)
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("churn-%d.txt", n)), nil, 0o600); err != nil {
			t.Errorf("add unrelated file: %v", err)
		}
	}}.install(files.index)
	for range 3 {
		testutil.FailErr(t, "admit during changes", awaitCredentials(t.Context(), files))
	}
	if added.Load() == 0 {
		t.Fatal("expected live churn writes during walk, got 0")
	}
	if _, err := os.Stat(filepath.Join(root, "churn-1.txt")); err != nil {
		t.Fatalf("churn file missing on disk: %v", err)
	}
	if got := rootCounters(files, "proj-1", "r1"); got.Passes != 1 || got.TotalCandidateOpens != 3 {
		t.Fatalf("unrelated changes caused %+v, want one pass and three files read", got)
	}
	if len(activeCredentialSecrets(files, "proj-1")) < 3 {
		t.Fatalf("expected all 3 fixture secrets active after churn admission, got %v", activeCredentialSecrets(files, "proj-1"))
	}
}

func TestCredentialOversizeIdentityReplacementAndSafeErrors(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	secretRel := filepath.Join("nested-secret-dir", ".env")
	secretAbs := filepath.Join(rootDir, secretRel)
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(filepath.Dir(secretAbs), 0o700))

	writeOversized := func(path string) {
		f, err := os.Create(path)
		testutil.FailErr(t, "create oversized", err)
		testutil.FailErr(t, "truncate oversized", f.Truncate(credentialFileBytes+1))
		testutil.FailErr(t, "close oversized", f.Close())
	}
	writeOversized(secretAbs)

	var scans atomic.Int32
	files.index.onScan = func(string, string) { scans.Add(1) }

	// 10 concurrent waiters all see one failed pass and sanitized errors.
	secRT := &security.Runtime{CredentialFiles: files}
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for idx := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := secRT.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: fmt.Sprintf("s-%d", id)})
			errs <- err
		}(idx)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		var issue *projectroot.CoverageIssue
		if !errors.As(err, &issue) || issue.Reason != projectroot.CoverageReasonOversizedFile {
			t.Fatalf("oversize waiter error = %v, want CoverageIssue(oversized_file)", err)
		}
		if strings.Contains(err.Error(), "nested-secret-dir") || strings.Contains(err.Error(), ".env") {
			t.Fatalf("oversize error leaked candidate path: %q", err.Error())
		}
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("concurrent oversize waiters triggered %d scans, want 1", got)
	}

	// Tool admission also gets sanitized ToolReject without triggering another scan.
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register tool", registry.Register("skills_read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "unexpected", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	_, toolErr := executor.Invoke(t.Context(), "skills_read", map[string]any{}, tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "s-tool", ToolCallID: "tc1", Agent: "implement"},
		Effects:  tools.InvocationEffects{CredentialFiles: files},
	})
	reject := toolrejection.AsToolReject(toolErr)
	if reject == nil || reject.Code != policycode.OutboundSecretScreenFailed || reject.Retryable {
		t.Fatalf("tool reject = %+v (err=%v), want non-retryable OutboundSecretScreenFailedCode", reject, toolErr)
	}
	if reason, _ := reject.Data["reason"].(string); strings.Contains(reason, "nested-secret-dir") || strings.Contains(reason, ".env") {
		t.Fatalf("tool rejection leaked candidate path: %q", reason)
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("unchanged tool caller triggered %d scans, want 1", got)
	}

	// Replace with a DIFFERENT oversized file (different inode) without notification.
	replacement := secretAbs + ".tmp"
	writeOversized(replacement)
	testutil.FailErr(t, "atomic replace oversized", os.Rename(replacement, secretAbs))

	// First caller detects changed identity and runs ONE shared failed revalidation.
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, projectroot.ErrCoverageOversized) {
		t.Fatalf("replacement oversized await = %v, want ErrCoverageOversized", err)
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("replaced oversized file triggered %d scans, want 2", got)
	}
	// Subsequent unchanged callers trigger ZERO additional scans.
	for range 3 {
		if err := awaitCredentials(t.Context(), files); !errors.Is(err, projectroot.ErrCoverageOversized) {
			t.Fatalf("repeat after replacement = %v, want ErrCoverageOversized", err)
		}
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("unchanged callers after replacement triggered %d scans, want 2", got)
	}

	// Shrink without notification → ONE shared full recovery succeeds.
	testutil.FailErr(t, "shrink file", os.WriteFile(secretAbs, []byte("API_KEY=recovered-9999\n"), 0o600))
	testutil.FailErr(t, "recover after shrink", awaitCredentials(t.Context(), files))
	if got := scans.Load(); got != 3 {
		t.Fatalf("recovery after shrink triggered %d scans, want 3", got)
	}
}

type failingFileValueStore struct {
	mu      sync.Mutex
	values  map[string]string
	failSet atomic.Bool
	sets    atomic.Int32
}

func (s *failingFileValueStore) IDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.values))
	for k := range s.values {
		out = append(out, k)
	}
	return out
}

func (s *failingFileValueStore) Get(id string) (credentialstore.SecretValue, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[id]
	if !ok {
		return "", false
	}
	return credentialstore.SecretValue(v), true
}

func (s *failingFileValueStore) Set(id, value string) error {
	s.sets.Add(1)
	if s.failSet.Load() {
		return errors.New("simulated vault write error /private/secret/path")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[id] = value
	return nil
}

func (s *failingFileValueStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, id)
	return nil
}

func TestCredentialTransientStorageBudgetAndFailedDeletionRetry(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	store := &failingFileValueStore{values: map[string]string{}}
	testutil.FailErr(t, "attach failing store", files.harvest.RestoreFiles(store))

	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	envPath := filepath.Join(rootDir, ".env")
	testutil.FailErr(t, "seed .env", os.WriteFile(envPath, []byte("TOKEN=persist-initial-1111\n"), 0o600))

	// Persistent storage failure: initial pass + at most 2 automatic repairs = 3 scans total.
	store.failSet.Store(true)
	var scans atomic.Int32
	files.index.onScan = func(string, string) { scans.Add(1) }

	err := awaitCredentials(t.Context(), files)
	var issue *projectroot.CoverageIssue
	if !errors.As(err, &issue) || !issue.Retryable || issue.Reason != projectroot.CoverageReasonStorageFailed {
		t.Fatalf("storage failure error = %v, want retryable CoverageIssue(storage_failed)", err)
	}
	if strings.Contains(err.Error(), "/private/secret/path") {
		t.Fatalf("storage failure leaked raw error: %q", err.Error())
	}
	if got := scans.Load(); got != 3 {
		t.Fatalf("persistent storage failure scans = %d, want 3 (1 initial + 2 repairs)", got)
	}

	// Normal repeat callers never reset the budget.
	for range 3 {
		if repeatErr := awaitCredentials(t.Context(), files); !errors.Is(repeatErr, projectroot.ErrCoverageStorage) {
			t.Fatalf("repeat after exhausted storage failure = %v", repeatErr)
		}
	}
	if got := scans.Load(); got != 3 {
		t.Fatalf("repeat callers reset transient budget: scans = %d, want 3", got)
	}

	// Restore storage and deliberately retry.
	store.failSet.Store(false)
	files.RetryCoverage("proj-1")
	testutil.FailErr(t, "recover after deliberate retry", awaitCredentials(t.Context(), files))

	// Now delete .env alongside a new .env.next so the vault commit must persist
	// a changed payload, and fail the vault commit: root.known MUST retain .env
	// so the failed deletion does not disappear from the next full reconciliation.
	testutil.FailErr(t, "remove .env", os.Remove(envPath))
	testutil.FailErr(t, "add .env.next", os.WriteFile(filepath.Join(rootDir, ".env.next"), []byte("NEXT=vault-write-trigger-2222\n"), 0o600))
	store.failSet.Store(true)
	if delErr := awaitCredentials(t.Context(), files); !errors.Is(delErr, projectroot.ErrCoverageStorage) {
		t.Fatalf("failed deletion await = %v, want ErrCoverageStorage", delErr)
	}
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	stillKnown := r.known[".env"]
	files.index.mu.Unlock()
	if !stillKnown {
		t.Fatal("failed deletion disappeared from root.known before vault commit succeeded")
	}

	// Restore storage and retry: the still-absent .env must be retired now!
	store.failSet.Store(false)
	files.RetryCoverage("proj-1")
	testutil.FailErr(t, "retry failed deletion", awaitCredentials(t.Context(), files))
	var sawInitialRetired, sawNextActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "persist-initial-1111" && v.Retired {
			sawInitialRetired = true
		}
		if v.Secret() == "vault-write-trigger-2222" && !v.Retired {
			sawNextActive = true
		}
	}
	if !sawInitialRetired || !sawNextActive {
		t.Fatalf("retry after failed deletion did not retire .env and commit .env.next: %+v", files.harvest.FileValues("proj-1"))
	}
}

func TestCredentialMultiRootRecheckAndRootReplacement(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootA := attachCredentialRoot(t, files)
	rootB := t.TempDir()
	testutil.FailErr(t, "attach root B", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: rootB, Label: "root-b", IsPrimary: 0, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	testutil.FailErr(t, "seed root A .env", os.WriteFile(filepath.Join(rootA, ".env"), []byte("TOKEN=root-a-v1-1111\n"), 0o600))
	testutil.FailErr(t, "seed root B .env", os.WriteFile(filepath.Join(rootB, ".env"), []byte("TOKEN=root-b-v1-2222\n"), 0o600))

	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	// A rotation of root A during root B's scan must be read before Await returns.
	repochangetest.Settle(t, rootA)
	var rotated atomic.Bool
	var rotatedOnce sync.Once
	files.index.onScan = func(rootPath, _ string) {
		if filepath.Clean(rootPath) == filepath.Clean(rootB) {
			rotatedOnce.Do(func() {
				testutil.WaitFor(t, "first value of root A is read", func() bool {
					for _, v := range files.harvest.FileValues("proj-1") {
						if v.Secret() == "root-a-v1-1111" {
							return true
						}
					}
					return false
				})
				if err := os.WriteFile(filepath.Join(rootA, ".env"), []byte("TOKEN=root-a-v2-3333\n"), 0o600); err != nil {
					t.Errorf("rotate root A .env: %v", err)
				}
				rotated.Store(true)
			})
		}
	}
	testutil.FailErr(t, "await both roots", awaitCredentials(t.Context(), files))
	if !rotated.Load() {
		t.Fatal("root B scan did not trigger root A rotation")
	}
	var foundV2, foundB bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "root-a-v2-3333" && !v.Retired {
			foundV2 = true
		}
		if v.Secret() == "root-b-v1-2222" && !v.Retired {
			foundB = true
		}
	}
	if !foundV2 || !foundB {
		t.Fatalf("Await did not recheck root A and retain root B: foundV2=%v foundB=%v", foundV2, foundB)
	}
}

func TestCredentialAnchoredSymlinksPrivateDirsAndCaseSemantics(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	// Create a .git directory with a file named .env inside it.
	gitDir := filepath.Join(rootDir, ".git")
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(gitDir, 0o700))
	testutil.FailErr(t, "write .git/.env", os.WriteFile(filepath.Join(gitDir, ".env"), []byte("TOKEN=git-internal-9999\n"), 0o600))

	// Create an outside directory with a credential and symlink to it.
	outsideDir := t.TempDir()
	testutil.FailErr(t, "write outside .env", os.WriteFile(filepath.Join(outsideDir, ".env"), []byte("TOKEN=outside-escape-8888\n"), 0o600))
	testutil.FailErr(t, "symlink dir", os.Symlink(outsideDir, filepath.Join(rootDir, "linked")))

	// Create a normal subdirectory with .env.
	subDir := filepath.Join(rootDir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o700))
	testutil.FailErr(t, "write sub/.env", os.WriteFile(filepath.Join(subDir, ".env"), []byte("TOKEN=sub-initial-1111\n"), 0o600))

	testutil.FailErr(t, "initial admit", awaitCredentials(t.Context(), files))
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "git-internal-9999" || v.Secret() == "outside-escape-8888" {
			t.Fatalf("indexed forbidden .git or symlinked outside credential: %+v", v)
		}
	}

	// A change to what they hold must not make them read either.
	testutil.FailErr(t, "rewrite .git/.env", os.WriteFile(filepath.Join(gitDir, ".env"), []byte("TOKEN=git-internal-9999\n#\n"), 0o600))
	testutil.FailErr(t, "rewrite outside .env", os.WriteFile(filepath.Join(outsideDir, ".env"), []byte("TOKEN=outside-escape-8888\n#\n"), 0o600))
	testutil.FailErr(t, "await after forbidden changes", awaitCredentials(t.Context(), files))
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "git-internal-9999" || v.Secret() == "outside-escape-8888" {
			t.Fatalf("admission read forbidden .git or symlinked outside credential: %+v", v)
		}
	}

	// Verify case-only rename retirement (on case-insensitive FS) or distinct sibling preservation (on case-sensitive FS).
	testutil.FailErr(t, "rename sub/.env to sub/.ENV", os.Rename(filepath.Join(subDir, ".env"), filepath.Join(subDir, ".ENV")))
	testutil.FailErr(t, "update sub/.ENV", os.WriteFile(filepath.Join(subDir, ".ENV"), []byte("TOKEN=sub-upper-2222\n"), 0o600))
	testutil.FailErr(t, "await case rename", awaitCredentials(t.Context(), files))

	var sawOldRetired, sawNewActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "sub-initial-1111" && v.Retired {
			sawOldRetired = true
		}
		if v.Secret() == "sub-upper-2222" && !v.Retired {
			sawNewActive = true
		}
	}
	if !sawOldRetired || !sawNewActive {
		t.Fatalf("case rename did not retire old binding and activate new binding: %+v", files.harvest.FileValues("proj-1"))
	}
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	hasLower := r.known["sub/.env"]
	hasUpper := r.known["sub/.ENV"]
	files.index.mu.Unlock()
	if hasLower || !hasUpper {
		t.Fatalf("known after case rename: sub/.env=%v sub/.ENV=%v, want false/true", hasLower, hasUpper)
	}
}

// A folder renamed to another spelling of its name is known by the spelling on
// disk, whether or not the file system tells the two apart.
func TestCredentialFolderSpellingChangeMovesItsValues(t *testing.T) {
	for name, spelling := range map[string]struct{ before, after string }{
		"case":          {"sub", "SUB"},
		"normalization": {"caf\u00e9", "cafe\u0301"},
	} {
		t.Run(name, func(t *testing.T) {
			files := credentialFilesFixture(t)
			root := attachCredentialRoot(t, files)
			t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, spelling.before), 0o700))
			testutil.FailErr(t, "write credential", os.WriteFile(filepath.Join(root, spelling.before, ".env"), []byte("TOKEN=spelling-one-1111\n"), 0o600))
			testutil.FailErr(t, "first admission", awaitCredentials(t.Context(), files))

			testutil.FailErr(t, "rename folder", os.Rename(filepath.Join(root, spelling.before), filepath.Join(root, spelling.after)))
			testutil.FailErr(t, "rotate credential", os.WriteFile(filepath.Join(root, spelling.after, ".env"), []byte("TOKEN=spelling-two-2222\n"), 0o600))
			testutil.FailErr(t, "admit after the rename", awaitCredentials(t.Context(), files))
			entries, err := os.ReadDir(root)
			testutil.FailErr(t, "list root", err)
			if len(entries) != 1 {
				t.Fatalf("root holds %d entries, want the renamed folder", len(entries))
			}
			files.index.mu.Lock()
			known := slices.Collect(maps.Keys(files.index.roots[credentialRootKey("proj-1", "r1")].known))
			files.index.mu.Unlock()
			if want := entries[0].Name() + "/.env"; !slices.Equal(known, []string{want}) {
				t.Fatalf("known paths = %+q, want only %+q", known, want)
			}
			if active := activeCredentialSecrets(files, "proj-1"); len(active) != 1 || !active["spelling-two-2222"] {
				t.Fatalf("active values after the rename = %d, want only the rotated one", len(active))
			}
		})
	}
}

func TestCredentialDeterministicSubstitutionAndStreamingCancellation(t *testing.T) {
	repochangetest.Acquire(t)

	t.Run("swap-before-open-invalidates-and-repairs-without-counting-unproven-open", func(t *testing.T) {
		files := credentialFilesFixture(t)
		rootDir := attachCredentialRoot(t, files)
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
		envPath := filepath.Join(rootDir, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=before-swap-1111\n"), 0o600))

		// Deterministically replace .env with a new inode between Lstat and Open
		// on the first attempt so readAnchoredFile detects the identity mismatch
		// and repairs cleanly on the automatic retry.
		var swapped atomic.Bool
		var swapErrMu sync.Mutex
		var swapWriteErr, swapRenameErr error
		walkFSHooks{readFile: func(rel string) {
			if rel == ".env" && swapped.CompareAndSwap(false, true) {
				tmp := envPath + ".swap"
				wErr := os.WriteFile(tmp, []byte("TOKEN=after-swap-2222\n"), 0o600)
				var rErr error
				if wErr == nil {
					rErr = os.Rename(tmp, envPath)
				}
				swapErrMu.Lock()
				swapWriteErr, swapRenameErr = wErr, rErr
				swapErrMu.Unlock()
			}
		}}.install(files.index)

		testutil.FailErr(t, "await after deterministic open swap", awaitCredentials(t.Context(), files))
		if !swapped.Load() {
			t.Fatal("deterministic open swap did not fire")
		}
		swapErrMu.Lock()
		gotWriteErr, gotRenameErr := swapWriteErr, swapRenameErr
		swapErrMu.Unlock()
		testutil.FailErr(t, "write swap temp file before open", gotWriteErr)
		testutil.FailErr(t, "rename swap file before open", gotRenameErr)
		got := rootCounters(files, "proj-1", "r1")
		if got.TotalCandidateOpens != 1 {
			t.Fatalf("totalCandidateOpens = %d, want 1 (unproven swapped open must not be counted)", got.TotalCandidateOpens)
		}
		var sawAfter bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "after-swap-2222" && !v.Retired {
				sawAfter = true
			}
		}
		if !sawAfter {
			t.Fatalf("repaired pass did not harvest post-swap value: %+v", files.harvest.FileValues("proj-1"))
		}
	})

	t.Run("large-directory-streaming-and-cancellation", runAdmissionWideDirStreamingSubtest)
}

func runAdmissionWideDirStreamingSubtest(t *testing.T) {
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	bigDir := filepath.Join(rootDir, "big")
	testutil.FailErr(t, "mkdir big", os.MkdirAll(bigDir, 0o700))
	for idx := range 600 {
		testutil.FailErr(t, "write ordinary", os.WriteFile(filepath.Join(bigDir, fmt.Sprintf("f-%03d.txt", idx)), []byte("x"), 0o600))
	}

	atBigList, releaseBig := make(chan struct{}), make(chan struct{})
	var bigOnce sync.Once
	walkFSHooks{readDir: func(rel string) {
		if rel == "big" {
			bigOnce.Do(func() {
				close(atBigList)
				<-releaseBig
			})
		}
	}}.install(files.index)
	awaitDone := make(chan error, 1)
	go func() { awaitDone <- awaitCredentials(t.Context(), files) }()
	testutil.AwaitClosed(t, "reached the big listing", atBigList)
	firstJobID, progress := joinRunningJob(t, files, "proj-1", "r1")
	close(releaseBig)
	testutil.FailErr(t, "stream wide directory", testutil.Receive(t, "wide dir await", awaitDone))

	gotCum := progress.jobs()[firstJobID]
	if len(gotCum) < 3 {
		t.Fatalf("expected >=3 chunk progress reports for 600-file dir, got %v", gotCum)
	}
	for idx := 1; idx < len(gotCum); idx++ {
		if gotCum[idx] <= gotCum[idx-1] {
			t.Fatalf("cumulative work units did not strictly increase: %v", gotCum)
		}
	}
	if gotCum[len(gotCum)-1] < 601 {
		t.Fatalf("final cumulative work units = %d, want >= 601", gotCum[len(gotCum)-1])
	}

	movedAside := rootDir + "-old-stream"
	testutil.FailErr(t, "rename root aside", os.Rename(rootDir, movedAside))
	t.Cleanup(func() { _ = os.RemoveAll(movedAside) })
	testutil.FailErr(t, "recreate root", os.Mkdir(rootDir, 0o700))
	testutil.FailErr(t, "seed new root file", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=streamed-new-life-5555\n"), 0o600))
	testutil.FailErr(t, "await replaced root lifetime", awaitCredentials(t.Context(), files))
	if got := currentJobID(files, "proj-1", "r1"); got == "" || got == firstJobID {
		t.Fatalf("replaced root reused joinedJobID %q (got %q)", firstJobID, got)
	}
}

func TestCredentialRootIdentityRevalidationAndConcurrentRootAddition(t *testing.T) {
	repochangetest.Acquire(t)

	t.Run("failed-identity-lookup-and-different-dir-recovery", func(t *testing.T) {
		files := credentialFilesFixture(t)
		parent := t.TempDir()
		rootDir := filepath.Join(parent, "attached")
		testutil.FailErr(t, "mkdir attached", os.Mkdir(rootDir, 0o700))
		testutil.FailErr(t, "seed original .env", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=original-dir-1111\n"), 0o600))
		testutil.FailErr(t, "attach root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
			ID: "r1", ProjectID: "proj-1", Path: rootDir, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
		}))
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

		repochangetest.Settle(t, rootDir)
		testutil.FailErr(t, "initial admit", awaitCredentials(t.Context(), files))
		cur, err := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current while healthy", err)
		if !cur {
			t.Fatal("healthy root reported not current")
		}

		// Move rootDir aside (keeping the old directory alive so its inode cannot
		// be immediately reused). Lstat fails.
		movedAside := filepath.Join(parent, "attached-old")
		testutil.FailErr(t, "move attached dir aside", os.Rename(rootDir, movedAside))
		cur, err = files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current after missing dir", err)
		if cur {
			t.Fatal("Current reused stale snapshot when root directory disappeared")
		}
		if awaitErr := awaitCredentials(t.Context(), files); awaitErr == nil {
			t.Fatal("Await succeeded on missing root directory")
		}

		// Recreate a DIFFERENT directory at the exact same path (guaranteed distinct
		// inode while movedAside remains alive) with a new secret.
		testutil.FailErr(t, "recreate attached dir", os.Mkdir(rootDir, 0o700))
		testutil.FailErr(t, "seed replaced .env", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=replaced-dir-2222\n"), 0o600))
		testutil.FailErr(t, "recover replaced directory", awaitCredentials(t.Context(), files))

		var sawOldRetired, sawNewActive bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "original-dir-1111" && v.Retired {
				sawOldRetired = true
			}
			if v.Secret() == "replaced-dir-2222" && !v.Retired {
				sawNewActive = true
			}
		}
		if !sawOldRetired || !sawNewActive {
			t.Fatalf("replaced directory did not retire old and harvest new binding: %+v", files.harvest.FileValues("proj-1"))
		}
	})

	t.Run("attached-root-is-not-current-until-read", func(t *testing.T) {
		files := credentialFilesFixture(t)
		rootA := attachCredentialRoot(t, files)
		rootB := t.TempDir()
		testutil.FailErr(t, "seed root A", os.WriteFile(filepath.Join(rootA, ".env"), []byte("TOKEN=root-a-1111\n"), 0o600))
		testutil.FailErr(t, "seed root B", os.WriteFile(filepath.Join(rootB, ".env"), []byte("TOKEN=root-b-2222\n"), 0o600))
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

		// A folder written in the current clock tick is read once more.
		repochangetest.Settle(t, rootA)
		repochangetest.Settle(t, rootB)
		testutil.FailErr(t, "admit root A", awaitCredentials(t.Context(), files))

		testutil.FailErr(t, "attach root B", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
			ID: "r2", ProjectID: "proj-1", Path: rootB, Label: "root-b", IsPrimary: 0, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
		}))
		cur, err := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current with an unread root", err)
		if cur {
			t.Fatal("Current returned true with an unread root attached")
		}

		// Await must reconcile the newly added root B before succeeding.
		testutil.FailErr(t, "await added root B", awaitCredentials(t.Context(), files))
		var sawB bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "root-b-2222" && !v.Retired {
				sawB = true
			}
		}
		if !sawB {
			t.Fatal("Await returned without harvesting newly added root B")
		}

		// Reverse membership check: detaching root B while root A remains stable
		// must make Current report false until Await reconciles the removal.
		testutil.FailErr(t, "detach root B", files.queries.DeleteProjectRoot(t.Context(), db.DeleteProjectRootParams{ID: "r2", ProjectID: "proj-1"}))
		curAfterDetach, err := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current after detaching root B", err)
		if curAfterDetach {
			t.Fatal("Current returned true after admitted root B was detached from database")
		}
		testutil.FailErr(t, "await after detaching root B", awaitCredentials(t.Context(), files))
		curSettled, err := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current after reconciling root B detach", err)
		if !curSettled {
			t.Fatal("Current returned false after Await reconciled root B detach")
		}
	})

	t.Run("first-admission-symlink-blocked-without-observing-target-then-admits-real-dir", func(t *testing.T) {
		files := credentialFilesFixture(t)
		parent := t.TempDir()
		outside := t.TempDir()
		testutil.FailErr(t, "seed outside target", os.WriteFile(filepath.Join(outside, ".env"), []byte("TOKEN=outside-symlink-target-9999\n"), 0o600))
		rootPath := filepath.Join(parent, "symlinked-root")
		testutil.FailErr(t, "create symlink root", os.Symlink(outside, rootPath))
		testutil.FailErr(t, "attach symlinked root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
			ID: "r1", ProjectID: "proj-1", Path: rootPath, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
		}))
		var scans atomic.Int32
		files.index.onScan = func(string, string) { scans.Add(1) }
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
		})

		// First admission must refuse the symlinked root without scheduling any scan
		// or observing the symlink target.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := awaitCredentials(ctx, files)
		var issue *projectroot.CoverageIssue
		if !errors.As(err, &issue) {
			t.Fatalf("symlink first admission error = %v, want CoverageIssue", err)
		}
		if got := scans.Load(); got != 0 {
			t.Fatalf("symlink first admission ran %d scans, want 0", got)
		}
		if len(files.harvest.FileValues("proj-1")) != 0 {
			t.Fatalf("symlink first admission observed target values: %+v", files.harvest.FileValues("proj-1"))
		}

		// Replace symlink with a real directory containing a credential: ONE fresh
		// admission succeeds and harvests only the real directory's credential.
		testutil.FailErr(t, "remove symlink", os.Remove(rootPath))
		testutil.FailErr(t, "create real root dir", os.Mkdir(rootPath, 0o700))
		testutil.FailErr(t, "seed real .env", os.WriteFile(filepath.Join(rootPath, ".env"), []byte("TOKEN=real-root-admitted-4444\n"), 0o600))
		testutil.FailErr(t, "admit real directory", awaitCredentials(ctx, files))
		if got := scans.Load(); got != 1 {
			t.Fatalf("real directory admission ran %d scans, want 1", got)
		}
		vals := files.harvest.FileValues("proj-1")
		if len(vals) != 1 || vals[0].Secret() != "real-root-admitted-4444" {
			t.Fatalf("real directory values = %+v, want only real-root-admitted-4444", vals)
		}
	})
}

type awaitingSignalCredentialFiles struct {
	*credentialFiles
	onAwait func()
}

func (a *awaitingSignalCredentialFiles) Await(ctx context.Context, wait tools.CredentialWait) error {
	if a.onAwait != nil {
		a.onAwait()
	}
	return a.credentialFiles.Await(ctx, wait)
}
