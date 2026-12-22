package commands

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type secretUseTestResult struct {
	outcomes      []programOutcome
	childCount    int
	useCount      int
	seen          []string
	toolText      []string
	cards         []string
	sentinelLeaks bool
	reference     string
	url           string
}

func startSecretUseRecorder(t *testing.T, run *secretSinkRun) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if rest, ok := strings.CutPrefix(auth, "Basic "); ok {
			if raw, err := base64.StdEncoding.DecodeString(rest); err == nil {
				auth = "Basic(decoded) " + string(raw)
			}
		}
		mu.Lock()
		seen = append(seen, auth)
		mu.Unlock()
		_, _ = io.WriteString(w, "ok\n")
	}))
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	testutil.FailErr(t, "parse recorder url", err)
	port, err := strconv.ParseUint(parsed.Port(), 10, 16)
	testutil.FailErr(t, "parse recorder port", err)
	if !grantLoopbackConnect(run.h, run.session, []uint16{uint16(port)}, "secret-use-recorder") {
		t.Fatal("loopback grant failed")
	}
	return server.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func runSecretUseSteps(t *testing.T, build func(ref, target string) []wiring.CitableStep) secretUseTestResult {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	return runSecretUseStepsWithRun(t, run, sess, build)
}

func runSecretUseStepsWithRun(t *testing.T, run *secretSinkRun, sess *wire.Session, build func(ref, target string) []wiring.CitableStep) secretUseTestResult {
	t.Helper()
	ref := run.generatedReference(t, sess, secretcap.ScopeChat)
	target, seen := startSecretUseRecorder(t, run)
	run.script.Steps = build(ref, target)

	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "secret-use-test")
		done <- err
	}()
	owner := run.h.OwnerCtx(t, t.Context())
	kind := wire.CheckpointKindToolApproval
	res := secretUseTestResult{reference: ref, url: target}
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
	rows, err := run.h.DB.QueryContext(t.Context(), `SELECT p.state, p.stop_code FROM invocation_programs p JOIN invocation_receipts r ON r.id = p.parent_receipt_id WHERE r.session_id = ? ORDER BY p.rowid`, run.session)
	testutil.FailErr(t, "query programs", err)
	defer rows.Close()
	for rows.Next() {
		var outcome programOutcome
		testutil.FailErr(t, "scan program", rows.Scan(&outcome.state, &outcome.stopCode))
		res.outcomes = append(res.outcomes, outcome)
	}
	testutil.FailErr(t, "read programs", rows.Err())
	testutil.FailErr(t, "count children", run.h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM invocation_program_executions c JOIN invocation_programs p ON p.id = c.program_id JOIN invocation_receipts r ON r.id = p.parent_receipt_id WHERE r.session_id = ?`, run.session).Scan(&res.childCount))
	testutil.FailErr(t, "count secret uses", run.h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM managed_secret_uses WHERE session_id = ?`, run.session).Scan(&res.useCount))
	res.seen = seen()
	return res
}

func secretURIForRef(ref string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(ref, "{{paintedwolf-secret:"), "}}")
	return "paintedwolf-secret://" + id
}

