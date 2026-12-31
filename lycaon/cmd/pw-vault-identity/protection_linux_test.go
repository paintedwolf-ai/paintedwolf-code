package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vaultidentity"
)

func TestDedicatedServiceRequiresExactlyTheVerificationCapability(t *testing.T) {
	const ptrace = uint64(1) << unix.CAP_SYS_PTRACE
	safe := dedicatedProtection{uids: [4]int{999, 999, 999, 999}, gids: [4]int{999, 999, 999, 999}, effective: ptrace, permitted: ptrace, inheritable: ptrace, bounding: ptrace, ambient: ptrace, noNewPrivileges: 1}
	testutil.FailErr(t, "accept dedicated service", safe.validate())
	primaryOnly := safe
	primaryOnly.groups = []int{safe.gids[0]}
	testutil.FailErr(t, "accept systemd primary group membership", primaryOnly.validate())
	cases := map[string]func(*dedicatedProtection){
		"effective root uid":   func(f *dedicatedProtection) { f.uids[1] = 0 },
		"saved root uid":       func(f *dedicatedProtection) { f.uids[2] = 0 },
		"filesystem root uid":  func(f *dedicatedProtection) { f.uids[3] = 0 },
		"effective root gid":   func(f *dedicatedProtection) { f.gids[1] = 0 },
		"saved foreign gid":    func(f *dedicatedProtection) { f.gids[2] = 1001 },
		"filesystem root gid":  func(f *dedicatedProtection) { f.gids[3] = 0 },
		"root user":            func(f *dedicatedProtection) { f.uids[0] = 0 },
		"root group":           func(f *dedicatedProtection) { f.gids[0] = 0 },
		"supplementary group":  func(f *dedicatedProtection) { f.groups = []int{10} },
		"primary and foreign":  func(f *dedicatedProtection) { f.groups = []int{f.gids[0], 10} },
		"privilege escalation": func(f *dedicatedProtection) { f.noNewPrivileges = 0 },
		"missing effective":    func(f *dedicatedProtection) { f.effective = 0 },
		"extra permitted":      func(f *dedicatedProtection) { f.permitted |= 1 << unix.CAP_DAC_OVERRIDE },
		"extra inheritable":    func(f *dedicatedProtection) { f.inheritable |= 1 << unix.CAP_NET_ADMIN },
		"extra bounding":       func(f *dedicatedProtection) { f.bounding |= 1 << unix.CAP_SETPCAP },
		"extra ambient":        func(f *dedicatedProtection) { f.ambient |= 1 << unix.CAP_CHOWN },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			facts := safe
			mutate(&facts)
			if facts.validate() == nil {
				t.Fatal("unsafe service accepted")
			}
		})
	}
}

func TestDedicatedProtectionReadsActualKernelFacts(t *testing.T) {
	facts, err := readDedicatedProtection()
	testutil.FailErr(t, "read protection", err)
	if facts.uids[0] != os.Getuid() || facts.gids[0] != os.Getgid() {
		t.Fatal("wrong process identity")
	}
	if (requireDedicatedProtection() == nil) != (facts.validate() == nil) {
		t.Fatal("startup did not use the actual protection facts")
	}
}

func TestNegativeIdleExitIsRefusedBeforeListening(t *testing.T) {
	stateDir := t.TempDir()
	for _, tc := range []struct {
		flag string
		want time.Duration
	}{
		{flag: "--idle-exit=0", want: 0},
		{flag: "--idle-exit=1s", want: time.Second},
	} {
		cfg, err := parseRunConfig([]string{"--state", stateDir, tc.flag})
		testutil.FailErr(t, "accept "+tc.flag, err)
		if cfg.idle != tc.want {
			t.Fatalf("parseRunConfig(%q).idle = %v, want %v", tc.flag, cfg.idle, tc.want)
		}
	}
	if _, err := parseRunConfig([]string{"--state", stateDir, "--idle-exit=-1s"}); !errors.Is(err, errNegativeIdleExit) {
		t.Fatalf("parseRunConfig negative idle-exit = %v, want %v", err, errNegativeIdleExit)
	}
	sockPath := filepath.Join(t.TempDir(), "vault.sock")
	if err := run([]string{"--state", stateDir, "--socket", sockPath, "--idle-exit=-1s"}); !errors.Is(err, errNegativeIdleExit) {
		t.Fatalf("run negative idle-exit = %v, want %v", err, errNegativeIdleExit)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("negative idle-exit created socket %q: %v", sockPath, err)
	}
}

