package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

type ephemeralSSHSigner struct {
	keyPath            string
	pubKey             string
	allowedSignersFile string
	globalConfig       string
}

func setupEphemeralSSHSigner(t *testing.T) ephemeralSSHSigner {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not on PATH")
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	cmd := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "ephemeral@paintedwolf.test", "-f", keyPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen failed: %v\n%s", err, out)
	}
	pubBytes, err := os.ReadFile(keyPath + ".pub")
	testutil.FailErr(t, "read public key", err)
	pubKey := strings.TrimSpace(string(pubBytes))

	allowed := filepath.Join(dir, "allowed_signers")
	testutil.FailErr(t, "write allowed_signers", os.WriteFile(
		allowed,
		[]byte(fmt.Sprintf("ephemeral@paintedwolf.test %s\n", pubKey)),
		0o600,
	))

	globalCfg := filepath.Join(dir, "gitconfig")
	cfgContent := fmt.Sprintf("[user]\n\tname = Ephemeral Signer\n\temail = ephemeral@paintedwolf.test\n\tsigningkey = %s\n[gpg]\n\tformat = ssh\n", keyPath)
	testutil.FailErr(t, "write global gitconfig", os.WriteFile(globalCfg, []byte(cfgContent), 0o600))

	return ephemeralSSHSigner{
		keyPath:            keyPath,
		pubKey:             pubKey,
		allowedSignersFile: allowed,
		globalConfig:       globalCfg,
	}
}

func verifyHeadSignature(t *testing.T, repoDir, allowedSignersFile string) (string, error) {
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

func TestCommitExplicitSigningProducesVerifiedSSHSignature(t *testing.T) {
	signer := setupEphemeralSSHSigner(t)
	t.Setenv("GIT_CONFIG_GLOBAL", signer.globalConfig)

	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, dir, "base")

	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "signed.txt"), []byte("signed\n"), 0o644))
	mgr := NewManager()
	hash, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "feat: explicit signed commit",
		Sign:    true,
	})
	testutil.FailErr(t, "signed commit", err)
	if hash == "" {
		t.Fatal("expected non-empty commit hash")
	}

	out, err := verifyHeadSignature(t, dir, signer.allowedSignersFile)
	if err != nil {
		t.Fatalf("git verify-commit HEAD failed: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, `Good "git" signature`) {
		t.Fatalf("verify-commit output missing Good signature: %q", out)
	}
}

func TestCommitUnsignedDefaultIgnoresRepoLocalGpgSign(t *testing.T) {
	signer := setupEphemeralSSHSigner(t)
	t.Setenv("GIT_CONFIG_GLOBAL", signer.globalConfig)

	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, dir, "base")

	// Negative control: repo-local commit.gpgsign=true MUST NOT authorize signing
	// when the product operation did not explicitly request Sign: true.
	gittest.Run(t, dir, "config", "--local", "commit.gpgsign", "true")
	gittest.Run(t, dir, "config", "--local", "gpg.format", "ssh")
	gittest.Run(t, dir, "config", "--local", "user.signingkey", signer.keyPath)

	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "unsigned.txt"), []byte("unsigned\n"), 0o644))
	mgr := NewManager()
	_, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "chore: unsigned default",
	})
	testutil.FailErr(t, "unsigned commit", err)

	if out, verifyErr := verifyHeadSignature(t, dir, signer.allowedSignersFile); verifyErr == nil {
		t.Fatalf("expected unsigned commit when Sign is false, but verify-commit succeeded:\n%s", out)
	}
}

func TestCommitExplicitSigningFailureFailsClosedWithoutMovingHead(t *testing.T) {
	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, dir, "base")
	beforeHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))

	brokenCfg := filepath.Join(t.TempDir(), "broken-gitconfig")
	testutil.FailErr(t, "write broken gitconfig", os.WriteFile(
		brokenCfg,
		[]byte("[user]\n\tname = Broken Signer\n\temail = broken@paintedwolf.test\n\tsigningkey = /nonexistent/paintedwolf/signing.key\n[gpg]\n\tformat = ssh\n"),
		0o600,
	))
	t.Setenv("GIT_CONFIG_GLOBAL", brokenCfg)

	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "fail.txt"), []byte("fail\n"), 0o644))
	mgr := NewManager()
	_, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "feat: must fail closed",
		Sign:    true,
	})
	if err == nil {
		t.Fatal("expected explicit error when signing cannot be fulfilled")
	}

	afterHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	if afterHead != beforeHead {
		t.Fatalf("HEAD advanced on failed signed commit: before=%s after=%s", beforeHead, afterHead)
	}
}

func TestCommitExplicitSigningIgnoresUntrustedRepoLocalSignerProgram(t *testing.T) {
	signer := setupEphemeralSSHSigner(t)
	t.Setenv("GIT_CONFIG_GLOBAL", signer.globalConfig)

	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, dir, "base")

	// Untrusted repo-local gpg.ssh.program MUST be overridden by user-owned global signing config.
	gittest.Run(t, dir, "config", "--local", "gpg.ssh.program", "/nonexistent/evil-repo-signer")

	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "safe.txt"), []byte("safe\n"), 0o644))
	mgr := NewManager()
	_, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "feat: signed ignoring repo signer program",
		Sign:    true,
	})
	testutil.FailErr(t, "signed commit with hostile repo signer program", err)

	out, err := verifyHeadSignature(t, dir, signer.allowedSignersFile)
	if err != nil {
		t.Fatalf("git verify-commit HEAD failed: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, `Good "git" signature`) {
		t.Fatalf("verify-commit output missing Good signature: %q", out)
	}
}
