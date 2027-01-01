package commands

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func configuredPythonClause(t *testing.T, key string) string {
	t.Helper()
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(extpacks.Active())
	testutil.FailErr(t, "load active tool schema manifest", err)
	python, ok := schemas.ToolMeta("python")
	if !ok {
		t.Fatal("active tool schema manifest lacks python tool metadata")
	}
	clause := strings.TrimSpace(python.DescriptionEffects[key])
	if clause == "" {
		t.Fatalf("active tool schema manifest lacks %s clause", key)
	}
	return clause
}

func TestPythonSecretCoordinatorManagedRequestGuidance(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	secretClause := configuredPythonClause(t, toolschema.PythonSecretClause)
	_, err := putPythonVariable(t, run, sess, "dashboard credential", "DASHBOARD_TOKEN", secretcap.ScopeChat)
	testutil.FailErr(t, "bind coordinator credential", err)
	target, received := startSecretUseRecorder(t, run)
	code := fmt.Sprintf("import os, requests\nr = requests.get(%q, headers={'Authorization': 'Bearer ' + os.environ['DASHBOARD_TOKEN']})\nr.raise_for_status()", target)
	var schemaShowsClause bool
	run.script.Steps = []wiring.CitableStep{
		{Tool: "python", Args: map[string]any{"code": code}, Text: func(req modelcall.CompletionRequest) string {
			for _, tool := range req.Tools {
				if tool.Name == "python" {
					schemaShowsClause = strings.Contains(tool.Description, secretClause)
				}
			}
			return ""
		}},
	}
	_, err = run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "Check the local service from Python.")
	testutil.FailErr(t, "run the coordinator project check", err)
	if !schemaShowsClause {
		t.Fatalf("issued project request python schema lacks configured %s clause", toolschema.PythonSecretClause)
	}
	if calls := received(); len(calls) != 1 || calls[0] != "Bearer "+sinkSentinel {
		t.Fatal("project coordinator failed to make exactly one authenticated request")
	}
}

func TestCoordinatorPythonOfferTracksInstalledRuntime(t *testing.T) {
	for _, state := range []string{"absent", "present"} {
		t.Run(state, func(t *testing.T) {
			available := state == "present"
			if !available {
				t.Setenv(portablepython.EnvImageDir, t.TempDir())
			}
			run, sess := newSecretSinkRun(t)
			if available {
				requirePythonHTTPRuntime(t, run)
			} else if run.h.Commands.PortablePython() != nil {
				t.Fatal("missing image unexpectedly produced a Python service")
			}
			_, err := putPythonVariable(t, run, sess, "dashboard credential", "DASHBOARD_TOKEN", secretcap.ScopeChat)
			testutil.FailErr(t, "bind coordinator credential", err)
			target, received := startSecretUseRecorder(t, run)
			run.seed(t, "test_available.py", "def test_available(): assert True\n")
			secretClause := configuredPythonClause(t, toolschema.PythonSecretClause)
			var observed, pythonOffered, descriptionShowsClause bool
			results := runRecordSteps(t, run, wiring.CitableStep{
				Command: "pytest -q test_available.py",
				Text: func(req modelcall.CompletionRequest) string {
					observed = true
					for _, tool := range req.Tools {
						if tool.Name == "python" {
							pythonOffered = true
							descriptionShowsClause = strings.Contains(tool.Description, secretClause)
						}
					}
					return ""
				},
			}, wiring.CitableStep{Tool: "python", Args: map[string]any{"module": "portablepython.help", "args": []any{"requests"}}},
				wiring.CitableStep{Command: `curl -sS -u admin:"$DASHBOARD_TOKEN" ` + target})
			if !observed || !pythonOffered || descriptionShowsClause != available {
				t.Fatalf("issued request observed=%t python=%t schema clause=%t (want %t)", observed, pythonOffered, descriptionShowsClause, available)
			}
			pytest := run.h.SettledCommandOutcome(t, run.session, results[0].Content)
			if (pytest.Status == 0) != available {
				t.Fatalf("managed pytest status=%d for runtime %s", pytest.Status, state)
			}
			direct := results[1].Content
			if strings.Contains(direct, "References resolve in header values") != available || strings.Contains(direct, "portable python runtime is not configured") == available {
				t.Fatal("direct targeted help does not reflect the installed service")
			}
			curl := run.h.SettledCommandOutcome(t, run.session, results[2].Content)
			calls := received()
			if curl.Status != 0 || len(calls) != 1 || calls[0] != "Basic(decoded) admin:"+sinkSentinel {
				t.Fatalf("native curl status=%d, HTTP arrivals=%d", curl.Status, len(calls))
			}
			if !available {
				checkUnavailableCoordinatorPrompt(t, run, sess)
			}
		})
	}
}

// Compare complete system messages from production assembly for the same session
// with the same frame and history. Both configurations retain the Python offer.
func checkUnavailableCoordinatorPrompt(t *testing.T, run *secretSinkRun, sess *api.Session) {
	t.Helper()
	ctx := run.h.OwnerCtx(t, t.Context())
	frame, err := run.h.Sessions.Manager.Coordinator.Assembly.Frame.BuildCoordinatorTurnFrame(ctx, sess.ID, sess)
	testutil.FailErr(t, "capture coordinator frame", err)
	render := func() string {
		assembly := run.h.CoordinatorRuntime.Assembly()
		assembly.BeginPromptTurn(sess.ID)
		defer assembly.EndPromptTurn(sess.ID)
		current := frame
		msgs, err := assembly.BuildCompletionMessages(ctx, sess, nil, &current)
		testutil.FailErr(t, "assemble project coordinator request", err)
		return (modelcall.CompletionRequest{Messages: msgs}).SystemPrompt()
	}
	reader := run.h.Sessions.Manager.ReaderFacts
	services := reader.PythonServices
	if got := services(); got.Runtime || !got.Resolver {
		t.Fatal("control requires the host resolver and an absent Python runtime")
	}
	// Assembly records board orientation and the execution-mode transition once.
	// Deliver both before comparing two equivalent subsequent turns.
	render()
	actual := render()
	reader.PythonServices = func() toolcontract.PythonServices { return toolcontract.PythonServices{Runtime: true} }
	defer func() { reader.PythonServices = services }()
	control := render()
	if actual == "" || actual != control {
		t.Fatalf("runtime-absent coordinator prompt (%d bytes) differs from resolver-absent control (%d bytes)", len(actual), len(control))
	}
	t.Logf("matched coordinator system prompt bytes=%d sha256=%x", len(actual), sha256.Sum256([]byte(actual)))
}
