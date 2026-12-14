package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/clisocket"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/shellcontract"
	"github.com/lycaon/lycaon/internal/startupprotocol"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReadStartupAPITokenFromStdin(t *testing.T) {
	var cfg configuration.Config
	if err := readStartupAPIToken(strings.NewReader(""), &cfg); err != nil || cfg.APIToken != "" {
		t.Fatalf("unset env: got token=%q err=%v", cfg.APIToken, err)
	}
	t.Setenv(startupprotocol.APITokenStdinEnv, "1")
	want := strings.Repeat("a", 43)
	var frame bytes.Buffer
	_ = binary.Write(&frame, binary.BigEndian, uint32(len(want)))
	frame.WriteString(want)
	if err := readStartupAPIToken(&frame, &cfg); err != nil || cfg.APIToken != want {
		t.Fatalf("valid frame: got token=%q err=%v", cfg.APIToken, err)
	}
	if err := readStartupAPIToken(strings.NewReader("bad"), &cfg); err == nil {
		t.Fatal("expected malformed token frame to fail")
	}
}

func TestStartupFailureSeparatesCustodyFromCorruption(t *testing.T) {
	for err, want := range map[error]string{
		hostlock.ErrStoreInstanceLocked:         "store_locked",
		credentialstore.ErrCustodianUnavailable: "credential_vault_custodian_unavailable",
		credentialstore.ErrCustodianAbsent:      "credential_vault_custodian_absent",
		credentialstore.ErrLauncherRefused:      "credential_vault_launcher_refused",
		credentialstore.ErrIdentityMissing:      "credential_vault_identity_missing",
		credentialstore.ErrVaultCorrupt:         "credential_vault_corrupt",
		errors.New("unclassified"):              "build_failed",
	} {
		for _, wrapped := range []error{
			err,
			fmt.Errorf("initialize credentials: %w", err),
			fmt.Errorf("initialize credentials: %w", errors.Join(err, errors.New("custodian response"))),
		} {
			if got := startupFailureCode(wrapped); got != want {
				t.Errorf("%v: got %q, want %q", wrapped, got, want)
			}
		}
	}
}

func TestStoreContentionPreservesTheShellSignalAcrossWrappedFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	claim, err := hostlock.AcquireStore(path)
	testutil.FailErr(t, "claim store", err)
	defer claim.Release()
	other, locked := hostlock.AcquireStore(path)
	if locked == nil {
		other.Release()
		t.Fatal("a second process claim must fail")
	}
	var stderr bytes.Buffer
	if status := reportCLIResult(&stderr, nil); status != 0 || stderr.Len() != 0 {
		t.Fatalf("success status %d, stderr %q", status, stderr.String())
	}
	var stdout bytes.Buffer
	unrelated := reportOpen(&stdout, &stderr, clisocket.Response{Status: clisocket.StatusError, Message: locked.Error()})
	if status := reportCLIResult(&stderr, unrelated); status != 1 || stdout.Len() != 0 {
		t.Fatalf("an unrelated failure with matching text produced status %d", status)
	}
	stderr.Reset()
	combined := errors.Join(errors.New("cleanup"), fmt.Errorf("startup: %w", locked))
	if status := reportCLIResult(&stderr, combined); status != shellcontract.Values.StoreInstanceLockedExit ||
		startupFailureCode(combined) != "store_locked" || !strings.Contains(stderr.String(), path) {
		t.Fatalf("store contention status %d, startup %q, stderr %q", status, startupFailureCode(combined), stderr.String())
	}
}

func TestOpenResponseSeparatesProjectSelectionFromCreationAndAmbiguity(t *testing.T) {
	const name = "distinctive-project"
	resp := clisocket.Response{
		Status:   clisocket.StatusOK,
		Action:   api.CLIOpenActionOpen,
		Projects: []clisocket.ProjectRow{{Name: name, Path: "/first"}},
	}
	var stdout, stderr bytes.Buffer
	testutil.FailErr(t, "open existing", reportOpen(&stdout, &stderr, resp))
	if !strings.Contains(stdout.String(), name) || stderr.Len() != 0 {
		t.Fatalf("open output %q, stderr %q", stdout.String(), stderr.String())
	}
	stdout.Reset()
	resp.Action = api.CLIOpenActionCreate
	testutil.FailErr(t, "propose creation", reportOpen(&stdout, &stderr, resp))
	if stdout.Len() == 0 || strings.Contains(stdout.String(), name) || stderr.Len() != 0 {
		t.Fatalf("creation output %q, stderr %q", stdout.String(), stderr.String())
	}
	stdout.Reset()
	resp.Status = clisocket.StatusAmbiguous
	resp.Projects = append(resp.Projects, clisocket.ProjectRow{Name: name, Path: "/second"})
	if err := reportOpen(&stdout, &stderr, resp); err == nil || stdout.Len() != 0 {
		t.Fatalf("ambiguity output %q, error %v", stdout.String(), err)
	}
	for _, project := range resp.Projects {
		if !strings.Contains(stderr.String(), project.Path) {
			t.Fatalf("ambiguity omitted %q from %q", project.Path, stderr.String())
		}
	}
}
