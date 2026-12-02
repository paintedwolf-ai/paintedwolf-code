package commands

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestSecretUnsetCredential_Card04(t *testing.T) {
	t.Run("incident_entry_78_unset_variable_in_curl_u_lists_chat_variables", func(t *testing.T) {
		res, _ := runWithCreatedSecret(t, "Grafana admin password", "", secretcap.ScopeProject, func(_ secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": `curl -s -u admin:"$GRAFANA_PASS" ` + target + "/"},
			}}
		})
		if len(res.seen) != 0 || res.useCount != 0 {
			t.Fatalf("expected 0 requests for unset credential, got seen=%d uses=%d", len(res.seen), res.useCount)
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_VARIABLE_UNSET") {
			t.Fatalf("expected SECRET_VARIABLE_UNSET, got %q", res.toolText)
		}
		if !strings.Contains(res.toolText[0], "GRAFANA_PASS") || !strings.Contains(res.toolText[0], "GRAFANA_ADMIN_PASSWORD") {
			t.Fatalf("expected unset name and bound alternative GRAFANA_ADMIN_PASSWORD, got %q", res.toolText[0])
		}
	})

	t.Run("incident_entry_104_prefix_assignment_unseen_refused_and_two_statements_succeeds", func(t *testing.T) {
		res, _ := runWithCreatedSecret(t, "Grafana admin password", "OTHER_SECRET", secretcap.ScopeChat, func(meta secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{
				{
					Tool: "command",
					Args: map[string]any{"command": "GRAFANA_PASS='" + meta.Reference + `' curl -s -u admin:"$GRAFANA_PASS" ` + target + "/"},
				},
				{
					Tool: "command",
					Args: map[string]any{"command": "GRAFANA_PASS='" + meta.Reference + `'; curl -s -u admin:"$GRAFANA_PASS" ` + target + "/"},
				},
			}
		})
		if len(res.toolText) != 2 || !strings.Contains(res.toolText[0], "SECRET_VARIABLE_UNSET") || !strings.Contains(res.toolText[0], "prefix assignment") {
			t.Fatalf("expected prefix assignment SECRET_VARIABLE_UNSET on first call, got %q", res.toolText)
		}
		if len(res.seen) != 1 || res.seen[0] != "Basic(decoded) admin:"+sinkSentinel {
			t.Fatalf("expected 1 delivery from two-statement form, got %q", res.seen)
		}
	})

	t.Run("header_and_external_env_unset_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cmd  func(target string) string
		}{
			{"curl_header", func(target string) string { return `curl -s -H "Authorization: Bearer $NOPE" ` + target + "/" }},
			{"external_env", func(_ string) string { return `TOKEN="$NOPE" /bin/sh -c 'exit 0'` }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, _ := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
					return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": tc.cmd(target)}}}
				})
				if len(res.seen) != 0 || res.useCount != 0 {
					t.Fatalf("expected 0 requests, got seen=%d uses=%d", len(res.seen), res.useCount)
				}
				if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_VARIABLE_UNSET") {
					t.Fatalf("expected SECRET_VARIABLE_UNSET, got %q", res.toolText)
				}
			})
		}
	})

	t.Run("non_credential_unset_and_explicit_empty_string_allowed", func(t *testing.T) {
		res, _ := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{
				{Tool: "command", Args: map[string]any{"command": `echo "$UNSET"`}},
				{Tool: "command", Args: map[string]any{"command": `curl -s "` + target + `/$UNSET"`}},
				{Tool: "command", Args: map[string]any{"command": `P=""; curl -s -u "admin:$P" ` + target + "/"}},
			}
		})
		if len(res.seen) != 2 {
			t.Fatalf("expected 2 requests (URL unset + explicit empty P), got %d (%q)", len(res.seen), res.seen)
		}
		if res.seen[1] != "Basic(decoded) admin:" {
			t.Fatalf("explicit empty password = %q, want Basic(decoded) admin:", res.seen[1])
		}
	})
}
