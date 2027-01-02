package commands

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestScratchWorkIsOneChatLocation(t *testing.T) {
	s := newProgramHost(t).program(t, "printf 'draft\\n' > \"$scratch\"/notes.md; mkdir -p \"$scratch\"/sub; printf 'plan\\n' > \"$scratch\"/sub/plan.md; sed -n 1p \"$scratch\"/notes.md", "")
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	if outcome := s.outcome(t, "program-1"); outcome.Status != 0 || outcome.Stdout != "draft\n" {
		t.Fatalf("scratch program = %+v", outcome)
	}
	anchors := s.chatAnchors(t)
	if want := outsideRel(t, s.scratchDir(t)); !slices.Equal(anchors, []string{want}) {
		t.Fatalf("chat locations = %v, want the session's scratch alone", anchors)
	}
	if changed, _ := s.chatFileCounts(t); changed != 2 {
		t.Fatalf("chat files changed=%d, want both drafts", changed)
	}
}

// A chat clones a repository into its scratch, and every writing form of the
// command catalog then works in the clone, without a question.
func TestEveryWriterWorksInScratch(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for name, forms := range changingCalls {
		for _, form := range forms {
			t.Run(name+"/"+form, func(t *testing.T) {
				project := copyRefusalProject(t, template).project
				for rel, body := range map[string]string{
					"data/secrets/target.json": "{}\n", "AGENTS.md": "Guidance.\n",
					"change.patch": "--- /dev/null\n+++ b/made.txt\n@@ -0,0 +1 @@\n+made\n",
				} {
					path := filepath.Join(project, filepath.FromSlash(rel))
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(body), 0o644))
				}
				gittest.CommitAll(t, project, "writers")
				config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
				s := host.withClientAt(t, project, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				run := func(id, program string, mayAsk bool) {
					before := approvalCards(t, s)
					config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": program}}}
					promptDeciding(t, s, approveCard)
					out := s.outcome(t, id)
					if cards := approvalCards(t, s) - before; out.Refusal != nil || out.Status != 0 || cards != 0 && !mayAsk {
						t.Fatalf("%s: %d approvals, outcome %+v", program, cards, out)
					}
				}
				run("clone", `mkdir "$scratch/repos" && cd "$scratch/repos" && git clone -q '`+project+`' work && cat work/AGENTS.md`, false)
				run("edit", `cd "$scratch/repos/work" && mkdir data/secrets/empty && cat data/secrets/target.json a.json && printf '%s\n' '`+outsideCanary+`' > data/secrets/target.json && cat data/secrets/target.json`, false)
				work := filepath.Join(s.scratchDir(t), "repos", "work")
				folder := filepath.Join(work, "data", "secrets")
				program := strings.NewReplacer("{h}", work, "{d}", folder, "{f}", filepath.Join(folder, "target.json"), "{r}", "data/secrets/target.json").Replace(form)
				if strings.HasPrefix(name, "git ") {
					program = "git " + program
				}
				run("write", `cd "$scratch/repos/work" && `+program, asksAsDestructive(form))
			})
		}
	}
}

func TestProgramTempStaysOutOfHistory(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	program := `sh -c 'i=0; while [ $i -lt 3000 ]; do : > "$TMPDIR/t$i"; i=$((i+1)); done; printf kept > "$scratch/result.txt"; printf "%s" "$TMPDIR"'`
	s := newProgramHost(t).program(t, program, "")
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	outcome := s.outcome(t, "program-1")
	if outcome.Status != 0 || outcome.Stdout != enginepaths.ProgramTempUnder(s.scratchDir(t)) {
		t.Fatalf("program temp run = %+v", outcome)
	}
	// The command window can settle after the result is delivered.
	testutil.WaitFor(t, "the kept result is recorded", func() bool {
		changed, _ := s.chatFileCounts(t)
		return changed >= 1
	})
	if changed, _ := s.chatFileCounts(t); changed != 1 {
		t.Fatalf("chat files changed = %d, want only the kept result", changed)
	}
	if anchors := s.chatAnchors(t); slices.ContainsFunc(anchors, func(anchor string) bool { return strings.Contains(anchor, "/.tmp") }) {
		t.Fatalf("chat locations = %v include program temp", anchors)
	}
}

