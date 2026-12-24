package hostcontracts

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProjectManagedSecretAdministrationRunsTheWholeLifeWithoutRevealing(t *testing.T) {
	srv, secrets, values := contractfixture.NewManagedSecretServer(t)
	base := "/v1/projects/" + testdbseed.DefaultProjectID + "/secrets"

	created := contractfixture.DecodeSecret(t, contractfixture.CallSecrets(t, srv, http.MethodPost, base, map[string]any{
		"operation_id": uuid.NewString(),
		"name":         "Registry token",
		"purpose":      "publishes packages from any later chat",
		"secret_value": contractfixture.EnteredValue,
	}, http.StatusCreated))
	if created.Origin != "settings_entered" || created.Scope != "project" || created.Version != 1 {
		t.Fatalf("created capability = %+v", created)
	}
	id := contractfixture.ReferenceID(t, created.Reference)

	updated := contractfixture.DecodeSecret(t, contractfixture.CallSecrets(t, srv, http.MethodPatch, base+"/"+id, map[string]any{
		"name":              "Package registry token",
		"agent_use_ends_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}, http.StatusOK))
	if updated.Name != "Package registry token" || updated.AgentUseEndsAt == nil {
		t.Fatalf("updated capability = %+v", updated)
	}

	replaced := contractfixture.DecodeSecret(t, contractfixture.CallSecrets(t, srv, http.MethodPut, base+"/"+id+"/value", map[string]any{
		"secret_value": "sk-entered-lifecycle-000002",
	}, http.StatusOK))
	if replaced.Reference != created.Reference || replaced.Version != 2 || replaced.ValueReplacedAt == nil {
		t.Fatalf("replaced capability = %+v", replaced)
	}

	if ids := values.IDs(); len(ids) != 2 {
		t.Fatalf("stored versions = %v", ids)
	}

	_, err := secrets.Resolve(t.Context(), map[string]any{"value": created.Reference}, secretcap.ResolveContext{
		ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "root-chat",
		SessionID: "root-chat", ToolName: "http_request",
	})
	testutil.FailErr(t, "resolve replaced reference", err)

	usesBody := contractfixture.CallSecrets(t, srv, http.MethodGet, base+"/"+id+"/uses", nil, http.StatusOK)
	var uses wire.ManagedSecretUseList
	testutil.FailErr(t, "decode uses", json.Unmarshal([]byte(usesBody), &uses))
	if len(uses.Uses) != 1 || uses.Uses[0].Outcome != "resolved" || uses.Uses[0].ToolName != "http_request" {
		t.Fatalf("use history = %+v", uses)
	}

	contractfixture.CallSecrets(t, srv, http.MethodDelete, base+"/"+id, nil, http.StatusNoContent)
	listedRevoked := contractfixture.DecodeSecretList(t, contractfixture.CallSecrets(t, srv, http.MethodGet, base, nil, http.StatusOK))
	if len(listedRevoked.Secrets) != 1 || listedRevoked.Secrets[0].State != "revoked" {
		t.Fatalf("revoked state = %v", listedRevoked.Secrets)
	}
	contractfixture.CallSecrets(t, srv, http.MethodPatch, base+"/"+id, map[string]any{"name": "after"}, http.StatusConflict)
	contractfixture.CallSecrets(t, srv, http.MethodPut, base+"/"+id+"/value",
		map[string]any{"secret_value": "sk-entered-lifecycle-000003"}, http.StatusConflict)
}

func TestProjectManagedSecretCreateRefusesAValueWithNoPurpose(t *testing.T) {
	srv, _, _ := contractfixture.NewManagedSecretServer(t)
	body := contractfixture.CallSecrets(t, srv, http.MethodPost,
		"/v1/projects/"+testdbseed.DefaultProjectID+"/secrets", map[string]any{
			"name":         "Unlabelled",
			"purpose":      "",
			"secret_value": contractfixture.EnteredValue,
		}, http.StatusBadRequest)
	if strings.Contains(body, contractfixture.EnteredValue) {
		t.Fatal("refusal echoed the value")
	}
}

func TestProjectManagedSecretAdministrationRefusesAnUnknownCapability(t *testing.T) {
	srv, _, _ := contractfixture.NewManagedSecretServer(t)
	base := "/v1/projects/" + testdbseed.DefaultProjectID + "/secrets/"
	contractfixture.CallSecrets(t, srv, http.MethodPatch, base+uuid.NewString(),
		map[string]any{"name": "ghost"}, http.StatusNotFound)
	contractfixture.CallSecrets(t, srv, http.MethodGet, base+uuid.NewString()+"/uses", nil, http.StatusNotFound)
	contractfixture.CallSecrets(t, srv, http.MethodPatch, base+"not-a-uuid",
		map[string]any{"name": "ghost"}, http.StatusBadRequest)
}

func TestProjectManagedSecretRevealRequiresNativeProofAndAuditsSuccess(t *testing.T) {
	srv, secrets, _ := contractfixture.NewManagedSecretServer(t)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "generate native reveal key", err)
	broker := presence.NewBroker()
	testutil.FailErr(t, "configure native reveal key", broker.Configure(base64.RawURLEncoding.EncodeToString(publicKey)))
	secrets.Reveals.SetPresence(broker)
	base := "/v1/projects/" + testdbseed.DefaultProjectID + "/secrets"
	created := contractfixture.DecodeSecret(t, contractfixture.CallSecrets(t, srv, http.MethodPost, base, map[string]any{
		"operation_id": uuid.NewString(),
		"name":         "Revealable key", "purpose": "exercise native authentication", "secret_value": contractfixture.EnteredValue,
	}, http.StatusCreated))
	id := contractfixture.ReferenceID(t, created.Reference)

	begin := func() wire.ManagedSecretRevealChallenge {
		body := contractfixture.CallSecrets(t, srv, http.MethodPost, base+"/"+id+"/reveal-challenges",
			map[string]any{"window_label": "main"}, http.StatusCreated)
		var challenge wire.ManagedSecretRevealChallenge
		testutil.FailErr(t, "decode reveal challenge", json.Unmarshal([]byte(body), &challenge))
		return challenge
	}
	bad := begin()
	contractfixture.CallSecrets(t, srv, http.MethodPost,
		base+"/"+id+"/reveal-challenges/"+bad.ChallengeID+"/complete",
		map[string]any{"authenticator": string(wire.PresenceAuthenticatorMacOS), "signature": "invalid"},
		http.StatusForbidden)

	challenge := begin()
	message := presence.SigningMessage(challenge.ProofPayload, string(wire.PresenceAuthenticatorMacOS))
	signature := base64.RawURLEncoding.EncodeToString(ed25519.Sign(privateKey, message))
	encoded, err := json.Marshal(wire.CompleteManagedSecretRevealRequest{
		Authenticator: wire.PresenceAuthenticatorMacOS, Signature: signature,
	})
	testutil.FailErr(t, "encode reveal proof", err)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost,
		base+"/"+id+"/reveal-challenges/"+challenge.ChallengeID+"/complete", strings.NewReader(string(encoded))))
	if rec.Code != http.StatusOK {
		t.Fatalf("complete reveal status = %d body=%s", rec.Code, rec.Body.String())
	}
	var revealed wire.ManagedSecretRevealResponse
	testutil.FailErr(t, "decode reveal response", json.Unmarshal(rec.Body.Bytes(), &revealed))
	if revealed.SecretValue != contractfixture.EnteredValue || revealed.Version != 1 || revealed.RemaskAfterMs != 30000 {
		t.Fatalf("reveal response = %+v", revealed)
	}

	listed := contractfixture.DecodeSecretList(t, contractfixture.CallSecrets(t, srv, http.MethodGet, base, nil, http.StatusOK))
	if len(listed.Secrets) == 0 || listed.Secrets[0].RevealCount != 1 || listed.Secrets[0].LastRevealedAt == nil {
		t.Fatalf("reveal audit metadata = %+v", listed.Secrets)
	}
}

