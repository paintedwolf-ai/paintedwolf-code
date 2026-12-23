package secretcap

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type historyState struct {
	ref, name         string
	values            []string
	revoked, unlocked bool
}

// Each history owns a project, database and vault. The seed and sequence reproduce its choices.
func TestManagedLifecycleHistories(t *testing.T) {
	for _, seed := range []uint64{11, 29} {
		for sequence := 0; sequence < 100; sequence++ {
			t.Run(fmt.Sprintf("seed-%d/sequence-%02d", seed, sequence), func(t *testing.T) {
				runManagedHistory(t, rand.New(rand.NewPCG(seed, uint64(sequence))))
			})
		}
	}
}

func runManagedHistory(t *testing.T, random *rand.Rand) {
	t.Helper()
	ctx := t.Context()
	const project, chat = testdbseed.DefaultProjectID, "root-1"
	service, vault, _ := testService(t)
	owner := testOwner(t, service)
	unlocks := presence.NewUnlocks(presence.NewBroker())
	service.SetUnlocks(unlocks)
	state := historyState{name: "history fixture", values: []string{"history-test-value-initial"}}
	meta, err := service.CreateSettingsSecret(ctx, CreateSettingsSecretRequest{ProjectID: project, PersonID: owner, OperationID: "initial", Name: state.name, Purpose: "component qualification", Value: state.values[0]})
	testutil.FailErr(t, "create fixture", err)
	state.ref = meta.Reference
	restartAt := 1 + random.IntN(10)
	for step := 0; step < 12; step++ {
		action := random.IntN(6)
		if step == restartAt {
			action = 6
		}
		var operationErr error
		expectRevoked := false
		switch action {
		case 0, 1:
			value := fmt.Sprintf("history-test-value-step-%02d", step)
			_, operationErr = service.ReplaceValue(ctx, ReplaceValueRequest{ProjectID: project, Reference: state.ref, Value: value})
			expectRevoked = state.revoked
			if !state.revoked {
				state.values = append(state.values, value)
			}
		case 2:
			name := fmt.Sprintf("history label %d", step)
			_, operationErr = service.Update(ctx, UpdateRequest{ProjectID: project, Reference: state.ref, Name: &name})
			expectRevoked = state.revoked
			if !state.revoked {
				state.name = name
			}
		case 3:
			_, operationErr = service.RevokeProject(ctx, project, state.ref, owner)
			state.revoked = true
		case 4:
			if !unlocks.Open(presence.NewUnlock(chat, presence.Verified{PersonID: owner, ChallengeID: fmt.Sprintf("test-%d", step), WindowLabel: "fixture", Authenticator: string(api.PresenceAuthenticatorLinux), VerifiedAt: time.Now()})) {
				t.Fatal("fixture unlock refused")
			}
			state.unlocked = true
		case 5:
			unlocks.Lock(chat, presence.EndScreenLocked)
			state.unlocked = false
		case 6:
			service = NewWithStore(service.repository.handle, vault, nil)
			unlocks = presence.NewUnlocks(presence.NewBroker())
			service.SetUnlocks(unlocks)
			operationErr = service.Reconcile(ctx)
			state.unlocked = false
		}
		if expectRevoked {
			if !errors.Is(operationErr, ErrRevoked) {
				t.Fatalf("step %d action %d: expected revoked refusal", step, action)
			}
		} else if operationErr != nil {
			t.Fatalf("step %d action %d: %v", step, action, operationErr)
		}
		got, err := service.Describe(ctx, project, chat, state.ref)
		testutil.FailErr(t, "describe capability", err)
		wantState := StateActive
		if state.revoked {
			wantState = StateRevoked
		}
		if got.Reference != state.ref || got.Scope != ScopeProject || got.Custody != CustodyPerson || got.State != wantState || got.Name != state.name || got.Version != int64(len(state.values)) {
			t.Fatalf("step %d action %d: capability metadata differs from expected state", step, action)
		}
		if _, ok := unlocks.Active(chat); ok != state.unlocked {
			t.Fatalf("step %d action %d: lock state differs", step, action)
		}
		evidence, err := service.ScreeningValues(ctx, project, chat)
		testutil.FailErr(t, "read screening state", err)
		if len(evidence) != len(state.values) {
			t.Fatalf("step %d action %d: version inventory differs", step, action)
		}
		for version, value := range state.values {
			retired := state.revoked || version+1 < len(state.values)
			found := false
			for _, item := range evidence {
				if item.Secret == value && item.Retired == retired && ((retired && item.Reference == "") || (!retired && item.Reference == state.ref)) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("step %d action %d: evidence differs for version %d", step, action, version+1)
			}
		}
	}
}
