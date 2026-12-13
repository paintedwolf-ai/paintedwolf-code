package commands

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonSecretCoordinatorManagedRequestGuidance(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	_, err := putPythonVariable(t, run, sess, "dashboard credential", "DASHBOARD_TOKEN", secretcap.ScopeChat)
	testutil.FailErr(t, "bind coordinator credential", err)
	target, received := startSecretUseRecorder(t, run)
	code := fmt.Sprintf("import os, requests\nr = requests.get(%q, headers={'Authorization': 'Bearer ' + os.environ['DASHBOARD_TOKEN']})\nr.raise_for_status()", target)
	step := pythonCall(code)
	var commandOffered, pythonOffered bool
	step.Text = func(req modelcall.CompletionRequest) string {
		commandOffered, pythonOffered = pythonToolsOffered(req)
		return ""
	}
	run.script.Steps = []wiring.CitableStep{step}
	_, err = run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "Check the local service from Python.")
	testutil.FailErr(t, "run the coordinator project check", err)
	if !commandOffered || pythonOffered {
		t.Fatalf("coordinator offers command=%t python=%t", commandOffered, pythonOffered)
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
			var commandOffered, pythonOffered bool
			results := runRecordSteps(t, run, wiring.CitableStep{Command: "pytest -q test_available.py", Text: func(req modelcall.CompletionRequest) string {
				commandOffered, pythonOffered = pythonToolsOffered(req)
				return ""
			}}, bundledPythonStep("python3 -m portablepython.help requests"),
				wiring.CitableStep{Command: `curl -sS -u admin:"$DASHBOARD_TOKEN" ` + target})
			services := run.h.Sessions.Manager.ReaderFacts.PythonServices()
			if !commandOffered || pythonOffered || services.Runtime != available || !services.Resolver {
				t.Fatalf("command=%t python=%t runtime=%t resolver=%t", commandOffered, pythonOffered, services.Runtime, services.Resolver)
			}
			pytest := run.h.SettledCommandOutcome(t, run.session, results[0].Content)
			if (pytest.Status == 0) != available {
				t.Fatalf("managed pytest status=%d for runtime %s", pytest.Status, state)
			}
			help := run.h.SettledCommandOutcome(t, run.session, results[1].Content)
			if (help.Status == 0) != available || (!available && help.StopCode != "COMMAND_PLATFORM_UNAVAILABLE") || (available && help.Stdout == "") {
				t.Fatalf("bundled help status=%d stop=%s for runtime %s", help.Status, help.StopCode, state)
			}
			curl := run.h.SettledCommandOutcome(t, run.session, results[2].Content)
			calls := received()
			if curl.Status != 0 || len(calls) != 1 || calls[0] != "Basic(decoded) admin:"+sinkSentinel {
				t.Fatalf("native curl status=%d, HTTP arrivals=%d", curl.Status, len(calls))
			}
		})
	}
}

func pythonToolsOffered(req modelcall.CompletionRequest) (command, standalone bool) {
	for _, tool := range req.Tools {
		switch tool.Name {
		case "command":
			command = true
		case "python":
			standalone = true
		}
	}
	return
}