// A live value that cannot be read stops the project's model requests. The
// refusal names the secret, the list shows it as unavailable, and what the app
// offers for it works while the value is unreadable.
func TestAnUnreadableSecretStopsRequestsUntilAPersonEndsIt(t *testing.T) {
	const project, chat = testdbseed.DefaultProjectID, "root-chat"
	base := "/v1/projects/" + project + "/secrets"
	entered := func(t *testing.T, srv *hostapi.Server, _ *secretcap.Service) string {
		return contractfixture.DecodeSecret(t, contractfixture.CallSecrets(t, srv, http.MethodPost, base, map[string]any{
			"operation_id": uuid.NewString(), "name": "Registry token", "purpose": "publishes packages", "secret_value": contractfixture.EnteredValue,
		}, http.StatusCreated)).Reference
	}
	jar := func(t *testing.T, _ *hostapi.Server, secrets *secretcap.Service) string {
		req := secretcap.CookieJarRequest{ProjectID: project, ChatSessionID: chat, SessionID: chat, OperationID: "call-1", Name: "registry"}
		cookies, err := secrets.Jars.OpenCookieJar(t.Context(), req)
		testutil.FailErr(t, "open a jar", err)
		cookies.Store.SetCookies(&url.URL{Scheme: "https", Host: "registry.test"}, []*http.Cookie{{Name: "session", Value: "orchard-cookie-value", Path: "/"}})
		meta, err := secrets.Jars.SaveCookieJar(t.Context(), req, cookies)
		testutil.FailErr(t, "save the jar", err)
		return meta.Reference
	}
	revoke := func(t *testing.T, srv *hostapi.Server, id string) {
		contractfixture.CallSecrets(t, srv, http.MethodDelete, base+"/"+id, nil, http.StatusNoContent)
	}
	restore := func(t *testing.T, srv *hostapi.Server, id string) {
		contractfixture.CallSecrets(t, srv, http.MethodPut, base+"/"+id+"/value", map[string]any{"secret_value": "sk-entered-restored-000002"}, http.StatusOK)
	}
	const unknownShape = `{"format":0}`
	const notAJar = `{"format":1,"custody":"host","value":"not a jar"}`
	for name, tc := range map[string]struct {
		create func(*testing.T, *hostapi.Server, *secretcap.Service) string
		stored string
		end    func(*testing.T, *hostapi.Server, string)
	}{
		"value revoked":     {entered, unknownShape, revoke},
		"value restored":    {entered, unknownShape, restore},
		"jar revoked":       {jar, notAJar, revoke},
		"jar entry revoked": {jar, unknownShape, revoke},
	} {
		t.Run(name, func(t *testing.T) {
			srv, secrets, values := contractfixture.NewManagedSecretServer(t)
			id := contractfixture.ReferenceID(t, tc.create(t, srv, secrets))
			matcher, err := secretmatch.BuildMatcher()
			testutil.FailErr(t, "build the matcher", err)
			screen := llm.NewModelSecretScreen(matcher, nil)
			screen.SetManagedSecretEvidence(secrets.ScreeningValues)
			send := func() error {
				_, err := screen.Screen(t.Context(), llm.ScreenDestination{}, modelcall.CompletionRequest{
					Messages: []wire.Message{{Role: wire.MessageRoleUser, Content: "Hello"}},
					Debug:    modelcall.RequestDebug{ProjectID: project, SessionID: chat},
				})
				return err
			}
			testutil.FailErr(t, "send before the damage", send())
			for _, version := range values.IDs() {
				testutil.FailErr(t, "damage the value", values.Set(version, tc.stored))
			}

			listed := contractfixture.DecodeSecretList(t, contractfixture.CallSecrets(t, srv, http.MethodGet, base, nil, http.StatusOK)).Secrets
			if len(listed) != 1 || listed[0].State != secretcap.StateUnavailable {
				t.Fatalf("the list shows %+v", listed)
			}
			var issue *projectroot.CoverageIssue
			if err := send(); !errors.As(err, &issue) || !strings.Contains(err.Error(), listed[0].Name) {
				t.Fatalf("the refusal was %v", err)
			}
			tc.end(t, srv, id)
			testutil.FailErr(t, "send after a person ended it", send())
		})
	}
}
