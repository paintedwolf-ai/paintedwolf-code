package workers

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const recordsSkill = "query-session-records"

var (
	taughtShell  = regexp.MustCompile("`(sqlite3 [^`]*\"SELECT …\")`")
	taughtSQL    = regexp.MustCompile("(?s)```sql\n(.*?)\n```")
	taughtPython = regexp.MustCompile(`(?s)(import os, sqlite3\n.*?/ )"([^"]+)"(\) as db:)`)
	queriedTable = regexp.MustCompile(`FROM ([a-z_]+)`)
	placeholder  = regexp.MustCompile(`'%?([A-Z][A-Z_]+)%?'`)
)

// recordsReader runs what the skill teaches as the coordinator who read it.
type recordsReader struct {
	*workerFlow
	shell, python string
	bound         map[string]string
}

// Every query that the skill teaches runs as it is written, on both routes, for
// the reader it was rendered for, and finds what the session did. The skill is
// offered for exactly the tables its queries read.
func TestSessionRecordsSkillQueriesRun(t *testing.T) {
	f := newWorkerFlow(t, "records-skill")
	wiring.AttachDefaultAmbient(t, f.h, f.ctx, f.sess.ID)
	_, err := f.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = 'alpha' WHERE project_id = ?", f.sess.ProjectID)
	testutil.FailErr(t, "label the folder", err)

	f.seed("main.go", "package main\n")
	job := api.ToolCall{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "printf 'built\\n' & wait"}}
	if out := coordinatorCalls(t, f.h, f.scripts, f.sess.ID, job); out.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("run a job: %s", out.Content)
	}
	for _, text := range []string{"one\n", "one\ntwo\n"} {
		if out := coordinatorCalls(t, f.h, f.scripts, f.sess.ID, writes("notes.txt", text)); out.Outcome != api.ToolResultOutcomeCompleted {
			t.Fatalf("write notes: %s", out.Content)
		}
	}
	f.scripts.Push("implementer", reads("main.go"),
		api.ToolCall{ID: uuid.NewString(), Name: "record_finding", Args: map[string]any{"summary": "main has no entry point", "ref": "main.go"}},
		writes("main.go", "package main\n\nfunc main() {}\n"), delivers("complete", "Wrote main"))
	f.start("writer", "implementer", "Write main", "main.go")
	f.drain()
	f.result("writer", 1)
	f.scripts.Push("implementer", delivers("complete", "Main stays empty"))
	f.run("instruct_worker", map[string]any{"worker": "writer", "instructions": "Say whether main does anything."})
	f.drain()
	f.result("writer", 2)

	r := &recordsReader{workerFlow: f, bound: map[string]string{"WORD": "Read", "PATH": "notes.txt"}}
	body := r.read("")
	opening := taughtShell.FindStringSubmatch(body)
	if opening == nil {
		t.Fatalf("the skill teaches no command:\n%s", body)
	}
	r.shell = opening[1]
	if f.h.Commands.PortablePython() != nil {
		r.python = r.help()
	} else if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
		t.Fatal("the bundled Python is required")
	}

	skill := stockSkill(t, recordsSkill)
	texts := []string{body}
	for _, resource := range skill.MarkdownResources() {
		texts = append(texts, r.read(resource))
	}
	folder := []string{"source_changes", "source_lines", "source_diff"}
	// No worker holds a path any more, no workflow or job of this session runs,
	// and its one job neither connected nor was refused anything.
	empty := []string{"path_reservations", "workflow_run_details", "listening_ports", "network", "sandbox_refusals"}
	var read []string
	for _, text := range texts {
		for _, block := range taughtSQL.FindAllStringSubmatch(text, -1) {
			table := queriedTable.FindStringSubmatch(block[1])[1]
			if !slices.Contains(read, table) {
				read = append(read, table)
			}
			rows, complete := r.query(r.bind(block[1]), slices.Contains(folder, table))
			if len(rows) == 0 && complete && !slices.Contains(empty, table) {
				t.Errorf("%s returns nothing: %s", table, block[1])
			}
			r.keep(rows)
		}
	}
	slices.Sort(read)
	if declared := slices.Sorted(slices.Values(skill.AnyOfRelations())); !slices.Equal(read, declared) {
		t.Errorf("the skill queries %v and is offered for %v", read, declared)
	}
	for _, listing := range []string{".tables", ".schema messages"} {
		if out := coordinatorReads(t, f.h, f.scripts, f.sess.ID, strings.Replace(r.shell, "SELECT …", listing, 1)); out.Status != 0 || !strings.Contains(out.Stdout, "messages") {
			t.Errorf("%s ended with %+v", listing, out)
		}
	}
}

// When a rule changes, the next read of the skill in the same chat teaches the
// queries that are allowed then.
func TestSessionRecordsSkillFollowsRules(t *testing.T) {
	f := newWorkerFlow(t, "records-skill-rules")
	r := &recordsReader{workerFlow: f}
	taught := func() map[string]recordrelations.Kind {
		tables := map[string]recordrelations.Kind{}
		text := r.read("")
		for _, resource := range stockSkill(t, recordsSkill).MarkdownResources() {
			text += "\n" + r.read(resource)
		}
		for _, block := range taughtSQL.FindAllStringSubmatch(text, -1) {
			name := queriedTable.FindStringSubmatch(block[1])[1]
			rel, ok := recordrelations.Lookup(name)
			if !ok {
				t.Fatalf("the skill queries %s, which is no relation", name)
			}
			tables[name] = rel.Kind
		}
		return tables
	}
	rule := func(rules ...settings.ApprovalRule) {
		t.Helper()
		testutil.FailErr(t, "write the device's rules", f.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Rules: rules}))
	}
	rule()
	open := taught()
	for _, kind := range []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind} {
		rule(settings.ApprovalRule{Category: settings.ApprovalCategoryRecords, Pattern: string(kind), Effect: settings.ApprovalEffectDeny})
		want := maps.Clone(open)
		maps.DeleteFunc(want, func(_ string, of recordrelations.Kind) bool { return of == kind })
		if len(want) == len(open) {
			t.Fatalf("the skill teaches no query of %s records", kind)
		}
		if got := taught(); !maps.Equal(got, want) {
			t.Errorf("with %s records denied the skill queries %v, want %v", kind, got, want)
		}
		rule()
		if got := taught(); !maps.Equal(got, open) {
			t.Errorf("with %s records allowed again the skill queries %v, want %v", kind, got, open)
		}
	}
}

