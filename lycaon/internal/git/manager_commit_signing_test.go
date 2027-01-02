package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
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
	testutil.IsolateHome(t)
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

// hasSignature reads the commit object itself, so a verifier that cannot run
// never counts as an unsigned commit.
func hasSignature(t *testing.T, repoDir, commit string) bool {
	t.Helper()
	header, _, found := strings.Cut(gittest.Run(t, repoDir, "cat-file", "commit", commit), "\n\n")
	if !found || !strings.HasPrefix(header, "tree ") {
		t.Fatalf("commit %s has no readable header: %q", commit, header)
	}
	return strings.Contains(header, "\ngpgsig ")
}

func verifyHeadSignature(t *testing.T, repoDir, allowedSignersFile string) (string, error) {
	t.Helper()
	bin, err := gitengine.BinaryPath()
	testutil.FailErr(t, "resolve git binary", err)
	cmd := exec.Command(
		bin,
		"-c", "gpg.format=ssh",
		"-c", "gpg.ssh.program=ssh-keygen",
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
	mgr := NewManagerAt(t.TempDir())
	hash, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "feat: explicit signed commit",
		Sign:    true,
	})
	testutil.FailErr(t, "signed commit", err)
	if hash == "" {
		t.Fatal("expected non-empty commit hash")
	}

	if !hasSignature(t, dir, hash) {
		t.Fatalf("signed commit %s carries no signature", hash)
	}
	out, err := verifyHeadSignature(t, dir, signer.allowedSignersFile)
	if err != nil {
		t.Fatalf("git verify-commit HEAD failed: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, `Good "git" signature`) {
		t.Fatalf("verify-commit output missing Good signature: %q", out)
	}
}

func TestCommitExplicitSigningRefusesRepoLocalFallbackWhenGlobalKeyAbsent(t *testing.T) {
	signer := setupEphemeralSSHSigner(t)
	// Trusted global config has NO user.signingkey and NO gpg.ssh.defaultKeyCommand.
	emptyGlobalCfg := filepath.Join(t.TempDir(), "empty-gitconfig")
	testutil.FailErr(t, "write empty global gitconfig", os.WriteFile(
		emptyGlobalCfg,
		[]byte("[user]\n\tname = No Signing Key\n\temail = nokey@paintedwolf.test\n"),
		0o600,
	))
	t.Setenv("GIT_CONFIG_GLOBAL", emptyGlobalCfg)

	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, dir, "base")
	beforeHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))

	// Conflicting repo-local signing config MUST NOT act as a fallback when global config omits signing identity.
	gittest.Run(t, dir, "config", "--local", "gpg.format", "ssh")
	gittest.Run(t, dir, "config", "--local", "user.signingkey", signer.keyPath)
	gittest.Run(t, dir, "config", "--local", "gpg.ssh.program", "/nonexistent/repo-hijack-signer")

	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "fallback.txt"), []byte("fallback\n"), 0o644))
	mgr := NewManagerAt(t.TempDir())
	_, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "feat: must refuse repo-local fallback",
		Sign:    true,
	})
	if err == nil {
		t.Fatal("expected explicit error when trusted global config has no signing key")
	}
	var signingErr *gitexec.SigningUnsupportedError
	if !errors.As(err, &signingErr) || signingErr.Code() != policycode.GitSigningUnsupported {
		t.Fatalf("err = %T (%v), want *gitexec.SigningUnsupportedError with code GIT_SIGNING_UNSUPPORTED", err, err)
	}

	afterHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	if afterHead != beforeHead {
		t.Fatalf("HEAD moved when repo-local fallback should have been refused: before=%s after=%s", beforeHead, afterHead)
	}
}

func TestCommitFlagShapedMessagesNeverSwitchSigningAuthority(t *testing.T) {
	signer := setupEphemeralSSHSigner(t)
	t.Setenv("GIT_CONFIG_GLOBAL", signer.globalConfig)

	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644))
	gittest.CommitAll(t, dir, "base")
	mgr := NewManagerAt(t.TempDir())

	// 1. Flag-shaped commit message "-S" with Sign: false MUST stay unsigned.
	testutil.FailErr(t, "write file1", os.WriteFile(filepath.Join(dir, "m1.txt"), []byte("m1\n"), 0o644))
	unsigned, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "-S",
		Sign:    false,
	})
	testutil.FailErr(t, "unsigned commit with -S message", err)
	if hasSignature(t, dir, unsigned) {
		t.Fatalf("message '-S' with Sign:false produced a signed commit %s", unsigned)
	}

	// 2. Flag-shaped commit message "--no-gpg-sign" with Sign: true MUST stay signed.
	testutil.FailErr(t, "write file2", os.WriteFile(filepath.Join(dir, "m2.txt"), []byte("m2\n"), 0o644))
	_, err = mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "--no-gpg-sign",
		Sign:    true,
	})
	testutil.FailErr(t, "signed commit with --no-gpg-sign message", err)
	out, verifyErr := verifyHeadSignature(t, dir, signer.allowedSignersFile)
	if verifyErr != nil || !strings.Contains(out, `Good "git" signature`) {
		t.Fatalf("message '--no-gpg-sign' with Sign:true failed verification: err=%v out=%q", verifyErr, out)
	}

	// 3. Explicit signed amend MUST produce a verified signed commit.
	testutil.FailErr(t, "write file3", os.WriteFile(filepath.Join(dir, "m2.txt"), []byte("m2-amended\n"), 0o644))
	_, err = mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "feat: amended signed commit",
		Paths:   []string{"m2.txt"},
		Amend:   true,
		Sign:    true,
	})
	testutil.FailErr(t, "signed amend", err)
	out, verifyErr = verifyHeadSignature(t, dir, signer.allowedSignersFile)
	if verifyErr != nil || !strings.Contains(out, `Good "git" signature`) {
		t.Fatalf("signed amend failed verification: err=%v out=%q", verifyErr, out)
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
	mgr := NewManagerAt(t.TempDir())
	unsigned, err := mgr.Commit(t.Context(), dir, GitCommitOpts{
		Message: "chore: unsigned default",
	})
	testutil.FailErr(t, "unsigned commit", err)

	if hasSignature(t, dir, unsigned) {
		t.Fatalf("commit %s is signed although Sign is false", unsigned)
	}
}

func TestCommitExplicitSigningFailureFailsClosedWithoutMovingHead(t *testing.T) {
	testutil.IsolateHome(t)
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
	mgr := NewManagerAt(t.TempDir())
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
	mgr := NewManagerAt(t.TempDir())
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
