package gitexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSigningRequestedReadsArgvNotOutput(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		extraConfig []string
		wantSubject signingSubject
		want        bool
	}{
		{name: "plain commit", args: []string{"commit", "-m", "msg"}, wantSubject: signingSubjectCommit},
		{name: "signoff is not signing", args: []string{"commit", "-s", "-m", "msg"}, wantSubject: signingSubjectCommit},
		{name: "untracked-files is not signing", args: []string{"commit", "-u", "-m", "msg"}, wantSubject: signingSubjectCommit},
		{
			name:        "commit -S",
			args:        []string{"commit", "-S", "-m", "msg"},
			wantSubject: signingSubjectCommit,
			want:        true,
		},
		{
			name:        "commit -S with inline key",
			args:        []string{"commit", "-SABCD1234", "-m", "msg"},
			wantSubject: signingSubjectCommit,
			want:        true,
		},
		{
			name:        "commit --gpg-sign=key",
			args:        []string{"commit", "--gpg-sign=ABCD1234"},
			wantSubject: signingSubjectCommit,
			want:        true,
		},
		{
			name:        "explicit --no-gpg-sign wins over a later config toggle",
			args:        []string{"commit", "-S", "--no-gpg-sign"},
			extraConfig: []string{"commit.gpgsign=true"},
			wantSubject: signingSubjectCommit,
		},
		{
			name:        "message body is not a subcommand",
			args:        []string{"commit", "-m", "tag -s the release"},
			wantSubject: signingSubjectCommit,
		},
		{
			name:        "flag-shaped commit message -S is data not a signing request",
			args:        []string{"commit", "-m", "-S"},
			wantSubject: signingSubjectCommit,
		},
		{
			name:        "flag-shaped commit message --no-gpg-sign does not suppress -S",
			args:        []string{"commit", "-S", "-m", "--no-gpg-sign"},
			wantSubject: signingSubjectCommit,
			want:        true,
		},
		{
			name:        "tag -s",
			args:        []string{"tag", "-s", "v1"},
			wantSubject: signingSubjectTag,
			want:        true,
		},
		{
			name:        "tag -u key",
			args:        []string{"tag", "-u", "ABCD", "v1"},
			wantSubject: signingSubjectTag,
			want:        true,
		},
		{name: "plain tag", args: []string{"tag", "v1"}, wantSubject: signingSubjectTag},
		{
			name:        "ExtraConfig lifts the pinned commit toggle",
			args:        []string{"commit", "-m", "msg"},
			extraConfig: []string{"commit.gpgSign=true"},
			wantSubject: signingSubjectCommit,
			want:        true,
		},
		{
			name:        "ExtraConfig false leaves it pinned off",
			args:        []string{"commit", "-m", "msg"},
			extraConfig: []string{"commit.gpgsign=false"},
			wantSubject: signingSubjectCommit,
		},
		{
			name:        "tag toggle does not enable commit signing",
			args:        []string{"commit", "-m", "msg"},
			extraConfig: []string{"tag.gpgsign=true"},
			wantSubject: signingSubjectCommit,
		},
		{name: "status never signs", args: []string{"status", "--porcelain"}},
		{name: "log -S is a pickaxe", args: []string{"log", "-S", "needle"}},
		{
			name:        "global options are skipped before the subcommand",
			args:        []string{"-c", "core.pager=cat", "tag", "--sign", "v1"},
			wantSubject: signingSubjectTag,
			want:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subject, got := signingRequested(tc.args, tc.extraConfig)
			if got != tc.want {
				t.Fatalf("signingRequested(%v, %v) = %v, want %v", tc.args, tc.extraConfig, got, tc.want)
			}
			if subject != tc.wantSubject {
				t.Fatalf("subject = %q, want %q", subject, tc.wantSubject)
			}
		})
	}
}

