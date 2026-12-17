package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// namespaceCodes are the refusals whose recovery the live resolver supplies.
var namespaceCodes = []string{projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseNameUnknownCode, projectpaths.DatabasePrivatePathCode, string(pythonruntime.StopDatabaseProtected)}

// observeNamespaceSteps records the next steps each namespace refusal resolved.
func observeNamespaceSteps(t *testing.T) *[]oar.ResolvedSteps {
	t.Helper()
	observed := new([]oar.ResolvedSteps)
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if slices.Contains(namespaceCodes, r.ID) {
			*observed = append(*observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })
	return observed
}

// An ordinary file operation on the database namespace is refused with the
// code its structured target selects, exactly one access kind, and recovery
// whose every offered call runs in the same session. The refusal and its
// recovery depend on the operation, never on the session mode.
func TestDatabaseNamespaceRedirectsFromRealProducers(t *testing.T) {
	n := newNamespaceFixture(t)
	f := n.f
	steps := observeNamespaceSteps(t)
	visible := workspace.QuotedOperand("db", "django.db")
	private, err := n.folders.DatabasePath("abcdefghij")
	testutil.FailErr(t, "private directory", err)
	cases := []struct {
		script, code string
		access       projectpaths.DatabaseAccess
	}{
		{`cat "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseRawRead},
		{`od -c "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseRawRead},
		{`cp "$db/django.db" copy.db`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseCopy},
		{`tar -cf a.tar "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseCopy},
		{`rm "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseWrite},
		{`ls -l "$db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseMetadata},
		{`realpath "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseResolve},
		{`cat "$db/djnago.db"`, projectpaths.DatabaseNameUnknownCode, ""},
		{`sqlite3 "$db/djnago.db" .tables`, projectpaths.DatabaseNameUnknownCode, ""},
		{`cat ` + toolreach.QuoteProgram([]string{filepath.Join(private, "x.sqlite")}), projectpaths.DatabasePrivatePathCode, ""},
	}
	type outcome struct {
		code   string
		access projectpaths.DatabaseAccess
		calls  []string
	}
	results := map[api.SessionMode][]outcome{}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		n.setMode(t, mode)
		for _, tc := range cases {
			*steps = nil
			raw, err := f.Call(t, n.ctx, tc.script)
			testutil.FailErr(t, tc.script, err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != tc.code || out.CompletedEffects != 0 || out.Refusal.DeliveryFailure != nil || out.Refusal.Feedback == "" {
				t.Fatalf("%s %s: outcome=%+v refusal=%+v", mode, tc.script, out, out.Refusal)
			}
			got := outcome{code: out.Refusal.Code}
			for _, access := range []projectpaths.DatabaseAccess{projectpaths.DatabaseRawRead, projectpaths.DatabaseCopy, projectpaths.DatabaseWrite, projectpaths.DatabaseMetadata, projectpaths.DatabaseResolve, projectpaths.DatabaseLaunch} {
				if out.Refusal.Details[string(access)] == true {
					if got.access != "" {
						t.Fatalf("%s: two access kinds %v", tc.script, out.Refusal.Details)
					}
					got.access = access
				}
			}
			if got.access != tc.access {
				t.Fatalf("%s %s: access %q, want %q", mode, tc.script, got.access, tc.access)
			}
			// Only visible names are listed, and none the session cannot open.
			if !strings.Contains(out.Refusal.Feedback, visible) || strings.Contains(out.Refusal.Feedback, "x.sqlite") {
				t.Fatalf("%s %s: listing %q", mode, tc.script, out.Refusal.Feedback)
			}
			if len(*steps) != 1 || (*steps)[0].Err != nil {
				t.Fatalf("%s %s: steps %+v", mode, tc.script, *steps)
			}
			for _, call := range (*steps)[0].Calls {
				if call.Partial {
					t.Fatalf("%s %s: partial call %+v", mode, tc.script, call)
				}
				got.calls = append(got.calls, n.runOffered(t, call))
			}
			if tc.code == projectpaths.DatabaseOperandProtectedCode && len(got.calls) == 0 {
				t.Fatalf("%s %s: no inspection offered", mode, tc.script)
			}
			results[mode] = append(results[mode], got)
		}
	}
	for i := range cases {
		agent, ask := results[api.SessionModeAgent][i], results[api.SessionModeAsk][i]
		if agent.code != ask.code || agent.access != ask.access || !slices.Equal(agent.calls, ask.calls) {
			t.Fatalf("%s: Agent %+v, Ask %+v", cases[i].script, agent, ask)
		}
	}
}

// runOffered executes one offered call in the fixture's session and requires
// it to succeed without changing anything. It returns the call's identity.
func (n *namespaceFixture) runOffered(t *testing.T, call toolreach.Call) string {
	t.Helper()
	switch call.Tool {
	case "python":
		help, err := n.invokePython(t, call.Args)
		if err != nil || help.ExitCode != 0 || help.Stop != nil || help.Stdout == "" {
			t.Fatalf("offered %+v failed %+v %v", call, help, err)
		}
		return fmt.Sprint("python ", call.Args)
	case "command":
		script, _ := call.Args["command"].(string)
		result := callComposedProgram(t, n.f, script)
		if script == "" || result.Status != 0 || result.CompletedEffects != 0 || result.Refusal != nil {
			t.Fatalf("offered %q failed %+v", script, result)
		}
		return script
	}
	t.Fatalf("unexpected call %+v", call)
	return ""
}

func (n *namespaceFixture) invokePython(t *testing.T, args map[string]any) (portablepython.ToolResponse, error) {
	t.Helper()
	raw, err := n.f.Invoke(t, n.ctx, "python", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return n.f.Runtime.Executor.Invoke(ctx, "python", args, tc)
	})
	var out portablepython.ToolResponse
	if raw != "" {
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
	}
	return out, err
}

// Python lists the namespace as the command does, names resolve the same
// way, and any other file operation on it ends the run with one typed stop in
// every mode. Guest exceptions carry the host's code, never a kind word.
func TestDatabaseNamespaceInPortablePython(t *testing.T) {
	n := newNamespaceFixture(t)
	f := n.f
	steps := observeNamespaceSteps(t)
	listing := callComposedProgram(t, f, `ls "$db"`)
	if listing.Status != 0 || listing.Stdout == "" {
		t.Fatalf("command listing %+v", listing)
	}
	want := strings.Fields(listing.Stdout)
	run := func(code string) (portablepython.ToolResponse, error) {
		t.Helper()
		*steps = nil
		return n.invokePython(t, map[string]any{"code": code})
	}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		n.setMode(t, mode)
		listed, err := run("import os, glob\nprint(\" \".join(sorted(os.listdir(os.environ[\"db\"]))))\nprint(\" \".join(sorted(os.path.basename(p) for p in glob.glob(os.environ[\"db\"] + \"/*.db\"))))\n")
		testutil.FailErr(t, "list", err)
		lines := strings.Split(strings.TrimSpace(listed.Stdout), "\n")
		if listed.ExitCode != 0 || len(lines) != 2 || !slices.Equal(strings.Fields(lines[0]), want) || !slices.Equal(strings.Fields(lines[1]), want) {
			t.Fatalf("%s: python listing %q, command %q stderr=%q", mode, listed.Stdout, want, listed.Stderr)
		}
		unknown, err := run("import sqlite3\ntry:\n    sqlite3.connect(\"$db/djnago.db\")\nexcept sqlite3.Error as e:\n    print(str(e).split(\":\")[0])\n")
		testutil.FailErr(t, "unknown", err)
		if strings.TrimSpace(unknown.Stdout) != projectpaths.DatabaseNameUnknownCode {
			t.Fatalf("%s: guest refusal %q", mode, unknown.Stdout)
		}
		for _, attempt := range []string{
			"open(os.environ[\"db\"] + \"/django.db\", \"rb\").read(16)",
			"import shutil; shutil.copy(os.environ[\"db\"] + \"/django.db\", \"copy.db\")",
			"os.unlink(os.environ[\"db\"] + \"/django.db\")",
		} {
			out, err := run("import os\n" + attempt + "\n")
			refusal, refused := guidance.RefusalFromError(err)
			if out.Stop == nil || out.Stop.Code != pythonruntime.StopDatabaseProtected || refused && refusal.Code() != string(pythonruntime.StopDatabaseProtected) {
				t.Fatalf("%s %s: stop=%+v err=%v", mode, attempt, out.Stop, err)
			}
			if len(*steps) != 1 || (*steps)[0].Err != nil || len((*steps)[0].Calls) == 0 {
				t.Fatalf("%s %s: steps %+v", mode, attempt, *steps)
			}
			for _, call := range (*steps)[0].Calls {
				n.runOffered(t, call)
			}
		}
	}
}
