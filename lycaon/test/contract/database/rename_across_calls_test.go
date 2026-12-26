package database

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

const renameSource = "package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"

// A call's rows and plans stay usable in later calls, whichever tool makes them.
func TestRenameContinuesInALaterCall(t *testing.T) {
	r := newRenameSession(t)
	source := filepath.Join(r.f.Dir, "source.go")
	content := func(t *testing.T) string { return readSource(t, source) }
	for _, first := range []string{"command", "python"} {
		for _, second := range []string{"command", "python"} {
			for _, restart := range []bool{false, true} {
				for _, via := range []string{"definition", "plan"} {
					for _, moved := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s to %s/%s/restart=%t/moved=%t", first, second, via, restart, moved), func(t *testing.T) {
							// A distinct line keeps every case's file, and so its plan, its own.
							before := renameSource + "// " + strings.ReplaceAll(t.Name(), "/", " ") + "\n"
							testutil.FailErr(t, "seed source", os.WriteFile(source, []byte(before), 0o600))
							repochangetest.Touch(t, r.f.Dir)
							id, idOK := r.query(t, first, "SELECT id FROM definitions WHERE name='Callee'")
							if !idOK {
								t.Fatalf("read Callee id: %s", id)
							}
							request := fmt.Sprintf("INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT snapshot_id,'%s','Next' FROM snapshot", id)
							if via == "plan" {
								if out, ok := r.query(t, first, fmt.Sprintf("INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT snapshot_id,'%s','Next',1 FROM snapshot", id)); !ok {
									t.Fatalf("preview request failed (id=%q): %s", id, out)
								}
								plan, _ := r.query(t, first, "SELECT plan_id||' '||digest FROM catalog.edit_plans WHERE state='ready'")
								planID, digest, ok := strings.Cut(plan, " ")
								if !ok {
									t.Fatalf("no ready plan: %q", plan)
								}
								request = fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", planID, digest)
							}
							if content(t) != before {
								t.Fatal("the first call changed the source")
							}
							want := strings.ReplaceAll(before, "Callee", "Next")
							if moved {
								want = "// moved\n" + before
								testutil.FailErr(t, "change source", os.WriteFile(source, []byte(want), 0o600))
								repochangetest.Touch(t, r.f.Dir)
							}
							if restart {
								r.restart(t)
							}
							out, ok := r.query(t, second, request)
							if ok == moved {
								t.Fatalf("later request accepted=%t: %s", ok, out)
							}
							if second == "command" && moved && !strings.Contains(out, policycode.CommandEditRequestRefused.String()) {
								t.Fatalf("a request for a changed file is not named as a refused edit: %s", out)
							}
							if got := content(t); got != want {
								t.Fatalf("source is %q, want %q", got, want)
							}
						})
					}
				}
			}
		}
	}
}

func newRenameSession(t *testing.T) *registrySession {
	t.Helper()
	r := newRegistrySession(t, false)
	repochangetest.ControlStream(t, r.f.Dir, repochange.SettleQuiet)
	r.setMode(t, api.SessionModeAgent)
	r.f.Host.Commands.SetPortablePython(openGuest(t))
	ledger := sourceledger.New(r.f.Database, t.TempDir(), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(r.f.Database, ledger)
	t.Cleanup(func() { testutil.FailErr(t, "close source writer", mutations.Close()) })
	r.extend = func(tc *tools.ToolContext) {
		tc.Source.SourceLedger, tc.Source.SourceMutations = ledger, mutations
		tc.Identity.UserTurn = 1
	}
	return r
}

func readSource(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read source", err)
	return string(raw)
}

// Renames written by one statement change one file together, or not at all, and
// each target says what became of it.
func TestOneStatementRenamesTogether(t *testing.T) {
	for _, tool := range []string{"command", "python"} {
		for _, safe := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/safe=%t", tool, safe), func(t *testing.T) {
				r := newRenameSession(t)
				source := filepath.Join(r.f.Dir, "source.go")
				before := renameSource + "// " + strings.ReplaceAll(t.Name(), "/", " ") + "\n"
				want, reasons := strings.NewReplacer("Callee", "NextCallee", "Caller", "NextCaller").Replace(before), "|"
				if !safe {
					before += "var held = Caller\n"
					want, reasons = before, "other_target_refused|unsafe_rename"
				}
				testutil.FailErr(t, "seed source", os.WriteFile(source, []byte(before), 0o600))
				repochangetest.Touch(t, r.f.Dir)
				out, ok := r.query(t, tool, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Next'||d.name FROM definitions d CROSS JOIN snapshot s WHERE d.name IN ('Caller','Callee')")
				if ok != safe {
					t.Fatalf("accepted=%t: %s", ok, out)
				}
				if tool == "command" && !safe && !strings.Contains(out, policycode.CommandEditRequestRefused.String()) {
					t.Fatalf("a refused edit request is not named as one: %s", out)
				}
				if got := readSource(t, source); got != want {
					t.Fatalf("source is %q, want %q", got, want)
				}
				plans, _ := r.query(t, tool, "SELECT count(DISTINCT plan_id)||' '||group_concat(reason,'|') FROM (SELECT plan_id,coalesce(reason,'') AS reason FROM catalog.edit_plans ORDER BY reason)")
				if plans != "1 "+reasons {
					t.Fatalf("plans %q, want one with %q", plans, reasons)
				}
			})
		}
	}
}

// query runs one statement in a call of its own and reports whether it succeeded.
func (r *registrySession) query(t *testing.T, tool, statement string) (string, bool) {
	t.Helper()
	ctx := databaseReach(t)
	if tool == "command" {
		raw, err := r.f.Call(t, ctx, `sqlite3 "$db/root.db" "`+statement+`"`)
		testutil.FailErr(t, "run command", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode command", json.Unmarshal([]byte(raw), &out))
		return strings.TrimSpace(out.Stdout + out.Stderr), out.Status == 0
	}
	code := fmt.Sprintf(`import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    for row in db.execute(%q):
        print(row[0])
`, statement)
	raw, err := r.f.Invoke(t, ctx, "python", map[string]any{"code": code})
	if err != nil {
		return err.Error(), false
	}
	var out portablepython.ToolResponse
	testutil.FailErr(t, "decode python", json.Unmarshal([]byte(raw), &out))
	return strings.TrimSpace(out.Stdout + out.Stderr), out.ExitCode == 0
}