func stockSkill(t *testing.T, name string) skills.Skill {
	t.Helper()
	loaded, _ := extpacks.LoadEffectiveSkills(extpacks.Active())
	i := slices.IndexFunc(loaded, func(s skills.Skill) bool { return s.Name == name })
	if i < 0 {
		t.Fatalf("no skill %s", name)
	}
	return loaded[i]
}

func (r *recordsReader) read(resource string) string {
	r.t.Helper()
	args := map[string]any{"need": recordsSkill}
	if resource != "" {
		args["resource"] = resource
	}
	out := coordinatorCalls(r.t, r.h, r.scripts, r.sess.ID, api.ToolCall{ID: uuid.NewString(), Name: "skills_read", Args: args})
	if out.Outcome != api.ToolResultOutcomeCompleted {
		r.t.Fatalf("read %s %s: %s", recordsSkill, resource, out.Content)
	}
	return out.Content
}

// help returns the opening that the bundled Python's own help prints.
func (r *recordsReader) help() string {
	r.t.Helper()
	text := r.runPython(map[string]any{"module": "portablepython.help", "args": []any{"sqlite3"}})
	if !taughtPython.MatchString(text) {
		r.t.Fatalf("the help shows no way to open a database:\n%s", text)
	}
	return taughtPython.FindString(text)
}

func (r *recordsReader) runPython(args map[string]any) string {
	r.t.Helper()
	out := coordinatorCalls(r.t, r.h, r.scripts, r.sess.ID, api.ToolCall{ID: uuid.NewString(), Name: "python", Args: args})
	_, body, _, ok := hostmarker.SplitToolJSONBody(out.Content)
	var result portablepython.ToolResponse
	if !ok || json.Unmarshal([]byte(body), &result) != nil || !result.CleanCompletion || result.ExitCode != 0 || result.StdoutTruncated {
		r.t.Fatalf("Python with %v: %s", args, out.Content)
	}
	return result.Stdout
}

func (r *recordsReader) bind(sql string) string {
	r.t.Helper()
	return placeholder.ReplaceAllStringFunc(sql, func(quoted string) string {
		name := placeholder.FindStringSubmatch(quoted)[1]
		value := r.bound[name]
		if value == "" {
			r.t.Fatalf("no earlier row supplies %s for: %s", name, sql)
		}
		return strings.Replace(quoted, name, value, 1)
	})
}

// keep binds the ids of the row that says most, as a reader would pick one.
func (r *recordsReader) keep(rows []map[string]any) {
	best, most := map[string]any{}, 0
	for _, row := range rows {
		said := 0
		for _, value := range row {
			if value != nil && value != "" {
				said++
			}
		}
		if said > most {
			best, most = row, said
		}
	}
	for column, value := range best {
		if value != nil {
			r.bound[strings.ToUpper(strings.TrimPrefix(column, "latest_"))] = fmt.Sprint(value)
		}
	}
	r.bound["PATH"] = "notes.txt"
}

// query runs sql in the taught command and in Python, which must agree on the
// columns, and returns the command's rows and whether the host says they are all.
func (r *recordsReader) query(sql string, folder bool) ([]map[string]any, bool) {
	r.t.Helper()
	statement := strings.Replace(r.shell, "SELECT …", sql, 1)
	database := "records.db"
	if folder {
		database = "alpha.db"
		statement = strings.Replace(statement, "records.db", database, 1)
	}
	if out := coordinatorReads(r.t, r.h, r.scripts, r.sess.ID, statement); out.Refusal != nil || out.Status != 0 && out.Status != 3 {
		r.t.Errorf("%s\nended with %+v", statement, out)
		return nil, true
	}
	out := coordinatorReads(r.t, r.h, r.scripts, r.sess.ID, strings.Replace(statement, "-header", "-json", 1))
	var shell []map[string]any
	if text := strings.TrimSpace(out.Stdout); text != "" {
		testutil.FailErr(r.t, "decode the rows of "+sql, json.Unmarshal([]byte(text), &shell))
	}
	if r.python == "" {
		return shell, out.Status == 0
	}
	code := taughtPython.ReplaceAllString(r.python, `${1}"`+database+`"${3}`) + fmt.Sprintf(`
    import json
    cursor = db.execute(%q)
    print(json.dumps({"columns": sorted(c[0] for c in cursor.description), "rows": len(cursor.fetchall())}))
`, sql)
	var python struct {
		Columns []string
		Rows    int
	}
	testutil.FailErr(r.t, "decode what Python read with "+sql, json.Unmarshal([]byte(r.runPython(map[string]any{"code": code})), &python))
	if (python.Rows == 0) != (len(shell) == 0) || len(shell) > 0 && !slices.Equal(python.Columns, slices.Sorted(maps.Keys(shell[0]))) {
		r.t.Errorf("the two routes disagree on %s:\ncommand %v\nPython %+v", sql, shell, python)
	}
	return shell, out.Status == 0
}
