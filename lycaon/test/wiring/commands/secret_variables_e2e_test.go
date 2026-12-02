package commands

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func runWithCreatedSecret(t *testing.T, name, variable, scope string, build func(meta secretcap.Metadata, target string, run *secretSinkRun) []wiring.CitableStep) (secretUseTestResult, secretcap.Metadata) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		ProjectID:     sess.ProjectID,
		ChatSessionID: sess.ID,
		SessionID:     sess.ID,
		OperationID:   "seed-secret-var-" + name + "-" + variable,
		Name:          name,
		Variable:      variable,
		Purpose:       "secret variables qualification",
		Scope:         scope,
		Origin:        secretcap.OriginGenerated,
		Format:        secretcap.FormatBase64URL,
		EntropyBits:   256,
		Value:         sinkSentinel,
	})
	testutil.FailErr(t, "seed secret variable", err)
	target, seen := startSecretUseRecorder(t, run)
	run.script.Steps = build(put.Metadata, target, run)
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "secret-variables-test")
		done <- err
	}()
	owner := run.h.OwnerCtx(t, t.Context())
	kind := wire.CheckpointKindToolApproval
	res := secretUseTestResult{reference: put.Metadata.Reference, url: target}
	deadline := time.Now().Add(90 * time.Second)
	for finished := false; !finished; {
		if time.Now().After(deadline) {
			t.Fatalf("turn did not finish; cards=%q", res.cards)
		}
		select {
		case err := <-done:
			testutil.FailErr(t, "prompt", err)
			finished = true
			continue
		default:
		}
		pending, err := run.h.Sessions.Checkpoints.ListPending(t.Context(), run.session, &kind)
		if err != nil || len(pending) == 0 {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		card := pending[0]
		res.cards = append(res.cards, card.ToolApproval.ToolCallID)
		_, err = run.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(owner, run.session, card.ID, card.ToolApproval.Plan.RecommendedOptionID)
		testutil.FailErr(t, "approve card", err)
	}

	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "transcript", err)
	for _, m := range messages {
		if strings.Contains(m.Content, sinkSentinel) {
			res.sentinelLeaks = true
		}
		if m.Role == wire.MessageRoleTool {
			res.toolText = append(res.toolText, m.Content)
		}
	}
	testutil.FailErr(t, "count secret uses", run.h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM managed_secret_uses WHERE session_id = ?`, run.session).Scan(&res.useCount))
	res.seen = seen()
	return res, put.Metadata
}

func TestSecretVariables_Card03(t *testing.T) {
	t.Run("explicit_variable_delivers_through_curl_basic_header_and_copy", func(t *testing.T) {
		res, meta := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(meta secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{
				{Tool: "command", Args: map[string]any{"command": `curl -s -u admin:"$GRAFANA_PASS" ` + target + "/"}},
				{Tool: "command", Args: map[string]any{"command": `Y="admin:$GRAFANA_PASS"; curl -s -u "$Y" ` + target + "/"}},
				{Tool: "command", Args: map[string]any{"command": `IFS=:-; curl -s -u admin:$GRAFANA_PASS ` + target + "/"}},
				{Tool: "command", Args: map[string]any{"command": `curl -s -H "Authorization: Bearer $GRAFANA_PASS" ` + target + "/"}},
			}
		})
		if meta.Variable != "GRAFANA_PASS" {
			t.Fatalf("meta.Variable = %q, want GRAFANA_PASS", meta.Variable)
		}
		if len(res.seen) != 4 {
			t.Fatalf("expected 4 authenticated deliveries, got %d (%q); toolText=%q", len(res.seen), res.seen, res.toolText)
		}
		if res.seen[0] != "Basic(decoded) admin:"+sinkSentinel ||
			res.seen[1] != "Basic(decoded) admin:"+sinkSentinel ||
			res.seen[2] != "Basic(decoded) admin:"+sinkSentinel ||
			res.seen[3] != "Bearer "+sinkSentinel {
			t.Fatalf("unexpected deliveries: %q", res.seen)
		}
		if res.useCount != 4 {
			t.Fatalf("expected 4 recorded uses, got %d", res.useCount)
		}
		if res.sentinelLeaks {
			t.Fatal("secret value leaked into transcript")
		}
	})

	t.Run("derived_variable_delivers_when_variable_omitted", func(t *testing.T) {
		res, meta := runWithCreatedSecret(t, "Grafana admin password", "", secretcap.ScopeProject, func(_ secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{
				{Tool: "command", Args: map[string]any{"command": `curl -s -u admin:"$GRAFANA_ADMIN_PASSWORD" ` + target + "/"}},
			}
		})
		if meta.Variable != "GRAFANA_ADMIN_PASSWORD" {
			t.Fatalf("derived meta.Variable = %q, want GRAFANA_ADMIN_PASSWORD", meta.Variable)
		}
		if len(res.seen) != 1 || res.seen[0] != "Basic(decoded) admin:"+sinkSentinel {
			t.Fatalf("expected 1 delivery via derived name, got %q", res.seen)
		}
		if res.useCount != 1 || res.sentinelLeaks {
			t.Fatalf("uses=%d leaks=%v", res.useCount, res.sentinelLeaks)
		}
	})

	t.Run("opacity_refuses_compute_and_allows_setness", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cmd  string
		}{
			{"length", `echo "${#GRAFANA_PASS}"`},
			{"slice", `echo "${GRAFANA_PASS:0:4}"`},
			{"pattern", `echo "${GRAFANA_PASS%:*}"`},
			{"case", `echo "${GRAFANA_PASS^^}"`},
			{"compare", `[[ "$GRAFANA_PASS" == *secret* ]] && echo yes`},
			{"case_stmt", `case "$GRAFANA_PASS" in *) echo yes;; esac`},
			{"arithmetic", `echo "$((GRAFANA_PASS + 1))"`},
			{"read_herestring", `read -r a b <<< "$GRAFANA_PASS"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, _ := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, _ string, _ *secretSinkRun) []wiring.CitableStep {
					return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": tc.cmd}}}
				})
				if len(res.seen) != 0 || res.useCount != 0 || res.sentinelLeaks {
					t.Fatalf("expected pure opacity refusal: seen=%d uses=%d leaks=%v", len(res.seen), res.useCount, res.sentinelLeaks)
				}
				if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_VALUE_OPAQUE") {
					t.Fatalf("%s: expected SECRET_VALUE_OPAQUE, got %q", tc.name, res.toolText)
				}
			})
		}

		// Set-ness tests are allowed and reveal nothing about the value.
		res, _ := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, _ string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": `[ -n "$GRAFANA_PASS" ] && echo "${GRAFANA_PASS:+bound}"`}}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "bound") || res.sentinelLeaks {
			t.Fatalf("set-ness check failed: %q", res.toolText)
		}
	})

	t.Run("unexported_by_default_invisible_to_child_shell", func(t *testing.T) {
		res, _ := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, _ string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": `/bin/sh -c 'printf "V=%s" "${GRAFANA_PASS-UNSET}"'`}}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "V=UNSET") || res.sentinelLeaks {
			t.Fatalf("expected unexported secret to be UNSET in child shell, got %q", res.toolText)
		}
	})

	t.Run("secret_use_precedence_with_bound_variable", func(t *testing.T) {
		res, meta := runWithCreatedSecret(t, "Grafana admin password", "GRAFANA_PASS", secretcap.ScopeChat, func(meta secretcap.Metadata, target string, _ *secretSinkRun) []wiring.CitableStep {
			return []wiring.CitableStep{
				{Tool: "command", Args: map[string]any{
					"command":    `curl -s -u admin:"$GRAFANA_PASS" ` + target + "/",
					"secret_use": map[string]any{"services": []any{meta.Reference}},
				}},
			}
		})
		if len(res.seen) != 0 || res.useCount != 0 {
			t.Fatalf("expected pure refusal, seen=%d uses=%d", len(res.seen), res.useCount)
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_SERVICE_INVALID") || !strings.Contains(res.toolText[0], "secret_use.services[0]") {
			t.Fatalf("expected SECRET_USE_SERVICE_INVALID with bound variable, got %q", res.toolText)
		}
		_ = meta
	})
}