func TestUnresolvedSigningProgramResolvesFromFormat(t *testing.T) {
	present, err := os.Executable()
	testutil.FailErr(t, "resolve test executable", err)

	cases := []struct {
		name        string
		extraConfig []string
		wantProgram string
		wantMissing bool
	}{
		{
			name:        "openpgp default names gpg",
			extraConfig: nil,
			wantProgram: "gpg",
		},
		{
			name:        "gpg.program is the unqualified openpgp spelling",
			extraConfig: []string{"gpg.program=" + present},
			wantProgram: present,
		},
		{
			name:        "gpg.openpgp.program outranks nothing else",
			extraConfig: []string{"gpg.openpgp.program=" + present},
			wantProgram: present,
		},
		{
			name:        "ssh format defaults to ssh-keygen",
			extraConfig: []string{"gpg.format=ssh", "gpg.ssh.program=" + present},
			wantProgram: present,
		},
		{
			name:        "an unknown format resolves no program",
			extraConfig: []string{"gpg.format=nonsense"},
			wantProgram: "gpg.nonsense.program",
			wantMissing: true,
		},
		{
			name:        "a program that is not on PATH is missing",
			extraConfig: []string{"gpg.program=lycaon-no-such-signing-program"},
			wantProgram: "lycaon-no-such-signing-program",
			wantMissing: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			program, missing := unresolvedSigningProgram(tc.extraConfig)
			if program != tc.wantProgram {
				t.Fatalf("program = %q, want %q", program, tc.wantProgram)
			}
			if tc.wantMissing && !missing {
				t.Fatalf("program %q resolved, want missing", program)
			}
			if !tc.wantMissing && missing {
				t.Skipf("host has no %q on PATH; capability check is host-dependent", program)
			}
		})
	}
}

func TestSigningUnsupportedNeedsBothFacts(t *testing.T) {
	missingProgram := []string{"gpg.program=lycaon-no-such-signing-program"}

	if err := signingUnsupported([]string{"commit", "-m", "msg"}, Opts{ExtraConfig: missingProgram}); err != nil {
		t.Fatalf("no signature requested, got %v", err)
	}
	err := signingUnsupported([]string{"commit", "-S", "-m", "msg"}, Opts{ExtraConfig: missingProgram})
	if err == nil {
		t.Fatal("requested signature with no signing program should be unsupported")
	}
	if !strings.Contains(err.Detail, string(signingSubjectCommit)) {
		t.Fatalf("Detail = %q, want the signed object named", err.Detail)
	}
	if err.Code() != policycode.GitSigningUnsupported {
		t.Fatalf("Code() = %q", err.Code())
	}
}

