package secretcap

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSecretVariables_NamingAndShadowing(t *testing.T) {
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
}

func TestSecretVariables_ConcurrencyAndBaseEnv(t *testing.T) {
	service, _, _ := testService(t)
	owner := testOwner(t, service)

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

func TestSecretVariables_BaseEnvAndIsolation(t *testing.T) {
	service, _, _ := testService(t)
	owner := testOwner(t, service)

	t.Run("non_default_base_env_collision_and_operation_id_idempotency", func(t *testing.T) {
		for _, reserved := range []string{"NO_COLOR", "LC_CTYPE", "XDG_STATE_HOME", "HTTP_PROXY", "GIT_SSH_COMMAND"} {
			_, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
				ProjectID: testdbseed.DefaultProjectID, OperationID: "base-env-" + reserved, PersonID: owner,
				Name: "Env Test", Variable: reserved, Purpose: "base env test", Value: "val-" + reserved,
			})
			if !errors.Is(err, ErrInvalidVariable) {
				t.Fatalf("reserved base env %q: got err=%v, want ErrInvalidVariable", reserved, err)
			}
		}

		service.SetBaseEnvChecker(func(name string) bool { return name == "CUSTOM_HOST_ENV" })
		defer service.SetBaseEnvChecker(nil)

		_, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "custom-base-env-explicit", PersonID: owner,
			Name: "Custom Host", Variable: "CUSTOM_HOST_ENV", Purpose: "custom env test", Value: "custom-val",
		})
		if !errors.Is(err, ErrInvalidVariable) {
			t.Fatalf("custom base env explicit: got err=%v, want ErrInvalidVariable", err)
		}
		derived, err := service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "custom-base-env-derived", PersonID: owner,
			Name: "Custom Host Env", Purpose: "custom env derived test", Value: "custom-val-2",
		})
		testutil.FailErr(t, "derived avoiding custom base env", err)
		if derived.Variable != "CUSTOM_HOST_ENV_2" {
			t.Fatalf("derived variable = %q, want CUSTOM_HOST_ENV_2", derived.Variable)
		}

		// Verify constraint classifier distinguishes variable vs operation_id.
		if isVariableUniqueConstraintError(errors.New("UNIQUE constraint failed: managed_secrets.project_id, managed_secrets.operation_id")) {
			t.Fatal("operation_id unique error must not be classified as variable collision")
		}
		if !isOperationIDUniqueConstraintError(errors.New("UNIQUE constraint failed: managed_secrets.project_id, managed_secrets.operation_id")) {
			t.Fatal("operation_id unique error must be classified as operation_id collision")
		}
		if !isVariableUniqueConstraintError(errors.New("UNIQUE constraint failed: managed_secrets.project_id, managed_secrets.variable")) {
			t.Fatal("variable unique error must be classified as variable collision")
		}

		// Concurrent replay of the exact same operation_id must all succeed with the same secret.
		var rwg sync.WaitGroup
		const replays = 4
		metas := make([]Metadata, replays)
		rerrs := make([]error, replays)
		for i := 0; i < replays; i++ {
			rwg.Add(1)
			go func(idx int) {
				defer rwg.Done()
				metas[idx], rerrs[idx] = service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
					ProjectID: testdbseed.DefaultProjectID, OperationID: "same-op-replay", PersonID: owner,
					Name: "Idempotent Key", Variable: "IDEMPOTENT_KEY", Purpose: "replay test", Value: "idempotent-val",
				})
			}(i)
		}
		rwg.Wait()
		for i := 0; i < replays; i++ {
			testutil.FailErr(t, fmt.Sprintf("concurrent same-op replay %d", i), rerrs[i])
			if metas[i].Reference != metas[0].Reference || metas[i].Variable != "IDEMPOTENT_KEY" {
				t.Fatalf("replay %d = (%s, %s), want (%s, IDEMPOTENT_KEY)", i, metas[i].Reference, metas[i].Variable, metas[0].Reference)
			}
		}
	})

	t.Run("scope_and_worker_isolation", func(t *testing.T) {
		const (
			chatA = "iso-chat-a"
			chatB = "iso-chat-b"
		)
		_, err := service.Put(t.Context(), PutRequest{
			ProjectID: testdbseed.DefaultProjectID, ChatSessionID: chatA, SessionID: chatA,
			OperationID: "iso-chat-a", Name: "Chat A Only", Variable: "CHAT_A_ONLY",
			Purpose: "isolation", Scope: ScopeChat, Origin: OriginGenerated, Format: FormatBase64URL, EntropyBits: 256, Value: "chat-a-secret",
		})
		testutil.FailErr(t, "put chat A secret", err)
		_, err = service.CreateSettingsSecret(t.Context(), CreateSettingsSecretRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "iso-proj", PersonID: owner,
			Name: "Proj Shared", Variable: "PROJ_SHARED", Purpose: "isolation", Value: "proj-shared-secret",
		})
		testutil.FailErr(t, "put project secret", err)

		// Chat A (and any worker sharing chatA as its chat session) sees both.
		visA, err := service.ResolvableVariables(t.Context(), testdbseed.DefaultProjectID, chatA)
		testutil.FailErr(t, "visible to chat A", err)
		if _, ok := visA["CHAT_A_ONLY"]; !ok {
			t.Fatal("chat A should see CHAT_A_ONLY")
		}
		if _, ok := visA["PROJ_SHARED"]; !ok {
			t.Fatal("chat A should see PROJ_SHARED")
		}

		// Chat B sees project secret, NOT chat A's chat-scoped secret.
		visB, err := service.ResolvableVariables(t.Context(), testdbseed.DefaultProjectID, chatB)
		testutil.FailErr(t, "visible to chat B", err)
		if _, ok := visB["CHAT_A_ONLY"]; ok {
			t.Fatal("chat B must NOT see chat A's CHAT_A_ONLY")
		}
		if _, ok := visB["PROJ_SHARED"]; !ok {
			t.Fatal("chat B should see PROJ_SHARED")
		}

		// Another project sees neither.
		visOther, err := service.ResolvableVariables(t.Context(), "other-project", chatA)
		testutil.FailErr(t, "visible to other project", err)
		if len(visOther) != 0 {
			t.Fatalf("other project must see 0 bindings, got %v", visOther)
		}
	})
}
