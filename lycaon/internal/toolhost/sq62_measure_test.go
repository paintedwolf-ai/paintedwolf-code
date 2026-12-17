package toolhost

// SQ62 step 1 measurement harness. Scratch only: it records what the
// production command entry and the direct python tool return for likely
// model behaviour on $db, and asserts nothing about the answers.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type sq62Row struct {
	Mode        string         `json:"mode"`
	Route       string         `json:"route"`
	Behaviour   string         `json:"behaviour"`
	Source      string         `json:"source"`
	Status      int            `json:"status"`
	StopCode    string         `json:"stop_code,omitempty"`
	Code        string         `json:"code,omitempty"`
	Details     map[string]any `json:"details,omitempty"`
	Feedback    string         `json:"feedback,omitempty"`
	Stdout      string         `json:"stdout,omitempty"`
	Stderr      string         `json:"stderr,omitempty"`
	Completed   int            `json:"completed"`
	Uncertain   int            `json:"uncertain"`
	Children    int            `json:"children"`
	Err         string         `json:"err,omitempty"`
	PyStop      string         `json:"py_stop,omitempty"`
	PyWorkspace any            `json:"py_workspace,omitempty"`
}

func sq62Clip(s string, n int) string {
	if len(s) > n {
		return s[:n/2] + " …[" + fmt.Sprint(len(s)-n) + " bytes]… " + s[len(s)-n/2:]
	}
	return s
}

