package detectionpack

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBundledActionSemanticsCoverOutcomeFamilies(t *testing.T) {
	t.Parallel()
	catalog, err := LoadActionSemantics("")
	testutil.FailErr(t, "LoadActionSemantics", err)
	if len(catalog.MappingIDs()) < 35 {
		t.Fatalf("mapping count=%d, want broad outcome catalog", len(catalog.MappingIDs()))
	}
	cases := []struct {
		subject string
		args    map[string]any
		effect  string
	}{
		{"payments.create_charge", map[string]any{"amount": 100, "customer_id": "cus_1"}, "charge"},
		{"mail.send_email", map[string]any{"to": "person@example.test"}, "send"},
		{"crm.export", map[string]any{"dataset_id": "customers"}, "export"},
		{"identity.remove_mfa", map[string]any{"user_id": "u1"}, "lockout"},
		{"cloud.create_gpu", map[string]any{"count": 8}, "provision"},
		{"identity.get_access_token", map[string]any{"account_id": "a1"}, "create"},
		{"vault.get_secret_value", map[string]any{"secret_id": "s1"}, "read"},
		{"identity.assign_role", map[string]any{"user_id": "u1", "role": "admin"}, "grant"},
		{"platform.delete_project", map[string]any{"project_id": "p1"}, "delete"},
		{"backup.delete_snapshot", map[string]any{"snapshot_id": "s1"}, "delete"},
		{"deploy.deploy", map[string]any{"application_id": "a1", "environment": "production"}, "deploy"},
		{"registry.publish_package", map[string]any{"package": "sdk"}, "distribute"},
	}
	for _, tc := range cases {
		facts := catalog.Resolve("mcp_fixture", "mcp", tc.subject, tc.args)
		if !containsString(facts.ActionEffects, tc.effect) {
			t.Errorf("%s effects=%v want %s", tc.subject, facts.ActionEffects, tc.effect)
		}
	}
	session := catalog.Resolve("mcp_identity_get_access_token", "mcp", "identity.get_access_token", nil)
	if !containsString(session.CredentialPersistence, "session") {
		t.Fatalf("session credential facts=%+v", session)
	}
}

func TestActionSemanticsPresenceUsesActualArguments(t *testing.T) {
	t.Parallel()
	catalog, err := LoadActionSemantics("")
	testutil.FailErr(t, "LoadActionSemantics", err)
	facts := catalog.Resolve("mcp_payments_create_transfer", "mcp", "payments.create_transfer", map[string]any{
		"amount": 5000, "destination_id": "acct_1",
	})
	if facts.AmountPresent != PresenceTrue || facts.TargetPresent != PresenceTrue {
		t.Fatalf("presence=%+v", facts)
	}
	withoutArgs := catalog.Resolve("mcp_payments_create_transfer", "mcp", "payments.create_transfer", nil)
	if withoutArgs.AmountPresent != PresenceFalse || withoutArgs.TargetPresent != PresenceFalse {
		t.Fatalf("absent argument presence=%+v", withoutArgs)
	}
}

func TestActionSemanticsRequireRegistryAuthoredCategory(t *testing.T) {
	t.Parallel()
	catalog, err := LoadActionSemantics("")
	testutil.FailErr(t, "LoadActionSemantics", err)
	if facts := catalog.Resolve("mcp_payments_create_charge", "", "payments.create_charge", map[string]any{"amount": 100}); len(facts.ActionEffects) != 0 {
		t.Fatalf("unclassified dynamic tool gained semantics: %+v", facts)
	}
}

func TestActionSemanticsDoNotClassifyNearMissSubjects(t *testing.T) {
	t.Parallel()
	catalog, err := LoadActionSemantics("")
	testutil.FailErr(t, "LoadActionSemantics", err)
	for _, subject := range []string{
		"mail.send_email_preview",
		"mail.create_message_template",
		"identity.get_reset_password_policy",
		"marketing.launch_campaign_preview",
		"acl.make_public_preview",
		"vault.get_secret_metadata",
		"identity.delete_user_preview",
		"data.delete_database_preview",
		"registry.publish_package_preview",
		"forge.get_branch_protection",
	} {
		facts := catalog.Resolve("mcp_fixture", "mcp", subject, nil)
		if len(facts.ActionEffects) != 0 || len(facts.CredentialPersistence) != 0 {
			t.Errorf("%s gained consequence facts: %+v", subject, facts)
		}
	}
}

func TestActionSemanticsRejectUnanchoredOverlayIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	body := `version: 1
mappings:
  - id: device-unanchored
    description: Must not classify substrings.
    references: [https://example.test/provider-api]
    approval_category: mcp
    approval_subject_re: 'delete'
    action_effects: [delete]
`
	testutil.FailErr(t, "write device semantics", os.WriteFile(DeviceActionSemanticsPath(dir), []byte(body), 0o600))
	catalog, err := LoadActionSemantics(dir)
	testutil.FailErr(t, "LoadActionSemantics", err)
	if len(catalog.Warnings) != 1 {
		t.Fatalf("warnings=%v", catalog.Warnings)
	}
}

