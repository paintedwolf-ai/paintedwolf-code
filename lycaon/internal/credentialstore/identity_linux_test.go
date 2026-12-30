package credentialstore

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vaultidentity"
)

// fakeService answers like the identity service, keeping one account map.
type fakeService struct {
	t      *testing.T
	probe  vaultidentity.Response
	values map[string][]byte
}

func startFakeService(t *testing.T, probe vaultidentity.Response) (*fakeService, *vaultidentity.Client) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vi") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen", err)
	t.Cleanup(func() { _ = listener.Close() })
	svc := &fakeService{t: t, probe: probe, values: map[string][]byte{}}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go svc.serve(conn)
		}
	}()
	client := vaultidentity.NewClient(path)
	t.Cleanup(func() { _ = client.Close() })
	return svc, client
}

func (s *fakeService) serve(conn net.Conn) {
	defer conn.Close()
	for {
		var req vaultidentity.Request
		if vaultidentity.ReadFrame(conn, &req) != nil {
			return
		}
		resp := s.probe
		if resp.Status == vaultidentity.StatusOK {
			switch req.Op {
			case vaultidentity.OpProbe:
			case vaultidentity.OpRead:
				if value, ok := s.values[req.Account]; ok {
					resp.Value = value
				} else {
					resp.Status = vaultidentity.StatusNotFound
				}
			case vaultidentity.OpCreate:
				if _, ok := s.values[req.Account]; ok {
					resp.Status = vaultidentity.StatusExists
				} else {
					s.values[req.Account] = append([]byte(nil), req.Value...)
				}
			case vaultidentity.OpRemove:
				delete(s.values, req.Account)
			}
		}
		if vaultidentity.WriteFrame(conn, resp) != nil {
			return
		}
	}
}

func TestServiceCustodyOpensTheVaultUnattended(t *testing.T) {
	svc, client := startFakeService(t, vaultidentity.Response{Status: vaultidentity.StatusOK, LauncherPID: 42})
	c := probeCustody(client)
	if c.mode != custodyService || c.launcherPID != 42 {
		t.Fatalf("custody = %+v", c)
	}
	report, err := c.report("/cfg/credential-vault.age")
	testutil.FailErr(t, "report service custody", err)
	if report.Mode != CustodyIdentityService || !report.ServiceVerified {
		t.Fatalf("service custody report = %+v", report)
	}
	testutil.FailErr(t, "verify service identity protection", c.verifyIdentityProtection())
	p := c.provider("/cfg/credential-vault.age").(*itemsIdentityProvider)
	created, err := p.LoadOrCreate(false)
	testutil.FailErr(t, "create identity", err)
	loaded, err := p.LoadOrCreate(true)
	testutil.FailErr(t, "load identity", err)
	if created != loaded || len(svc.values) != 1 {
		t.Fatal("the service did not keep one identity")
	}
	other := c.provider("/other/credential-vault.age").(*itemsIdentityProvider)
	if _, err := other.LoadOrCreate(true); !errors.Is(err, ErrIdentityMissing) {
		t.Fatalf("another root's missing identity: %v", err)
	}
	testutil.FailErr(t, "purge identity", p.Purge())
	if len(svc.values) != 0 {
		t.Fatal("purge left the identity")
	}
	testutil.FailErr(t, "purge again", p.Purge())
	if _, err := p.LoadOrCreate(true); !errors.Is(err, ErrIdentityMissing) {
		t.Fatalf("missing identity under a vault: %v", err)
	}
}

func TestServiceCustodyReportsEmptyAndFailedResponses(t *testing.T) {
	svc, client := startFakeService(t, vaultidentity.Response{Status: vaultidentity.StatusOK, LauncherPID: 42})
	svc.values[identityAccount("/cfg/credential-vault.age")] = []byte{}
	p := probeCustody(client).provider("/cfg/credential-vault.age")
	_, err := p.LoadOrCreate(true)
	assertIdentityRecoveryError(t, err, ErrVaultCorrupt)
	svc.probe = vaultidentity.Response{Status: vaultidentity.StatusUnavailable, Code: "store"}
	_, err = p.LoadOrCreate(true)
	assertIdentityRecoveryError(t, err, ErrCustodianUnavailable)
	if identityStatus(err) != vaultidentity.StatusUnavailable {
		t.Fatalf("store failure: %v", err)
	}
	err = p.Purge()
	assertIdentityRecoveryError(t, err, ErrCustodianUnavailable)
	if identityStatus(err) != vaultidentity.StatusUnavailable {
		t.Fatalf("purge during store failure: %v", err)
	}
	svc.probe = vaultidentity.Response{Status: vaultidentity.StatusRefused, Code: "executable_mismatch"}
	_, err = p.LoadOrCreate(true)
	assertIdentityRecoveryError(t, err, ErrLauncherRefused)
	assertIdentityRecoveryError(t, p.Purge(), ErrLauncherRefused)
	if len(svc.values) != 1 {
		t.Fatal("failed service operations changed the retained identity")
	}
}

