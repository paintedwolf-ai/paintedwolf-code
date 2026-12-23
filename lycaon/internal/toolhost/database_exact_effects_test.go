package toolhost

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// refusalToken is the guest's form of a delivered command refusal.
func refusalToken(refusal *command.ProgramRefusal) string {
	var flags []string
	for key, value := range refusal.Details {
		// Lost state belongs to the script, not to the refused address.
		if value == true && strings.HasPrefix(key, "database_") && !strings.HasPrefix(key, "database_lost_") {
			flags = append(flags, key)
		}
	}
	if len(flags) == 0 {
		return refusal.Code
	}
	slices.Sort(flags)
	return refusal.Code + ": " + strings.Join(flags, " ")
}

// refused runs a script that must stop with one delivered refusal.
func (n *namespaceFixture) refused(t *testing.T, script string) command.ProgramOutcome {
	t.Helper()
	raw, err := n.f.Call(t, n.ctx, script)
	testutil.FailErr(t, script, err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
	if out.Refusal == nil || out.Refusal.DeliveryFailure != nil || out.Refusal.Feedback == "" {
		t.Fatalf("%s: outcome=%+v refusal=%+v", script, out, out.Refusal)
	}
	return out
}

// An ATTACH address has the same typed refusal however it reaches the
// database: as an argument, on standard input, bound to a parameter or from
// Python, in every mode. An address outside the namespace can never be
// attached; a namespace address may only name nothing in this view.
func TestDatabaseAttachRefusalFollowsTheAddress(t *testing.T) {
	n := newNamespaceFixture(t)
	routes := map[string]string{
		"argument":  `sqlite3 "$db/django.db" "ATTACH '%s' AS p"`,
		"input":     "sqlite3 \"$db/django.db\" <<SQL\nATTACH '%s' AS p;\nSQL",
		"parameter": "sqlite3 \"$db/django.db\" <<SQL\n.parameter set :peer '%s'\nATTACH :peer AS p;\nSQL",
	}
	const guest = "import os, sqlite3\nwith sqlite3.connect(\"$db/django.db\") as c:\n    try:\n        c.execute(%s)\n    except sqlite3.DatabaseError as e:\n        print(e)\n"
	addresses := []struct {
		operand   string
		unmanaged bool
	}{
		{"other.db", true},
		{filepath.Join(n.f.Dir, "other.db"), true},
		{":memory:", true},
		{"$db", true},
		{"$db/nested/peer.db", true},
		{"$db/djnago.db", false},
		{"$db/.db", false},
		{"@db/djnago.db", false},
		{"@db", true},
		{"@db/nested/peer.db", true},
		{"$db/..", true},
		{"$db/.", true},
		{"$db/", true},
		{"file:other.db", true},
	}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		n.setMode(t, mode)
		for _, address := range addresses {
			tokens := map[string]string{}
			for route, script := range routes {
				out := n.refused(t, fmt.Sprintf(script, address.operand))
				if out.CompletedEffects != 0 || (out.Refusal.Details["database_reason"] == string(shell.AttachRefused)) != address.unmanaged || (out.Refusal.Code == policycode.CommandDatabaseNameUnknown.String()) == address.unmanaged {
					t.Errorf("%s %s %s: %+v %v", mode, route, address.operand, out.Refusal, out.Refusal.Details)
				}
				tokens[route] = refusalToken(out.Refusal)
			}
			calls := map[string]string{
				"positional": fmt.Sprintf("\"ATTACH DATABASE ? AS p\", (%q,)", address.operand),
				"named":      fmt.Sprintf("\"ATTACH DATABASE :peer AS p\", {\"peer\": %q}", address.operand),
				"literal":    fmt.Sprintf("%q", "ATTACH '"+address.operand+"' AS p"),
			}
			for route, call := range calls {
				out, err := n.invokePython(t, map[string]any{"code": fmt.Sprintf(guest, call)})
				testutil.FailErr(t, route, err)
				if out.Workspace.Refused != 1 {
					t.Errorf("%s %s %s: %+v", mode, route, address.operand, out)
				}
				tokens[route] = strings.TrimSpace(out.Stdout)
			}
			for route, token := range tokens {
				if token != tokens["argument"] {
					t.Errorf("%s %s: %s answered %q, argument answered %q", mode, address.operand, route, token, tokens["argument"])
				}
			}
		}
	}
}

// A refused address after committed statements reports those commits, the
// generation they reached and where to continue. The names it lists and the
// calls it offers change nothing, so following it cannot repeat a commit.
func TestDatabaseRefusedAddressKeepsTheCommittedPrefix(t *testing.T) {
	n := newNamespaceFixture(t)
	var steps []oar.ResolvedSteps
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(_ *oar.Rule, resolved oar.ResolvedSteps) {
		steps = append(steps, resolved)
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })
	// Enough earlier generations that the reported one is no other number here.
	seed := `sqlite3 "$db/django.db" "CREATE TABLE kept(i);` + strings.Repeat(" INSERT INTO kept VALUES(0);", 40) + `"`
	if made := callComposedProgram(t, n.f, seed); made.Status != 0 || made.Refusal != nil {
		t.Fatalf("seed %+v", made)
	}
	rows := func() string {
		t.Helper()
		out := callComposedProgram(t, n.f, `sqlite3 -readonly "$db/django.db" "SELECT count(*), sum(i) FROM kept"`)
		if out.Status != 0 {
			t.Fatalf("count %+v", out)
		}
		return strings.TrimSpace(out.Stdout)
	}
	var generation float64
	for i, address := range []string{"$db/djnago.db", "other.db"} {
		steps = nil
		out := n.refused(t, fmt.Sprintf(`sqlite3 "$db/django.db" "INSERT INTO kept VALUES(1); ATTACH '%s' AS p; INSERT INTO kept VALUES(5)"`, address))
		facts := out.Refusal.Details
		reached, _ := facts["database_generation"].(float64)
		if out.CompletedEffects != 1 || facts["database_commits"] != float64(1) || facts["database_resume_line"] != float64(1) || !strings.HasPrefix(fmt.Sprint(facts["database_resume_text"]), "ATTACH '") || reached == 0 || generation != 0 && reached != generation+1 {
			t.Fatalf("%s: prefix %+v %v after generation %v", address, out, facts, generation)
		}
		generation = reached
		if feedback := out.Refusal.Feedback; !strings.Contains(feedback, fmt.Sprint(int64(reached))) || !strings.Contains(feedback, workspace.QuotedOperand("db", "django.db")) {
			t.Errorf("%s: generation %v or listed names missing from %q", address, reached, feedback)
		}
		want := fmt.Sprintf("%d|%d", 41+i, 1+i)
		if got := rows(); got != want {
			t.Fatalf("%s: saved rows %q, want %q", address, got, want)
		}
		if len(steps) != 1 || steps[0].Err != nil {
			t.Fatalf("%s: steps %+v", address, steps)
		}
		for _, call := range steps[0].Calls {
			n.runOffered(t, call)
		}
		if got := rows(); got != want {
			t.Fatalf("%s: offered calls changed saved rows to %q, want %q", address, got, want)
		}
	}
}