// An administrator who selects a custody policy the service cannot read gets
// that refusal through the started command, never the installed default trust.
func TestStartedServiceRefusesCallersWhenItsSelectedPolicyIsMissing(t *testing.T) {
	// run makes the process non-dumpable; later tests get the earlier state back.
	dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	testutil.FailErr(t, "read dumpable state", err)
	t.Cleanup(func() {
		if dumpable == 1 {
			testutil.FailErr(t, "restore dumpable state", unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0))
		}
	})
	sockDir, err := os.MkdirTemp("", "vi") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socket, state := filepath.Join(sockDir, "s.sock"), t.TempDir()
	policy := filepath.Join(t.TempDir(), "missing.json")
	done := make(chan error, 1)
	go func() {
		done <- run([]string{"--socket", socket, "--state", state, "--idle-exit=0", "--trust-policy", policy})
	}()
	client := vaultidentity.NewClient(socket)
	defer func() { _ = client.Close() }()
	var resp vaultidentity.Response
	testutil.WaitFor(t, "the started service answers", func() bool {
		select {
		case runErr := <-done:
			t.Fatalf("the service ended before it answered: %v", runErr)
		default:
		}
		answer, askErr := client.Do(vaultidentity.Request{Op: vaultidentity.OpCreate, Account: "age-x25519-identity-v1:0a", Value: []byte("identity")})
		if askErr != nil && !errors.Is(askErr, vaultidentity.ErrServiceAbsent) {
			t.Fatalf("request to the started service: %v", askErr)
		}
		resp = answer
		return askErr == nil
	})
	if resp.Status != vaultidentity.StatusUnavailable || resp.Message != "the administrator-selected custody policy is unavailable" {
		t.Fatalf("response with a missing custody policy = %+v", resp)
	}
	entries, err := os.ReadDir(state)
	testutil.FailErr(t, "read state directory", err)
	if len(entries) != 0 {
		t.Fatalf("a refused caller stored %v", entries)
	}
	// An answered request proves the service handles the stop signal by now.
	testutil.FailErr(t, "stop the service", unix.Kill(os.Getpid(), unix.SIGTERM))
	select {
	case err := <-done:
		testutil.FailErr(t, "stopped service", err)
	case <-t.Context().Done():
		t.Fatal("the service did not stop on SIGTERM")
	}
}

func TestKernelCredentialFieldsAreCompleteAndUnambiguous(t *testing.T) {
	uids, gids, err := credentialIDs([]byte("Name:\tpw\nUid:\t1000\t1000\t1000\t1000\nGid:\t2000\t2000\t2000\t2000\n"))
	testutil.FailErr(t, "read four identities", err)
	if uids != [4]int{1000, 1000, 1000, 1000} || gids != [4]int{2000, 2000, 2000, 2000} {
		t.Fatal("lost credential identity")
	}
	for _, bad := range []string{"", "Uid: 1 1 1 1", "Uid: 1 1 1\nGid: 1 1 1 1", "Uid: 1 1 1 1\nUid: 1 1 1 1\nGid: 1 1 1 1", "Uid: 1 -1 1 1\nGid: 1 1 1 1", "Uid: 1 1 1 4294967296\nGid: 1 1 1 1"} {
		if _, _, err := credentialIDs([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
