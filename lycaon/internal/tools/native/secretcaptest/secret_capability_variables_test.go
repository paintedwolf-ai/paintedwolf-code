package secretcaptest

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func execSecretTool(t *testing.T, reg *tools.DefaultRegistry, name string, args map[string]any, tctx tools.ToolContext) (string, error) {
	t.Helper()
	def, ok := reg.Definition(name)
	if !ok {
		t.Fatalf("missing tool %q", name)
	}
	return def.Handler(t.Context(), args, tctx)
}

func TestSecretRevokeByVariableAndValidationErrors(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "root-chat", testdbseed.DefaultProjectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "test managed secret",
	}, func(id string) bool { _, err := uuid.Parse(id); return err == nil })
	service := secretcap.NewWithStore(database, values, nil)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register secret tools", native.RegisterSecretCapabilityTools(reg, service))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:  testdbseed.DefaultProjectID,
			SessionID:  "root-chat",
			ToolCallID: "gen-var-1",
		},
	}

	// Invalid variable type in generateSecret.
	_, err := execSecretTool(t, reg, native.SecretGenerateTool, map[string]any{"name": "Key", "variable": 123}, tctx)
	if err == nil {
		t.Fatal("expected error for non-string variable")
	}

	// Reserved variable name -> SECRET_VARIABLE_INVALID with holder.
	_, err = execSecretTool(t, reg, native.SecretGenerateTool, map[string]any{"name": "Key", "variable": "PATH"}, tctx)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SecretVariableInvalid {
		t.Fatalf("reserved variable err = %v, want SECRET_VARIABLE_INVALID", err)
	}

	// Generate valid secret with explicit variable.
	out, err := execSecretTool(t, reg, native.SecretGenerateTool, map[string]any{
		"name":     "Admin Password",
		"variable": "ADMIN_PASSWORD",
	}, tctx)
	testutil.FailErr(t, "generate valid secret", err)
	var genResp struct {
		Variable string `json:"variable"`
	}
	testutil.FailErr(t, "decode generate response", json.Unmarshal([]byte(out), &genResp))
	if genResp.Variable != "ADMIN_PASSWORD" {
		t.Fatalf("variable = %q, want ADMIN_PASSWORD", genResp.Variable)
	}

	// Revoke with neither reference nor variable -> TOOL_ARGS_INVALID.
	_, err = execSecretTool(t, reg, native.SecretRevokeTool, map[string]any{}, tctx)
	if !errors.As(err, &reject) || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("empty revoke err = %v, want TOOL_ARGS_INVALID", err)
	}

	// Revoke with unset variable -> SECRET_VARIABLE_UNSET with live variable names.
	_, err = execSecretTool(t, reg, native.SecretRevokeTool, map[string]any{"variable": "MISSING_VAR"}, tctx)
	if !errors.As(err, &reject) || reject.Code != policycode.SecretVariableUnset {
		t.Fatalf("unset revoke err = %v, want SECRET_VARIABLE_UNSET", err)
	}

	// Revoke by live variable -> succeeds.
	revOut, err := execSecretTool(t, reg, native.SecretRevokeTool, map[string]any{"variable": "ADMIN_PASSWORD"}, tctx)
	testutil.FailErr(t, "revoke by variable", err)
	if !strings.Contains(revOut, `"revoked":true`) || !strings.Contains(revOut, `"ADMIN_PASSWORD"`) {
		t.Fatalf("revoke output = %q", revOut)
	}
}