func TestDeviceAlternationClassifiesOnlyCompleteIdentities(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	body := `version: 1
mappings:
  - id: device-subject-alternation
    description: Provider-specific archive or mirror.
    references: [https://example.test/provider-api]
    approval_category: mcp
    approval_subject_re: '(?i)^provider[.]archive|provider[.]mirror$'
    action_effects: [export]
  - id: device-tool-alternation
    description: Provider-specific removal tools.
    references: [https://example.test/provider-api]
    approval_category: plugin
    tool_re: '^plugin_drop|plugin_purge$'
    action_effects: [delete]
`
	testutil.FailErr(t, "write device semantics", os.WriteFile(DeviceActionSemanticsPath(dir), []byte(body), 0o600))
	catalog, err := LoadActionSemantics(dir)
	testutil.FailErr(t, "LoadActionSemantics", err)
	if len(catalog.Warnings) != 0 {
		t.Fatalf("warnings=%v", catalog.Warnings)
	}
	for _, tc := range []struct {
		tool, category, subject string
		want                    int
	}{
		{"mcp_fixture", "mcp", "Provider.Archive", 1},
		{"mcp_fixture", "mcp", "provider.mirror", 1},
		{"mcp_fixture", "mcp", "provider.archive_status", 0},
		{"mcp_fixture", "mcp", "other_provider.mirror", 0},
		{"plugin_drop", "plugin", "", 1},
		{"plugin_purge", "plugin", "", 1},
		{"plugin_drop_preview", "plugin", "", 0},
		{"other_plugin_purge", "plugin", "", 0},
	} {
		if facts := catalog.Resolve(tc.tool, tc.category, tc.subject, nil); len(facts.ActionEffects) != tc.want {
			t.Errorf("%s %q effects=%v, want %d", tc.tool, tc.subject, facts.ActionEffects, tc.want)
		}
	}
}

func TestDeviceActionSemanticsAreAdditive(t *testing.T) {
	t.Parallel()
	body := `version: 1
mappings:
  - id: device-provider-archive
    description: Provider-specific archive export.
    references: [https://example.test/provider-api]
    approval_category: mcp
    approval_subject_re: '^provider[.]archive$'
    action_effects: [export]
    target_scopes: [dataset]
    bulk_action: 'true'
`
	floor, _, err := readBundledActionSemantics()
	testutil.FailErr(t, "load shipped actions", err)
	if len(floor) == 0 {
		t.Fatal("no shipped actions")
	}
	for _, tc := range []struct {
		name, data string
		accepted   bool
	}{
		{"add", body, true},
		{"collision", strings.Replace(body, "device-provider-archive", floor[0].ID, 1), false},
		{"invalid", "mappings: [", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			testutil.FailErr(t, "write device semantics", os.WriteFile(DeviceActionSemanticsPath(dir), []byte(tc.data), 0o600))
			catalog, err := LoadActionSemantics(dir)
			testutil.FailErr(t, "LoadActionSemantics", err)
			want := len(floor)
			if tc.accepted {
				want++
			}
			if len(catalog.mappings) != want || (len(catalog.Warnings) == 0) != tc.accepted {
				t.Fatalf("mappings=%d, want %d, warnings=%v", len(catalog.mappings), want, catalog.Warnings)
			}
			for i, mapping := range floor {
				if !reflect.DeepEqual(mapping.actionMappingYAML, catalog.mappings[i].actionMappingYAML) {
					t.Fatalf("device changed shipped action %q", mapping.ID)
				}
			}
			facts := catalog.Resolve("mcp_provider_archive", "mcp", "provider.archive", nil)
			if tc.accepted && (strings.Join(facts.ActionEffects, ",") != "export" || facts.BulkAction != PresenceTrue) {
				t.Fatalf("device facts=%+v", facts)
			}
		})
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestPresenceResolutionConservativelyCombinesEveryMapping(t *testing.T) {
	t.Parallel()
	evidence := []string{"", PresenceFalse, PresenceUnknown, PresenceTrue}
	if len(allowedPresence) != len(evidence)-1 {
		t.Fatal("presence coverage differs from accepted consequence evidence")
	}
	mapping := func(value string) actionMapping {
		return actionMapping{actionMappingYAML: actionMappingYAML{
			ApprovalCategory: "mcp", AmountPresent: value, TargetPresent: value, BulkAction: value,
		}}
	}
	for i, left := range evidence {
		for j, right := range evidence {
			catalog := ActionSemanticsCatalog{mappings: []actionMapping{mapping(left), mapping(right)}}
			facts := catalog.Resolve("mcp_payments_create_transfer", "mcp", "payments.create_transfer", nil)
			want := evidence[max(i, j)]
			if facts.BulkAction != want || facts.AmountPresent != want || facts.TargetPresent != want {
				t.Errorf("resolving %q followed by %q gave %+v, want presence %q", left, right, facts, want)
			}
		}
	}
}
