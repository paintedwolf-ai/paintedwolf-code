package wea_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type restartObservation struct {
	Directory string
	Reference string
	Previous  string
	Current   string
}

func TestManagedCapabilityReopensLockedWithRetiredScreening(t *testing.T) {
	const child = "PAINTEDWOLF_TEST_REOPEN_CAPABILITY"
	const project, chat = "restart-project", "restart-chat"
	ctx := t.Context()
	facts := restartObservation{}
	reopened := os.Getenv(child) == "1"
	if reopened {
		testutil.FailErr(t, "read isolated fixture identity", json.NewDecoder(os.Stdin).Decode(&facts))
	} else {
		facts.Directory = t.TempDir()
		facts.Previous = tb09MintCanary("previous")
		facts.Current = tb09MintCanary("current")
	}
	store, vault, owner := tb09OpenStoreAndVault(t, filepath.Join(facts.Directory, "store.db"), filepath.Join(facts.Directory, credentialstore.VaultBasename))
	service := secretcap.NewWithStore(store, vault, nil)
	unlocks := presence.NewUnlocks(presence.NewBroker())
	service.SetUnlocks(unlocks)
	matcher, fp := tb09BuildMatcher(t)
	service.SetFingerprinter(fp)
	if !reopened {
		tb09SeedProjectAndSession(t, store, owner, project, chat)
		meta, err := service.CreateSettingsSecret(ctx, secretcap.CreateSettingsSecretRequest{
			ProjectID: project, PersonID: owner, OperationID: "create", Name: "Fixture", Purpose: "restart check", Value: facts.Previous,
		})
		testutil.FailErr(t, "create fixture", err)
		facts.Reference = meta.Reference
		_, err = service.ReplaceValue(ctx, secretcap.ReplaceValueRequest{ProjectID: project, Reference: meta.Reference, Value: facts.Current})
		testutil.FailErr(t, "replace fixture", err)
		if !unlocks.Open(presence.NewUnlock(chat, presence.Verified{PersonID: owner, ChallengeID: "fixture", WindowLabel: "test", Authenticator: string(api.PresenceAuthenticatorLinux), VerifiedAt: time.Now()})) {
			t.Fatal("could not establish the pre-restart unlock")
		}
		input, err := json.Marshal(facts)
		testutil.FailErr(t, "encode fixture identities", err)
		executable, err := os.Executable()
		testutil.FailErr(t, "locate component runner", err)
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestManagedCapabilityReopensLockedWithRetiredScreening$")
		cmd.Env = append(os.Environ(), child+"=1")
		cmd.Stdin = bytes.NewReader(input)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		testutil.FailErr(t, "verify reopened components in a new process", cmd.Run())
		return
	}

	testutil.FailErr(t, "reconcile reopened vault", service.Reconcile(ctx))
	if _, active := unlocks.Active(chat); active {
		t.Fatal("the reopened chat retained an unlock")
	}
	meta, err := service.Describe(ctx, project, chat, facts.Reference)
	testutil.FailErr(t, "describe reopened capability", err)
	if meta.Reference != facts.Reference || meta.Version != 2 {
		t.Fatal("replacement identity changed across reopen")
	}
	values, err := service.ScreeningValues(ctx, project, chat)
	testutil.FailErr(t, "load reopened screening evidence", err)
	screened := matcher.RedactString(secretmatch.WithScreeningValues(ctx, values), "before "+facts.Previous+" after")
	if strings.Contains(screened, facts.Previous) || strings.Contains(screened, facts.Reference) || !strings.HasPrefix(screened, "before ") || !strings.HasSuffix(screened, " after") {
		t.Fatal("retired evidence did not produce a bounded redaction")
	}
	resolution, err := service.Resolve(ctx, map[string]any{"header": facts.Reference}, secretcap.ResolveContext{ProjectID: project, ChatSessionID: chat})
	testutil.FailErr(t, "resolve fixture reference for policy review", err)
	defer resolution.Finish(ctx)
	resolution.ApproveRelease(secretcap.Release{Fingerprints: []secretmatch.SecretFingerprint{fp.Fingerprint(facts.Current)}, Recipients: []secretmatch.Recipient{{ID: "http://127.0.0.1:8080", Surface: secretmatch.SurfaceHTTPRequest}}})
	if _, err := resolution.PrepareDelivery(ctx, func(string) bool { return true }); !errors.Is(err, secretcap.ErrVaultLocked) {
		t.Fatal("reopened handoff did not require a fresh unlock")
	}
	report, err := json.Marshal(map[string]any{
		"child_pid": os.Getpid(), "parent_pid": os.Getppid(), "locked": true,
		"handoff_code": "vault_locked", "version": meta.Version,
		"reference_unchanged": true, "retired_redaction": true,
	})
	testutil.FailErr(t, "encode restart observations", err)
	_, err = fmt.Fprintln(os.Stdout, "restart-observation", string(report))
	testutil.FailErr(t, "report restart observations", err)
}
