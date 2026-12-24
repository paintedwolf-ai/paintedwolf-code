package commands

import (
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

var (
	standingRead  = regexp.MustCompile("`(\\.tables|\\.schema TABLE|SELECT [^`]+)`")
	standingIndex = regexp.MustCompile("`sqlite3 (\"[^`]+\") '\\.tables'`")
	standingHelp  = regexp.MustCompile("`python\\(module=\"([^\"]+)\", args=\\[\"([^\"]+)\"\\]\\)`")
	helpOpening   = regexp.MustCompile(`(?s)import os, sqlite3\n.*?\) as db:`)
)

// Every read that the explanation of the databases names runs as an agent would
// run it from its prompt, on both routes, and finds the call in the folder.
func TestStandingDatabaseReadsRun(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	joinsWrite(t, run.dir, map[string]string{"source.go": "package src\n\nfunc Caller() { parse() }\n\nfunc parse() {}\n"})
	_, err := run.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = 'alpha', variable = 'alpha' WHERE project_id = ?", sess.ProjectID)
	testutil.FailErr(t, "name the folder", err)

	var prompt string
	recordsTurn(t, run, wiring.CitableStep{Command: "true", Text: func(req modelcall.CompletionRequest) string {
		prompt = req.Messages[0].Content
		return ""
	}})
	reads := standingRead.FindAllStringSubmatch(prompt, -1)
	help := standingHelp.FindStringSubmatch(prompt)
	listed := standingIndex.FindStringSubmatch(prompt)
	if len(reads) != 3 || help == nil || listed == nil {
		_, rows, _ := strings.Cut(prompt, "Workspace folders")
		t.Fatalf("the prompt names the reads %q, the help %q and the database %q under\n%.1500s", reads, help, listed, rows)
	}
	opened := completedProbeStdout(t, recordsTurn(t, run, wiring.CitableStep{Tool: "python", Args: map[string]any{"module": help[1], "args": []any{help[2]}}})[0], "python")
	opening := helpOpening.FindString(opened)
	if opening == "" {
		t.Fatalf("the help shows no way to open a database:\n%s", opened)
	}
	for _, read := range reads {
		statement := strings.NewReplacer("TABLE", "calls", "NAME", "parse").Replace(read[1])
		steps := []wiring.CitableStep{{Command: "sqlite3 " + listed[1] + ` "` + statement + `"`}}
		want := "calls"
		if strings.HasPrefix(statement, "SELECT") {
			want = "source.go"
			steps = append(steps, recordScript(opening+"\n    for row in db.execute("+pythonList([]string{statement})+"[0]): print(row)\n"))
		}
		for i, out := range recordsTurn(t, run, steps...) {
			if got := completedProbeStdout(t, out, []string{"command", "python"}[i]); !strings.Contains(got, want) {
				t.Errorf("%s returned %q, want %s", statement, got, want)
			}
		}
	}
}
