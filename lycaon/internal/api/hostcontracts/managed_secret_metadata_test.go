package hostcontracts

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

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
		// A typed decode alone treats a missing count and an explicit zero alike.
		canonical, err := json.Marshal(destination)
		testutil.FailErr(t, "encode typed response", err)
		var sent, typed map[string]any
		testutil.FailErr(t, "read response fields", json.Unmarshal([]byte(body), &sent))
		testutil.FailErr(t, "read typed fields", json.Unmarshal(canonical, &typed))
		if !reflect.DeepEqual(sent, typed) {
			t.Fatal("response field presence differs from the wire contract")
		}
	}
	var created wire.ManagedSecret
	decode(contractfixture.CallSecrets(t, srv, http.MethodPost, base, map[string]any{"name": "Registry", "purpose": "test fixture", "operation_id": uuid.NewString(), "secret_value": first}, http.StatusCreated), &created)
	if _, err := time.Parse(time.RFC3339Nano, created.CreatedAt); err != nil {
		t.Fatal("invalid creation time")
	}
	expected := wire.ManagedSecret{
		Reference: created.Reference, CreatedAt: created.CreatedAt, Name: "Registry",
		Variable: "REGISTRY", Purpose: "test fixture", Scope: "project", Origin: "settings_entered",
		Custody: "person", State: "active", Version: 1,
	}
	if !reflect.DeepEqual(created, expected) {
		t.Fatal("unexpected creation metadata")
	}
	target := base + "/" + contractfixture.ReferenceID(t, created.Reference) + "/value"
	for _, value := range []string{first, next} {
		body := contractfixture.CallSecrets(t, srv, http.MethodPut, target, map[string]any{"secret_value": value}, http.StatusOK)
		var updated wire.ManagedSecret
		decode(body, &updated)
		if updated.ValueReplacedAt == nil {
			t.Fatal("rotation did not record its timestamp")
		}
		if _, err := time.Parse(time.RFC3339Nano, *updated.ValueReplacedAt); err != nil {
			t.Fatal("invalid replacement time")
		}
		expected.Version++
		expected.ValueReplacedAt = updated.ValueReplacedAt
		if !reflect.DeepEqual(updated, expected) {
			t.Fatal("unexpected rotation metadata")
		}
		var listed wire.ManagedSecretList
		decode(contractfixture.CallSecrets(t, srv, http.MethodGet, base, nil, http.StatusOK), &listed)
		if len(listed.Secrets) != 1 || !reflect.DeepEqual(listed.Secrets[0], expected) {
			t.Fatal("list disagrees with rotation response")
		}
		item, err := service.Describe(t.Context(), project, "root-chat", created.Reference)
		testutil.FailErr(t, "get capability metadata", err)
		payload, err := json.Marshal(item)
		testutil.FailErr(t, "encode capability metadata", err)
		var got wire.ManagedSecret
		decode(string(payload), &got)
		if !reflect.DeepEqual(got, expected) {
			t.Fatal("get disagrees with rotation response")
		}
	}
}
