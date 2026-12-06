package hostcontracts

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func verifyContractHeadSignature(t *testing.T, repoDir, allowedSignersFile string) (string, error) {
	t.Helper()
	bin, err := gitengine.BinaryPath()
	testutil.FailErr(t, "resolve git binary", err)
	cmd := exec.Command(
		bin,
		"-c", "gpg.format=ssh",
		"-c", "gpg.ssh.allowedSignersFile="+allowedSignersFile,
		"verify-commit", "HEAD",
	)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestHandleGitCommitExplicitSigningContract(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not on PATH")
	}

	signerDir := t.TempDir()
	keyPath := filepath.Join(signerDir, "id_ed25519")
	cmd := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "api-signer@paintedwolf.test", "-f", keyPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen failed: %v\n%s", err, out)
	}
	pubBytes, err := os.ReadFile(keyPath + ".pub")
	testutil.FailErr(t, "read pubkey", err)
	allowed := filepath.Join(signerDir, "allowed_signers")
	testutil.FailErr(t, "write allowed_signers", os.WriteFile(
		allowed,
		[]byte(fmt.Sprintf("api-signer@paintedwolf.test %s\n", strings.TrimSpace(string(pubBytes)))),
		0o600,
	))
	globalCfg := filepath.Join(signerDir, "gitconfig")
	testutil.FailErr(t, "write global gitconfig", os.WriteFile(
		globalCfg,
		[]byte(fmt.Sprintf("[user]\n\tname = API Signer\n\temail = api-signer@paintedwolf.test\n\tsigningkey = %s\n[gpg]\n\tformat = ssh\n", keyPath)),
		0o600,
	))
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	srv, mgr, projectID := contractfixture.NewWorktreeTestServer(t)
	mgr.SetProjectRegistry(srv.Sources.Workspace.ProjectRegistry)
	p, err := srv.Sources.Workspace.ProjectRegistry.Get(t.Context(), projectID)
	testutil.FailErr(t, "get project", err)
	repoDir := project.PrimaryRootPath(p)

	repos := contractfixture.GitReposViaAPI(t, srv, projectID, "")
	if len(repos.Repos) == 0 {
		t.Fatal("expected primary git repository")
	}
	repoID := repos.Repos[0].RepoID

	// 1. Positive: explicit sign: true produces a verified signed commit.
	testutil.FailErr(t, "write signed file", os.WriteFile(filepath.Join(repoDir, "signed.txt"), []byte("signed\n"), 0o644))
	w := contractfixture.PostWorktreeJSON(t, srv, contractfixture.GitRepoURL(projectID, repoID, "commit"), wire.GitCommitRequest{
		Message: "feat: api signed commit",
		Sign:    true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("signed commit status = %d body=%s", w.Code, w.Body.String())
	}
	out, verifyErr := verifyContractHeadSignature(t, repoDir, allowed)
	if verifyErr != nil || !strings.Contains(out, `Good "git" signature`) {
		t.Fatalf("verify-commit HEAD failed: err=%v out=%q", verifyErr, out)
	}

	// 2. Negative control: repo-local commit.gpgsign=true with omitted sign stays unsigned.
	gittest.Run(t, repoDir, "config", "--local", "commit.gpgsign", "true")
	gittest.Run(t, repoDir, "config", "--local", "gpg.format", "ssh")
	gittest.Run(t, repoDir, "config", "--local", "user.signingkey", keyPath)
	testutil.FailErr(t, "write unsigned file", os.WriteFile(filepath.Join(repoDir, "unsigned.txt"), []byte("unsigned\n"), 0o644))
	w = contractfixture.PostWorktreeJSON(t, srv, contractfixture.GitRepoURL(projectID, repoID, "commit"), wire.GitCommitRequest{
		Message: "chore: api unsigned default",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("unsigned commit status = %d body=%s", w.Code, w.Body.String())
	}
	if out, verifyErr := verifyContractHeadSignature(t, repoDir, allowed); verifyErr == nil {
		t.Fatalf("expected unsigned commit when sign is omitted, but verify-commit succeeded: %q", out)
	}

	// 3. Negative control: explicit sign: true with broken signing key fails explicitly without moving HEAD.
	beforeHead := strings.TrimSpace(gittest.Run(t, repoDir, "rev-parse", "HEAD"))
	brokenCfg := filepath.Join(signerDir, "broken-gitconfig")
	testutil.FailErr(t, "write broken gitconfig", os.WriteFile(
		brokenCfg,
		[]byte("[user]\n\tname = Broken API Signer\n\temail = broken@paintedwolf.test\n\tsigningkey = /nonexistent/paintedwolf/api.key\n[gpg]\n\tformat = ssh\n"),
		0o600,
	))
	t.Setenv("GIT_CONFIG_GLOBAL", brokenCfg)
	testutil.FailErr(t, "write fail file", os.WriteFile(filepath.Join(repoDir, "fail.txt"), []byte("fail\n"), 0o644))
	w = contractfixture.PostWorktreeJSON(t, srv, contractfixture.GitRepoURL(projectID, repoID, "commit"), wire.GitCommitRequest{
		Message: "feat: api must fail closed",
		Sign:    true,
	})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("broken signed commit status = %d want=422 body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Git could not sign the commit.") {
		t.Fatalf("expected signing failure message in body=%s", w.Body.String())
	}
	afterHead := strings.TrimSpace(gittest.Run(t, repoDir, "rev-parse", "HEAD"))
	if afterHead != beforeHead {
		t.Fatalf("HEAD moved on failed signed commit: before=%s after=%s", beforeHead, afterHead)
	}
}