// The signing program resolves on the PATH git runs with, not the engine's
// process PATH.
func TestUnresolvedSigningProgramReadsTheResolvedPath(t *testing.T) {
	resolved := t.TempDir()
	testutil.FailErr(t, "write program", os.WriteFile(filepath.Join(resolved, "resolved-signer"), []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", t.TempDir())
	exec.SetResolvedPathSource(func() string { return resolved })
	t.Cleanup(func() { exec.SetResolvedPathSource(nil) })

	if program, missing := unresolvedSigningProgram([]string{"gpg.program=resolved-signer"}); missing {
		t.Fatalf("program %q missing, want it found on the resolved PATH", program)
	}
}

func TestHostSigningConfigEntriesPinsSafeDefaultsAndUserKey(t *testing.T) {
	entries := hostSigningConfigEntries(HostSigningConfig{
		Format:     "ssh",
		SigningKey: "/home/user/.ssh/id_ed25519.pub",
	})
	joined := strings.Join(entries, "\n")
	for _, want := range []string{
		"gpg.format=ssh",
		"gpg.program=gpg",
		"gpg.openpgp.program=gpg",
		"gpg.ssh.program=ssh-keygen",
		"gpg.x509.program=gpgsm",
		"gpg.ssh.defaultKeyCommand=",
		"user.signingkey=/home/user/.ssh/id_ed25519.pub",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("hostSigningConfigEntries missing %q in:\n%s", want, joined)
		}
	}

	emptyEntries := hostSigningConfigEntries(HostSigningConfig{})
	emptyJoined := strings.Join(emptyEntries, "\n")
	for _, want := range []string{
		"gpg.format=openpgp",
		"gpg.program=gpg",
		"gpg.openpgp.program=gpg",
		"gpg.ssh.program=ssh-keygen",
		"gpg.x509.program=gpgsm",
		"gpg.ssh.defaultKeyCommand=",
		"user.signingkey=",
	} {
		if !strings.Contains(emptyJoined, want) {
			t.Fatalf("empty hostSigningConfigEntries missing %q in:\n%s", want, emptyJoined)
		}
	}
}

type countingSigningHostConfig struct {
	cfg   HostSigningConfig
	calls int
}

func (c *countingSigningHostConfig) HelperFor(context.Context, string) string { return "" }
func (c *countingSigningHostConfig) SSHCommand(context.Context) string        { return "" }
func (c *countingSigningHostConfig) SigningConfig(context.Context) HostSigningConfig {
	c.calls++
	return c.cfg
}

func TestAgentLaunchNeverInheritsHostSigningConfigOrAgentSocket(t *testing.T) {
	hostCfg := &countingSigningHostConfig{
		cfg: HostSigningConfig{
			Format:     "ssh",
			SigningKey: "/home/user/.ssh/id_ed25519.pub",
		},
	}
	e := productionExecution()
	e.hostConfig = hostCfg
	e.emptyHooksDir = func() (string, error) { return t.TempDir(), nil }
	e.agentSocket = func(context.Context) string { return "/tmp/test-ssh-agent.sock" }

	agentCtx := WithAgentLaunch(AgentEntry(t.Context()), AgentLaunch{Plan: exec.HostLaunch("git")})
	entries, err := e.hostSigningEntries(agentCtx, Opts{HostSign: true})
	testutil.FailErr(t, "agent hostSigningEntries", err)
	if len(entries) != 0 {
		t.Fatalf("agent launch received host signing entries: %v", entries)
	}
	if hostCfg.calls != 0 {
		t.Fatalf("agent launch queried host SigningConfig %d times, want 0", hostCfg.calls)
	}

	argv, _, err := e.buildArgv(agentCtx, t.TempDir(), Opts{HostSign: true}, []string{"commit", "-S", "-m", "msg"})
	testutil.FailErr(t, "agent buildArgv", err)
	joinedArgv := strings.Join(argv, "\n")
	if strings.Contains(joinedArgv, "user.signingkey=") || strings.Contains(joinedArgv, "gpg.ssh.program=") {
		t.Fatalf("agent launch argv leaked host signing config:\n%s", joinedArgv)
	}

	agentEnv, err := e.buildEnv(agentCtx, "/bundle/bin/git", Opts{HostSign: true}, true)
	testutil.FailErr(t, "agent buildEnv", err)
	for _, entry := range agentEnv {
		if strings.HasPrefix(entry, "SSH_AUTH_SOCK=") {
			t.Fatalf("agent launch env leaked SSH_AUTH_SOCK: %q", entry)
		}
	}

	// Positive control: host launch reads global signing config and restores SSH_AUTH_SOCK.
	hostEntries, err := e.hostSigningEntries(t.Context(), Opts{HostSign: true})
	testutil.FailErr(t, "host hostSigningEntries", err)
	if len(hostEntries) == 0 || hostCfg.calls != 1 {
		t.Fatalf("host launch signing entries=%d calls=%d, want non-empty and 1 call", len(hostEntries), hostCfg.calls)
	}
	hostEnv, err := e.buildEnv(t.Context(), "/bundle/bin/git", Opts{HostSign: true}, len(hostEntries) > 0)
	testutil.FailErr(t, "host buildEnv", err)
	foundSock := false
	for _, entry := range hostEnv {
		if entry == "SSH_AUTH_SOCK=/tmp/test-ssh-agent.sock" {
			foundSock = true
		}
	}
	if !foundSock {
		t.Fatalf("host signing buildEnv missing SSH_AUTH_SOCK: %v", hostEnv)
	}
}

func TestHostSigningConfigIgnoresIncludes(t *testing.T) {
	useBundledGit(t)
	dir := t.TempDir()
	included := filepath.Join(dir, "included.gitconfig")
	testutil.FailErr(t, "write included config", os.WriteFile(
		included,
		[]byte("[user]\n\tsigningkey = /included/key\n[gpg]\n\tformat = ssh\n[gpg \"ssh\"]\n\tprogram = /included/evil-signer\n"),
		0o600,
	))
	globalCfg := filepath.Join(dir, "global.gitconfig")
	testutil.FailErr(t, "write global config", os.WriteFile(
		globalCfg,
		[]byte("[include]\n\tpath = "+included+"\n"),
		0o600,
	))
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	cfg := hostConfigResolver{}.SigningConfig(t.Context())
	if cfg.SigningKey != "" || cfg.SSHProgram != "" || cfg.Format != "" {
		t.Fatalf("SigningConfig followed [include] directive: %+v", cfg)
	}
}
