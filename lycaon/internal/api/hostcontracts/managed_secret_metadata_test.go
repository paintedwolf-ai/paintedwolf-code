package hostcontracts

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestManagedSecretResponsesKeepTheMetadataContract(t *testing.T) {
	srv, service, _ := contractfixture.NewManagedSecretServer(t)
	const project = testdbseed.DefaultProjectID
	base := "/v1/projects/" + project + "/secrets"
	const first, next = "fixture-initial-value-83df", "fixture-second-longer-value-d47c"
	decode := func(body string, destination any) {
		t.Helper()
		if strings.Contains(body, first) || strings.Contains(body, next) {
			t.Fatal("metadata response included fixture input")
		}
		decoder := json.NewDecoder(strings.NewReader(body))
		decoder.DisallowUnknownFields()
		testutil.FailErr(t, "decode metadata contract", decoder.Decode(destination))
	}
	var created wire.ManagedSecret
	decode(contractfixture.CallSecrets(t, srv, http.MethodPost, base, map[string]any{"name": "Registry", "purpose": "test fixture", "operation_id": uuid.NewString(), "secret_value": first}, http.StatusCreated), &created)
	target := base + "/" + contractfixture.ReferenceID(t, created.Reference) + "/value"
	var previous []string
	for i, value := range []string{first, next} {
		body := contractfixture.CallSecrets(t, srv, http.MethodPut, target, map[string]any{"secret_value": value}, http.StatusOK)
		var updated wire.ManagedSecret
		decode(body, &updated)
		if updated.Reference != created.Reference || updated.Version != int64(i+2) {
			t.Fatal("rotation changed identity or did not advance the version")
		}
		var fields map[string]json.RawMessage
		testutil.FailErr(t, "read field names", json.Unmarshal([]byte(body), &fields))
		keys := slices.Sorted(maps.Keys(fields))
		if i > 0 && !slices.Equal(previous, keys) {
			t.Fatalf("rotation response fields changed: %v, %v", previous, keys)
		}
		previous = keys
		var listed wire.ManagedSecretList
		decode(contractfixture.CallSecrets(t, srv, http.MethodGet, base, nil, http.StatusOK), &listed)
		if len(listed.Secrets) != 1 || listed.Secrets[0].Reference != created.Reference || listed.Secrets[0].Version != updated.Version {
			t.Fatal("list disagrees with rotation response")
		}
		item, err := service.Describe(t.Context(), project, "root-chat", created.Reference)
		testutil.FailErr(t, "get capability metadata", err)
		payload, err := json.Marshal(item)
		testutil.FailErr(t, "encode capability metadata", err)
		var got wire.ManagedSecret
		decode(string(payload), &got)
		if got.Reference != updated.Reference || got.Version != updated.Version {
			t.Fatal("get disagrees with rotation response")
		}
	}
}