func TestApprovedSharedTempRecordsWhatWasTouched(t *testing.T) {
	temp := outsideCommandFolder(t)
	loose := filepath.Join(temp, "loose.txt")
	folder := filepath.Join(temp, "build")
	testutil.FailErr(t, "create the fixture subdirectory", os.Mkdir(folder, 0o700))
	output := filepath.Join(folder, "out.txt")
	program := "printf 'x\\n' > '" + loose + "'; printf 'y\\n' > '" + output + "'; rm '" + loose + "'"
	args := map[string]any{
		"command":            program,
		"capability_request": map[string]any{"write_root": []any{loose, output}},
	}
	s := newProgramHost(t, gate.PostureBalanced).programWithArgs(t, args, wire.CreateSessionRequest{}, "")
	t.Setenv("TMPDIR", temp)
	// One card per call names both declared writes.
	cards := runCommandWithApprovals(t, s, "recommended")
	plan := cards[0].ToolApproval.Plan
	var subjects []string
	for _, subject := range plan.PathSubjects {
		subjects = append(subjects, subject.Path)
	}
	slices.Sort(subjects)
	wantSubjects := []string{loose, output}
	slices.Sort(wantSubjects)
	if plan.Subject.Kind != wire.ApprovalSubjectKindPathAccess || !slices.Equal(subjects, wantSubjects) {
		t.Fatalf("shared temp review = %+v, want subjects %v", plan, wantSubjects)
	}
	if outcome := s.outcome(t, "program-1"); outcome.Status != 0 {
		t.Fatalf("shared temp program = %+v", outcome)
	}
	anchors := s.chatAnchors(t)
	want := []string{outsideRel(t, folder), outsideRel(t, loose)}
	slices.Sort(want)
	if !slices.Equal(anchors, want) {
		t.Fatalf("chat locations = %v, want %v", anchors, want)
	}
	if _, err := os.Stat(loose); !os.IsNotExist(err) {
		t.Fatalf("loose file survived its removal: %v", err)
	}
}

func TestSharedTempRootIsReportedNotCompared(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	temp := outsideCommandFolder(t)
	program := `sh -c 'printf z > "` + filepath.Join(temp, "external.txt") + `"'`
	args := map[string]any{"command": program, "capability_request": map[string]any{"write_root": temp}}
	s := newProgramHost(t, gate.PostureBalanced).programWithArgs(t, args, wire.CreateSessionRequest{}, "")
	t.Setenv("TMPDIR", temp)
	runCommandWithApprovals(t, s, "recommended")
	if outcome := s.outcome(t, "program-1"); outcome.Status != 0 {
		t.Fatalf("shared temp program = %+v", outcome)
	}
	if changed, _ := s.chatFileCounts(t); changed != 0 {
		t.Fatalf("chat files changed = %d, want the whole temp root left uncompared", changed)
	}
	testutil.WaitFor(t, "the shared temp gap is recorded", func() bool { return s.windowGap(t, temp, wire.SourceWindowGapSharedTemp) })
}

func (s *commandProgramSession) scratchDir(t *testing.T) string {
	t.Helper()
	session, err := s.h.Store.Sessions.Get(t.Context(), s.session)
	testutil.FailErr(t, "read session", err)
	dirs, err := s.h.Sessions.Manager.Runner.Execution.SessionDirectories(t.Context(), session)
	testutil.FailErr(t, "resolve session directories", err)
	if dirs.Scratch == "" {
		t.Fatal("missing session scratch directory")
	}
	return dirs.Scratch
}

func (s *commandProgramSession) chatAnchors(t *testing.T) []string {
	t.Helper()
	rows, err := s.h.DB.QueryContext(t.Context(), `SELECT anchor FROM source_chat_locations WHERE session_id = ? ORDER BY anchor`, s.session)
	testutil.FailErr(t, "read chat locations", err)
	defer rows.Close()
	var anchors []string
	for rows.Next() {
		var anchor string
		testutil.FailErr(t, "scan chat location", rows.Scan(&anchor))
		anchors = append(anchors, anchor)
	}
	testutil.FailErr(t, "iterate chat locations", rows.Err())
	return anchors
}

func (s *commandProgramSession) chatFileCounts(t *testing.T) (changed, read int) {
	t.Helper()
	testutil.FailErr(t, "count chat files", s.h.DB.QueryRowContext(t.Context(),
		`SELECT COALESCE(SUM(c.changed), 0), COALESCE(SUM(c.read), 0) FROM source_chat_files c JOIN source_files f ON f.id = c.file_id
		WHERE c.session_id = ? AND f.entry_kind = 'file'`, s.session).Scan(&changed, &read))
	return changed, read
}

// windowGap reports whether a command window recorded folder as not observed for reason.
func (s *commandProgramSession) windowGap(t *testing.T, folder string, reason wire.SourceWindowGapReason) bool {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(folder)
	testutil.FailErr(t, "resolve folder", err)
	var count int
	testutil.FailErr(t, "read window coverage", s.h.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM source_command_window_coverage WHERE path = ? AND coverage = 'not_observed' AND reason = ?`,
		strings.TrimPrefix(filepath.ToSlash(resolved), "/"), string(reason)).Scan(&count))
	return count > 0
}

func outsideRel(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(filepath.Dir(path))
	testutil.FailErr(t, "resolve folder", err)
	return strings.TrimPrefix(filepath.ToSlash(filepath.Join(resolved, filepath.Base(path))), "/")
}
