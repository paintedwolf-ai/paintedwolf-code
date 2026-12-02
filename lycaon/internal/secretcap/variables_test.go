package secretcap

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSecretVariables_NamingShadowingLifetimeAndConcurrency(t *testing.T) {
	service, _, _ := testService(t)
	owner := testOwner(t, service)

	t.Run("derived_collisions_and_lifetime_reservation_after_revoke", func(t *testing.T) {
		first, err := service.Generate(t.Context(), GenerateRequest{
			ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "chat-1", SessionID: "chat-1",
			OperationID: "gen-1", Name: "Grafana admin password", Scope: ScopeChat,
		})
		testutil.FailErr(t, "generate first", err)
		if first.Variable != "GRAFANA_ADMIN_PASSWORD" {
			t.Fatalf("first.Variable = %q, want GRAFANA_ADMIN_PASSWORD", first.Variable)
		}
		second, err := service.Generate(t.Context(), GenerateRequest{
			ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "chat-1", SessionID: "chat-1",
			OperationID: "gen-2", Name: "Grafana admin password", Scope: ScopeChat,
		})
		testutil.FailErr(t, "generate second", err)
		if second.Variable != "GRAFANA_ADMIN_PASSWORD_2" {
			t.Fatalf("second.Variable = %q, want GRAFANA_ADMIN_PASSWORD_2", second.Variable)
		}

		// Revoke first by variable name.
		revoked, err := service.RevokeByVariable(t.Context(), testdbseed.DefaultProjectID, "chat-1", "GRAFANA_ADMIN_PASSWORD")
		testutil.FailErr(t, "revoke by variable", err)
		if revoked.Reference != first.Reference || revoked.Variable != "GRAFANA_ADMIN_PASSWORD" {
			t.Fatalf("revoked = %+v, want ref=%s var=GRAFANA_ADMIN_PASSWORD", revoked, first.Reference)
		}

		// Reusing the revoked secret's variable name in the same scope must be refused.
		_, err = service.Generate(t.Context(), GenerateRequest{
			ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "chat-1", SessionID: "chat-1",
			OperationID: "gen-3", Name: "Another", Variable: "GRAFANA_ADMIN_PASSWORD", Scope: ScopeChat,
		})
		var varErr *VariableInvalidError
		if !errors.As(err, &varErr) {
			t.Fatalf("reusing revoked variable: got %v, want VariableInvalidError", err)
		}
	})

	t.Run("chat_shadows_project_including_when_revoked_and_live_alternatives_exclude_revoked", func(t *testing.T) {
		proj, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "proj-shadow", PersonID: owner,
			Name: "Shared DB pass", Variable: "DB_PASS", Purpose: "shared database", Value: "project-secret-123456",
		})
		testutil.FailErr(t, "create project secret", err)

		chatSec, err := service.Generate(t.Context(), GenerateRequest{
			ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "chat-shadow", SessionID: "chat-shadow",
			OperationID: "chat-shadow-op", Name: "Chat DB pass", Variable: "DB_PASS", Scope: ScopeChat,
		})
		testutil.FailErr(t, "create chat secret", err)

		// In chat-shadow, DB_PASS resolves to chat secret; in chat-sibling, it resolves to project secret.
		chatBindings, err := service.ResolvableVariables(t.Context(), testdbseed.DefaultProjectID, "chat-shadow")
		testutil.FailErr(t, "chat bindings", err)
		if chatBindings["DB_PASS"].Reference != chatSec.Reference {
			t.Fatalf("chat binding = %s, want chat ref %s", chatBindings["DB_PASS"].Reference, chatSec.Reference)
		}
		siblingBindings, err := service.ResolvableVariables(t.Context(), testdbseed.DefaultProjectID, "chat-sibling")
		testutil.FailErr(t, "sibling bindings", err)
		if siblingBindings["DB_PASS"].Reference != proj.Reference {
			t.Fatalf("sibling binding = %s, want project ref %s", siblingBindings["DB_PASS"].Reference, proj.Reference)
		}

		// Revoking DB_PASS in chat-shadow revokes ONLY the chat secret.
		revoked, err := service.RevokeByVariable(t.Context(), testdbseed.DefaultProjectID, "chat-shadow", "DB_PASS")
		testutil.FailErr(t, "revoke chat shadow", err)
		if revoked.Reference != chatSec.Reference {
			t.Fatalf("revoked wrong secret: %s, want %s", revoked.Reference, chatSec.Reference)
		}

		// Now in chat-shadow, DB_PASS still shadows the project secret as unusable (revoked),
		// and LiveVariableNames excludes DB_PASS; sibling still sees the live project secret.
		chatBindingsAfter, err := service.ResolvableVariables(t.Context(), testdbseed.DefaultProjectID, "chat-shadow")
		testutil.FailErr(t, "chat bindings after revoke", err)
		if chatBindingsAfter["DB_PASS"].Reference != chatSec.Reference || chatBindingsAfter["DB_PASS"].Usable {
			t.Fatalf("expected revoked chat binding to keep shadowing project secret: %+v", chatBindingsAfter["DB_PASS"])
		}
		liveChat, _, err := service.LiveVariableNames(t.Context(), testdbseed.DefaultProjectID, "chat-shadow")
		testutil.FailErr(t, "live chat names", err)
		for _, n := range liveChat {
			if n == "DB_PASS" {
				t.Fatalf("revoked DB_PASS must not appear in live alternatives: %v", liveChat)
			}
		}
		liveSibling, _, err := service.LiveVariableNames(t.Context(), testdbseed.DefaultProjectID, "chat-sibling")
		testutil.FailErr(t, "live sibling names", err)
		found := false
		for _, n := range liveSibling {
			if n == "DB_PASS" {
				found = true
			}
		}
		if !found {
			t.Fatalf("sibling chat must still see live project DB_PASS: %v", liveSibling)
		}
	})

	t.Run("concurrent_project_scope_creates_and_idempotent_replay", func(t *testing.T) {
		const workers = 6
		var wg sync.WaitGroup
		results := make([]Metadata, workers)
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				meta, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
					ProjectID: testdbseed.DefaultProjectID, OperationID: fmt.Sprintf("conc-proj-%d", idx), PersonID: owner,
					Name: "Concurrent Key", Purpose: "concurrency test", Value: fmt.Sprintf("concurrent-secret-value-%d", idx),
				})
				results[idx], errs[idx] = meta, err
			}(i)
		}
		wg.Wait()
		seenVars := map[string]bool{}
		for i := 0; i < workers; i++ {
			testutil.FailErr(t, fmt.Sprintf("concurrent create %d", i), errs[i])
			if results[i].Variable == "" || seenVars[results[i].Variable] {
				t.Fatalf("duplicate or empty variable %q in concurrent creates", results[i].Variable)
			}
			seenVars[results[i].Variable] = true
		}

		// Idempotent replay of the exact same operation_id returns the same metadata & variable.
		replay, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "conc-proj-0", PersonID: owner,
			Name: "Concurrent Key", Purpose: "concurrency test", Value: "concurrent-secret-value-0",
		})
		testutil.FailErr(t, "idempotent replay", err)
		if replay.Reference != results[0].Reference || replay.Variable != results[0].Variable {
			t.Fatalf("replay = (%s, %s), want (%s, %s)", replay.Reference, replay.Variable, results[0].Reference, results[0].Variable)
		}

		// Explicit concurrent collision in project scope allows exactly one winner.
		var cwg sync.WaitGroup
		var winners, rejected int
		var mu sync.Mutex
		for i := 0; i < 4; i++ {
			cwg.Add(1)
			go func(idx int) {
				defer cwg.Done()
				_, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
					ProjectID: testdbseed.DefaultProjectID, OperationID: fmt.Sprintf("conc-explicit-%d", idx), PersonID: owner,
					Name: "Explicit Key", Variable: "EXPLICIT_RACE_KEY", Purpose: "race test", Value: fmt.Sprintf("explicit-race-value-%d", idx),
				})
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					winners++
				} else if errors.Is(err, ErrInvalidVariable) {
					rejected++
				} else {
					t.Errorf("unexpected error: %v", err)
				}
			}(i)
		}
		cwg.Wait()
		if winners != 1 || rejected != 3 {
			t.Fatalf("explicit project race: winners=%d rejected=%d, want 1/3", winners, rejected)
		}
	})
}