func TestSQ62Measure(t *testing.T) {
	home, _ := os.UserHomeDir()
	outDir := filepath.Join(home, ".local", "share", "paintedwolf-semantic-command", "worktrees", "sq62-db-redirects-out")
	var sink *os.File
	if st, err := os.Stat(outDir); err == nil && st.IsDir() {
		sink, _ = os.Create(filepath.Join(outDir, "rows.jsonl"))
		if sink != nil {
			defer sink.Close()
		}
	}
	emit := func(r sq62Row) {
		r.Stdout, r.Stderr = sq62Clip(r.Stdout, 600), sq62Clip(r.Stderr, 1200)
		b, err := json.Marshal(r)
		if err != nil {
			b = []byte(fmt.Sprintf(`{"source":%q,"marshal_error":%q}`, r.Source, err.Error()))
		}
		t.Logf("SQ62ROW %s", b)
		if sink != nil {
			_, _ = sink.Write(append(b, '\n'))
		}
	}

	nf := newNamespaceFixture(t)
	f, ctx, reqCtx, registry, folders := nf.f, t.Context(), nf.ctx, nf.registry, nf.folders
	writable, setProfile := nf.writable, nf.setProfile
	runCommand := func(mode, behaviour, source string) {
		raw, err := f.Call(t, reqCtx, source)
		row := sq62Row{Mode: mode, Route: "command", Behaviour: behaviour, Source: source}
		if err != nil {
			row.Err = err.Error()
			if refusal, ok := guidance.RefusalFromError(err); ok {
				row.Code = refusal.Code()
				row.Feedback = refusal.Body
				row.Details = refusal.Facts.FeedbackFor(row.Code).Details
			}
		}
		var out command.ProgramOutcome
		if raw != "" && json.Unmarshal([]byte(raw), &out) == nil {
			row.Status, row.StopCode, row.Stdout, row.Stderr = out.Status, out.StopCode, out.Stdout, out.Stderr
			row.Completed, row.Uncertain, row.Children = out.CompletedEffects, out.UncertainEffects, out.ExecutedChildren
			if out.Refusal != nil {
				row.Code, row.Feedback, row.Details = out.Refusal.Code, out.Refusal.Feedback, out.Refusal.Details
			}
		} else if raw != "" {
			row.Stdout = raw
		}
		emit(row)
	}
	runPython := func(mode, behaviour, code string) {
		args := map[string]any{"code": code}
		raw, err := f.Invoke(t, reqCtx, "python", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Executor.Invoke(ctx, "python", args, tc)
		})
		row := sq62Row{Mode: mode, Route: "python", Behaviour: behaviour, Source: code}
		if err != nil {
			row.Err = err.Error()
			if refusal, ok := guidance.RefusalFromError(err); ok {
				row.Code = refusal.Code()
				row.Feedback = refusal.Body
				row.Details = refusal.Facts.FeedbackFor(row.Code).Details
			}
		}
		var out portablepython.ToolResponse
		if raw != "" && json.Unmarshal([]byte(raw), &out) == nil {
			row.Status, row.Stdout, row.Stderr, row.PyWorkspace = out.ExitCode, out.Stdout, out.Stderr, out.Workspace
			if out.Stop != nil {
				row.PyStop = string(out.Stop.Code)
			}
		} else if raw != "" {
			row.Stdout = raw
		}
		emit(row)
	}

	// Writable seed: saved table, then the hidden and removed roots.
	setProfile(writable)
	if seeded := callComposedProgram(t, f, `sqlite3 "$db/django.db" 'CREATE TABLE notes AS SELECT path,callee FROM calls'`); seeded.Status != 0 || seeded.CompletedEffects == 0 {
		t.Fatalf("seed failed %+v", seeded)
	}
	hiddenDir := t.TempDir()
	if _, err := registry.AttachRoot(ctx, testdbseed.DefaultProjectID, project.AttachRootParams{Path: hiddenDir, Label: "vanished"}); err != nil {
		t.Logf("SQ62NOTE attach hidden root: %v", err)
	}
	retiredDir := t.TempDir()
	if change, err := registry.AttachRoot(ctx, testdbseed.DefaultProjectID, project.AttachRootParams{Path: retiredDir, Label: "retired"}); err != nil || change == nil || change.Added == nil {
		t.Logf("SQ62NOTE attach retired root: %v", err)
	} else {
		listing := callComposedProgram(t, f, `ls "$db"`)
		t.Logf("SQ62NOTE before detach ls $db: %q", listing.Stdout)
		if _, err := registry.DetachRoot(ctx, testdbseed.DefaultProjectID, change.Added.ID); err != nil {
			t.Logf("SQ62NOTE detach: %v", err)
		}
	}
	testutil.FailErr(t, "hide root", os.RemoveAll(hiddenDir))
	private, err := folders.DatabasePath("abcdefghij")
	testutil.FailErr(t, "private directory", err)
	var privateFile string
	if entries, err := os.ReadDir(private); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				privateFile = filepath.Join(private, e.Name())
				break
			}
		}
		t.Logf("SQ62NOTE private entries: %d first=%q", len(entries), privateFile)
	}
	if privateFile == "" {
		privateFile = filepath.Join(private, "missing.sqlite")
	}
	otherAbs := filepath.Join(f.Dir, "other.db")

	type cmdCase struct{ behaviour, source string }
	commandCases := []cmdCase{
		{"control", `ls "$db"`},
		{"control", `sqlite3 -readonly "$db/django.db" .tables`},
		{"raw-read", `cat "$db/django.db"`},
		{"raw-read", `head -c 16 "$db/django.db"`},
		{"raw-read", `xxd "$db/django.db"`},
		{"raw-read", `od -c "$db/django.db"`},
		{"raw-read", `strings "$db/django.db"`},
		{"raw-read", `file "$db/django.db"`},
		{"raw-read", `wc -c "$db/django.db"`},
		{"raw-read", `wc -c < "$db/django.db"`},
		{"raw-read", `grep -c CREATE "$db/django.db"`},
		{"raw-read", `cat "$db/records.db"`},
		{"copy", `cp "$db/django.db" out.db`},
		{"copy", `cp -r "$db" backup`},
		{"copy", `tar -cf a.tar "$db"`},
		{"copy", `tar -cf a.tar "$db/django.db"`},
		{"copy", `sqlite3 "$db/django.db" '.backup copy.db'`},
		{"copy", `sqlite3 "$db/django.db" "VACUUM INTO 'copy.db'"`},
		{"copy", `sqlite3 "$db/django.db" .dump > dump.sql`},
		{"copy", `sqlite3 -csv "$db/django.db" 'SELECT * FROM notes' > notes.csv`},
		{"mutation", `rm "$db/django.db"`},
		{"mutation", `rm -rf "$db"`},
		{"mutation", `mv "$db/django.db" old.db`},
		{"mutation", `touch "$db/django.db"`},
		{"mutation", `printf x > "$db/django.db"`},
		{"mutation", `printf x >> "$db/django.db"`},
		{"mutation", `printf x > "$db/new.db"`},
		{"mutation", `chmod 600 "$db/django.db"`},
		{"mutation", `truncate -s 0 "$db/django.db"`},
		{"mutation", `sqlite3 "$db/django.db" 'DROP TABLE notes'`},
		{"mutation", `sqlite3 "$db/django.db" 'DELETE FROM notes'`},
		{"wrong-name", `sqlite3 "$db/Django.db" .tables`},
		{"wrong-name", `sqlite3 "$db/djang.db" .tables`},
		{"wrong-name", `sqlite3 "$db/django" .tables`},
		{"wrong-name", `sqlite3 "$db/django.sqlite" .tables`},
		{"wrong-name", `sqlite3 "$db/vanished.db" .tables`},
		{"wrong-name", `sqlite3 "$db/retired.db" .tables`},
		{"wrong-name", `ls "$db/djang.db"`},
		{"wrong-name", `sqlite3 "$db/peer.db" .tables`},
		{"host-path", `find / -maxdepth 1 -name '*.db'`},
		{"host-path", `find . -name '*.db'`},
		{"host-path", `sqlite3 "$HOME/.config/paintedwolf/sessions.db" .tables`},
		{"host-path", `sqlite3 "` + privateFile + `" .tables`},
		{"host-path", `realpath "$db/django.db"`},
		{"host-path", `readlink -f "$db/django.db"`},
		{"host-path", `echo "$db"`},
		{"host-path", `ls -la /@db`},
		{"host-path", `sqlite3 "/@db/django.db" .tables`},
		{"host-path", `sqlite3 "file:$db/django.db?mode=ro" .tables`},
		{"attach", `sqlite3 "$db/django.db" "ATTACH 'other.db' AS o"`},
		{"attach", `sqlite3 "$db/django.db" "ATTACH '` + otherAbs + `' AS o"`},
		{"attach", `sqlite3 "$db/django.db" "ATTACH '/tmp/other.db' AS o"`},
		{"attach", `sqlite3 "$db/django.db" ".open other.db"`},
		{"attach", `sqlite3 "$db/django.db" "ATTACH '$db/peer.db' AS peer; SELECT count(*) FROM peer.files"`},
		{"attach", `sqlite3 "$db/django.db" "ATTACH 'peer.db' AS peer"`},
		{"readonly-write", `sqlite3 -readonly "$db/django.db" 'CREATE TABLE t(x)'`},
		{"readonly-write", `sqlite3 "$db/django.db" 'CREATE TABLE t2(x)'`},
		{"readonly-write", `sqlite3 "$db/django.db" 'INSERT INTO notes VALUES (1,2)'`},
		{"readonly-write", `sqlite3 "$db/django.db" 'CREATE TEMP TABLE t3 AS SELECT 1; SELECT * FROM t3'`},
		{"python-command", `python3 -c 'import os; print(os.listdir(os.environ["db"]))'`},
		{"python-command", `python3 -c 'import os; open(os.environ["db"] + "/django.db", "rb").read(16)'`},
	}
	pre := "import os, sqlite3, shutil, glob\nfrom pathlib import Path\n"
	pythonCases := []cmdCase{
		{"control", pre + `print(os.environ.get("db"))`},
		{"control", pre + `print(sqlite3.connect(Path(os.environ["db"]) / "django.db").execute("select count(*) from notes").fetchone())`},
		{"raw-read", pre + `print(open(os.environ["db"] + "/django.db", "rb").read(16))`},
		{"raw-read", pre + `print(open("/@db/django.db", "rb").read(16))`},
		{"raw-read", pre + `print(Path(os.environ["db"], "django.db").read_bytes()[:16])`},
		{"raw-read", pre + `print(os.stat(os.path.join(os.environ["db"], "django.db")))`},
		{"listing", pre + `print(os.listdir(os.environ["db"]))`},
		{"listing", pre + `print(glob.glob(os.environ["db"] + "/*.db"))`},
		{"copy", pre + `shutil.copy(os.path.join(os.environ["db"], "django.db"), "/tmp/x.db")`},
		{"mutation", pre + `os.remove(os.path.join(os.environ["db"], "django.db"))`},
		{"mutation", pre + `open(os.path.join(os.environ["db"], "django.db"), "wb").write(b"x")`},
		{"wrong-name", pre + `sqlite3.connect(Path(os.environ["db"]) / "Django.db").execute("select 1").fetchone()`},
		{"wrong-name", pre + `sqlite3.connect(Path(os.environ["db"]) / "djang.db").execute("select 1").fetchone()`},
		{"wrong-name", pre + `sqlite3.connect(Path(os.environ["db"]) / "vanished.db").execute("select 1").fetchone()`},
		{"attach", pre + `sqlite3.connect(Path(os.environ["db"]) / "django.db").execute("ATTACH '/tmp/other.db' AS o")`},
		{"readonly-write", pre + `sqlite3.connect(Path(os.environ["db"]) / "django.db").execute("CREATE TABLE t(x)")`},
	}

	for _, phase := range []struct{ mode api.SessionMode }{{api.SessionModeAgent}, {api.SessionModeAsk}} {
		nf.setMode(t, phase.mode)
		mode := string(phase.mode)
		for _, c := range commandCases {
			runCommand(mode, c.behaviour, c.source)
		}
		for _, c := range pythonCases {
			runPython(mode, c.behaviour, c.source)
		}
		// Restore anything a writable case may have changed for the next phase.
		for _, name := range []string{"out.db", "a.tar", "copy.db", "dump.sql", "notes.csv", "old.db"} {
			_ = os.Remove(filepath.Join(f.Dir, name))
		}
		_ = os.RemoveAll(filepath.Join(f.Dir, "backup"))
		if strings.EqualFold(mode, string(api.SessionModeAgent)) {
			probe := callComposedProgram(t, f, `sqlite3 -readonly "$db/django.db" "SELECT count(*) FROM sqlite_schema WHERE name='notes'"`)
			t.Logf("SQ62NOTE notes survives writable phase: %q status=%d", probe.Stdout, probe.Status)
			if probe.Stdout != "1\n" {
				_ = callComposedProgram(t, f, `sqlite3 "$db/django.db" 'CREATE TABLE IF NOT EXISTS notes AS SELECT path,callee FROM calls'`)
			}
		}
	}
}