func TestAbsentOrUnavailableServiceCannotSelectAppPassword(t *testing.T) {
	absent := unavailableCustody(t)
	if absent.mode != custodyUnavailable || absent.launcherPID != 0 {
		t.Fatalf("absent service custody = %+v", absent)
	}
	if err := absent.verifyIdentityProtection(); !errors.Is(err, ErrCustodianUnavailable) {
		t.Fatalf("absent service protection verification: %v", err)
	}
	if _, err := absent.provider("/cfg/credential-vault.age").LoadOrCreate(false); !errors.Is(err, ErrCustodianAbsent) {
		t.Fatalf("absent service must refuse password setup: %v", err)
	}
	_, client := startFakeService(t, vaultidentity.Response{Status: vaultidentity.StatusUnavailable, Code: "manifest_unreadable"})
	if c := probeCustody(client); c.mode != custodyUnavailable {
		t.Fatalf("unavailable service custody = %+v", c)
	}
}

func TestRefusedEngineCannotOpenTheVaultOnAnyPath(t *testing.T) {
	_, client := startFakeService(t, vaultidentity.Response{Status: vaultidentity.StatusRefused, Code: "executable_mismatch", Message: "pw for pid 7"})
	c := probeCustody(client)
	if c.mode != custodyRefused || c.launcherPID != 0 {
		t.Fatalf("custody = %+v", c)
	}
	if err := c.verifyIdentityProtection(); !errors.Is(err, ErrLauncherRefused) {
		t.Fatalf("refused protection verification: %v", err)
	}
	p := c.provider("/cfg/credential-vault.age")
	if _, err := p.LoadOrCreate(false); !errors.Is(err, ErrLauncherRefused) || identityStatus(err) != vaultidentity.StatusRefused {
		t.Fatalf("load: %v (status=%q)", err, identityStatus(err))
	}
	if err := p.Purge(); !errors.Is(err, ErrLauncherRefused) || identityStatus(err) != vaultidentity.StatusRefused {
		t.Fatalf("purge: %v (status=%q)", err, identityStatus(err))
	}
	if p.Describe() == "" {
		t.Fatal("refused provider has no description")
	}
	if key := p.custodyKey(); key.mode != CustodyRefused || key.canShare() {
		t.Fatalf("refused custody key = %+v, shareable", key)
	}
}

func TestCredentialProtectionProbeRefusesIsolatedProvider(t *testing.T) {
	if err := VerifyIdentityProtection(); err == nil {
		t.Fatal("an isolated test process qualified the release credential provider")
	}
}

func TestServiceCorruptionPreservesIdentityAndCiphertext(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status vaultidentity.Status
		want   error
	}{
		{"stored corruption", vaultidentity.StatusCorrupt, ErrVaultCorrupt},
		{"store I/O failure", vaultidentity.StatusUnavailable, ErrCustodianUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, client := startFakeService(t, vaultidentity.Response{Status: vaultidentity.StatusOK, LauncherPID: 42})
			custody := probeCustody(client)
			path := filepath.Join(t.TempDir(), VaultBasename)
			backend := func() *namespaceBackend {
				return &namespaceBackend{vault: &vaultFile{path: path, provider: custody.provider(path)}, namespace: "providers"}
			}
			testutil.FailErr(t, "save credential before damage", backend().Set("openai", "kept"))
			ciphertext, err := os.ReadFile(path)
			testutil.FailErr(t, "read original ciphertext", err)
			before, err := os.Stat(path)
			testutil.FailErr(t, "stat original ciphertext", err)
			identity := append([]byte(nil), svc.values[identityAccount(path)]...)
			svc.probe = vaultidentity.Response{Status: tt.status}
			_, err = backend().Snapshot()
			assertIdentityRecoveryError(t, err, tt.want)
			assertIdentityRecoveryError(t, backend().Set("openai", "replacement"), tt.want)
			after, err := os.Stat(path)
			testutil.FailErr(t, "stat preserved ciphertext", err)
			current, err := os.ReadFile(path)
			testutil.FailErr(t, "read preserved ciphertext", err)
			if !os.SameFile(before, after) || !bytes.Equal(ciphertext, current) ||
				len(svc.values) != 1 || !bytes.Equal(identity, svc.values[identityAccount(path)]) {
				t.Fatal("failed custody access replaced the identity or ciphertext")
			}
			svc.probe = vaultidentity.Response{Status: vaultidentity.StatusOK, LauncherPID: 42}
			loaded, err := backend().Snapshot()
			testutil.FailErr(t, "read after custodian recovery", err)
			if loaded.Values["openai"] != "kept" {
				t.Fatal("recovery did not retain the saved credential")
			}
		})
	}
}

// identityStatus is the status a vault identity failure carries, or "".
func identityStatus(err error) vaultidentity.Status {
	var status *vaultidentity.StatusError
	if errors.As(err, &status) {
		return status.Status
	}
	return ""
}