func TestSecretUseDeclaration_CallLevelValidation(t *testing.T) {
	t.Run("incident_entry_58_and_62_reference_in_services_refused_uniformly", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cmd  func(ref, target string) string
		}{
			{"curl_alone_entry_58", func(ref, target string) string {
				return "curl -s -u admin:" + ref + " " + target + "/"
			}},
			{"realpath_then_curl_entry_62", func(ref, target string) string {
				return "SCRATCH=$(realpath \"$scratch\") && curl -s -u admin:" + ref + " " + target + "/"
			}},
			{"pipeline_with_curl", func(ref, target string) string {
				return "curl -s -u admin:" + ref + " " + target + "/ | cat"
			}},
			{"external_process", func(ref, _ string) string {
				return "TOKEN='" + ref + "' /bin/sh -c 'exit 0'"
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
					return []wiring.CitableStep{{
						Tool: "command",
						Args: map[string]any{
							"command":    tc.cmd(ref, target),
							"secret_use": map[string]any{"services": []any{ref}},
						},
					}}
				})
				if len(res.outcomes) != 0 || res.childCount != 0 || len(res.seen) != 0 || res.useCount != 0 || len(res.cards) != 0 {
					t.Fatalf("expected pure call-level refusal: outcomes=%+v children=%d seen=%d uses=%d cards=%d",
						res.outcomes, res.childCount, len(res.seen), res.useCount, len(res.cards))
				}
				if res.sentinelLeaks {
					t.Fatal("secret value leaked into transcript")
				}
				if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_SERVICE_INVALID") || !strings.Contains(res.toolText[0], "secret_use.services[0]") {
					t.Fatalf("expected SECRET_USE_SERVICE_INVALID naming secret_use.services[0], got %q", res.toolText)
				}
				if strings.Contains(res.toolText[0], "realpath") {
					t.Fatalf("refusal must not blame realpath: %q", res.toolText[0])
				}
			})
		}
	})

	t.Run("non_origin_service_entries_refused_by_field", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			service func(ref string) string
		}{
			{"secret_uri_entry_114", secretURIForRef},
			{"bare_host_port", func(string) string { return "localhost:3000" }},
			{"embedded_credentials", func(string) string { return "http://user:pw@127.0.0.1:3000" }},
			{"path_suffix", func(string) string { return "http://127.0.0.1:3000/api" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
					return []wiring.CitableStep{{
						Tool: "command",
						Args: map[string]any{
							"command":    "curl -s -u admin:" + ref + " " + target + "/",
							"secret_use": map[string]any{"services": []any{tc.service(ref)}},
						},
					}}
				})
				if len(res.outcomes) != 0 || res.childCount != 0 || len(res.seen) != 0 || res.useCount != 0 {
					t.Fatalf("expected pure refusal: outcomes=%+v children=%d seen=%d uses=%d",
						res.outcomes, res.childCount, len(res.seen), res.useCount)
				}
				if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_SERVICE_INVALID") || !strings.Contains(res.toolText[0], "secret_use.services[0]") {
					t.Fatalf("expected SECRET_USE_SERVICE_INVALID naming secret_use.services[0], got %q", res.toolText)
				}
			})
		}
	})

	t.Run("precedence_reference_only_in_services_gives_without_reference", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{
					"command":    "/bin/sh -c 'exit 0'",
					"secret_use": map[string]any{"services": []any{ref}},
				},
			}}
		})
		if len(res.outcomes) != 0 || res.childCount != 0 || len(res.seen) != 0 || res.useCount != 0 {
			t.Fatalf("expected pure refusal: outcomes=%+v children=%d seen=%d uses=%d",
				res.outcomes, res.childCount, len(res.seen), res.useCount)
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_WITHOUT_REFERENCE") {
			t.Fatalf("expected SECRET_USE_WITHOUT_REFERENCE, got %q", res.toolText)
		}
	})

	t.Run("valid_origin_with_realpath_and_curl_delivers_once_and_recovers_after_refusal", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
			return []wiring.CitableStep{
				{
					Tool: "command",
					Args: map[string]any{
						"command":    "SCRATCH=$(realpath \"$scratch\") && curl -s -u admin:" + ref + " " + target + "/",
						"secret_use": map[string]any{"services": []any{ref}},
					},
				},
				{
					Tool: "command",
					Args: map[string]any{
						"command":    "SCRATCH=$(realpath \"$scratch\") && curl -s -u admin:" + ref + " " + target + "/",
						"secret_use": map[string]any{"services": []any{target}},
					},
				},
			}
		})
		if len(res.seen) != 1 || res.seen[0] != "Basic(decoded) admin:"+sinkSentinel {
			t.Fatalf("expected 1 authenticated delivery after recovery, got %q", res.seen)
		}
		if res.useCount != 1 {
			t.Fatalf("expected 1 recorded use, got %d", res.useCount)
		}
		if res.sentinelLeaks {
			t.Fatal("secret value leaked into transcript")
		}
	})

	t.Run("mixed_program_harmless_native_and_secret_external_process_preserves_review", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{
					"command":    "SCRATCH=$(realpath \"$scratch\") && TOKEN='" + ref + "' /bin/sh -c 'exit 0'",
					"secret_use": map[string]any{"services": []any{target}},
				},
			}}
		})
		if len(res.outcomes) != 1 || res.outcomes[0].state != "completed" {
			t.Fatalf("expected mixed program to complete, got outcomes=%+v toolText=%q", res.outcomes, res.toolText)
		}
		if res.useCount != 1 {
			t.Fatalf("expected 1 recorded secret use for external process, got %d", res.useCount)
		}
		if res.sentinelLeaks {
			t.Fatal("secret value leaked into transcript")
		}
	})

	t.Run("verify_entry_refuses_invalid_service_by_field", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "verify",
				Args: map[string]any{
					"command":    "curl -s -u admin:" + ref + " " + target + "/",
					"secret_use": map[string]any{"services": []any{ref}},
				},
			}}
		})
		if len(res.outcomes) != 0 || res.childCount != 0 || len(res.seen) != 0 || res.useCount != 0 || len(res.cards) != 0 {
			t.Fatalf("expected pure verify refusal: outcomes=%+v children=%d seen=%d uses=%d cards=%d",
				res.outcomes, res.childCount, len(res.seen), res.useCount, len(res.cards))
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_SERVICE_INVALID") || !strings.Contains(res.toolText[0], "secret_use.services[0]") {
			t.Fatalf("expected SECRET_USE_SERVICE_INVALID naming secret_use.services[0], got %q", res.toolText)
		}
	})

	t.Run("terminal_send_refuses_invalid_service_by_field", func(t *testing.T) {
		run, sess := newSecretSinkRun(t)
		bg := run.h.Sessions.Manager.Processes.Background
		handle, err := bg.Terminal.StartPTY(t.Context(), run.session, run.session, sess.ProjectID, hostcmd.Request{
			ProjectDir: run.dir,
			Launch:     lycexec.HostLaunch("secret-use live terminal"),
			Stages:     []lycexec.Stage{{Name: "/bin/sh", Args: []string{"-c", "exec cat"}}},
		}, hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
		testutil.FailErr(t, "start live terminal", err)
		t.Cleanup(func() { _, _ = bg.Terminal.ClosePTY(run.session, handle) })
		res := runSecretUseStepsWithRun(t, run, sess, func(ref, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "terminal_send",
				Args: map[string]any{
					"id":         handle,
					"input":      ref,
					"secret_use": map[string]any{"services": []any{ref}},
				},
			}}
		})
		if bg.CountLivePTYs(run.session) != 1 {
			t.Fatalf("expected controlled PTY to stay live through rejection, got %d live", bg.CountLivePTYs(run.session))
		}
		if len(res.cards) != 0 || res.useCount != 0 {
			t.Fatalf("expected pure terminal_send refusal: cards=%q uses=%d", res.cards, res.useCount)
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_SERVICE_INVALID") || !strings.Contains(res.toolText[0], "secret_use.services[0]") {
			t.Fatalf("expected SECRET_USE_SERVICE_INVALID naming secret_use.services[0], got %q", res.toolText)
		}
	})

	t.Run("terminal_open_refuses_invalid_service_by_field", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			service func(ref string) string
		}{
			{"reference_token", func(ref string) string { return ref }},
			{"secret_uri", secretURIForRef},
			{"bare_host_port", func(string) string { return "localhost:3000" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runSecretUseSteps(t, func(ref, _ string) []wiring.CitableStep {
					return []wiring.CitableStep{{
						Tool: "terminal_open",
						Args: map[string]any{
							"command":    "/bin/sh -c 'exit 0'",
							"env":        map[string]any{"TOKEN": ref},
							"secret_use": map[string]any{"services": []any{tc.service(ref)}},
						},
					}}
				})
				if len(res.cards) != 0 || res.useCount != 0 {
					t.Fatalf("expected pure refusal: cards=%d uses=%d", len(res.cards), res.useCount)
				}
				if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_USE_SERVICE_INVALID") || !strings.Contains(res.toolText[0], "secret_use.services[0]") {
					t.Fatalf("expected SECRET_USE_SERVICE_INVALID naming secret_use.services[0], got %q", res.toolText)
				}
			})
		}
	})
}
