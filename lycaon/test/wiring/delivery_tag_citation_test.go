package wiring

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var deliveryTagRE = regexp.MustCompile(`\[(read#[0-9]+) ([^\]\n]+)\]`)

// newestToolContent returns what the provider request carries for the newest result.
func newestToolContent(req modelcall.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if msg := req.Messages[i]; msg.Role == wire.MessageRoleTool {
			return msg.Content
		}
	}
	return ""
}

func deliveryTagSession(t *testing.T, script *CitableScriptLLM, files ...map[string]string) (*Harness, string) {
	t.Helper()
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	h := BuildForTest(t, WithLLMClient(script))
	dir := t.TempDir()
	testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("first note\nsecond note\n"), 0o644))
	testutil.FailErr(t, "seed lines", os.WriteFile(filepath.Join(dir, "lines.txt"), []byte("alpha\nbravo\ncharlie\ndelta\n"), 0o644))
	testutil.FailErr(t, "seed body", os.WriteFile(filepath.Join(dir, "body.txt"), []byte("first row of the body\nsecond row of the body\nthird row of the body\nfourth row of the body\n"), 0o644))
	for _, more := range files {
		for name, text := range more {
			path := filepath.Join(dir, name)
			testutil.FailErr(t, "make the folder of "+name, os.MkdirAll(filepath.Dir(path), 0o755))
			testutil.FailErr(t, "seed "+name, os.WriteFile(path, []byte(text), 0o644))
		}
	}
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	return h, sess.ID
}

// Numbered output, plain sections and byte-preserving pipelines identify the source
// spans they delivered. The pipeline also keeps its command handle.
func TestDeliveryTagsStateCoverageThroughTheRealPath(t *testing.T) {
	var numbered, section, piped, copied string
	script := &CitableScriptLLM{Steps: []CitableStep{
		{Command: "cat -n notes.txt"},
		{Text: func(req modelcall.CompletionRequest) string {
			numbered = newestToolContent(req)
			return ""
		}, Command: "sed -n '2,3p' lines.txt"},
		{Text: func(req modelcall.CompletionRequest) string {
			section = newestToolContent(req)
			return ""
		}, Command: "cat -n lines.txt | sed -n '2,3p'"},
		{Text: func(req modelcall.CompletionRequest) string {
			piped = newestToolContent(req)
			if match := deliveryTagRE.FindStringSubmatch(section); match != nil {
				copied = match[0]
			}
			return "The note is second [notes.txt:2], and the section holds bravo " + copied + "."
		}},
	}}
	h, session := deliveryTagSession(t, script)
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "read the files")
	testutil.FailErr(t, "prompt", err)

	tags := deliveryTagRE.FindAllStringSubmatch(numbered, -1)
	if len(tags) != 1 || tags[0][2] != "notes.txt:1-2" || !strings.Contains(numbered, "second note") {
		t.Fatalf("cat -n tags = %q in %s", tags, numbered)
	}
	if !strings.Contains(numbered, "2\tsecond note") {
		t.Fatalf("stdout changed: %s", numbered)
	}
	tags = deliveryTagRE.FindAllStringSubmatch(section, -1)
	if len(tags) != 1 || tags[0][2] != "lines.txt:2-3" {
		t.Fatalf("sed -n tags = %q in %s", tags, section)
	}
	tags = deliveryTagRE.FindAllStringSubmatch(piped, -1)
	if len(tags) != 1 || tags[0][2] != "lines.txt:2-3" || !strings.Contains(piped, "command#") ||
		!strings.Contains(piped, "     2\tbravo") {
		t.Fatalf("pipeline did not deliver its source tag and command handle: %s", piped)
	}

	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "read messages", err)
	var last wire.Message
	for _, msg := range msgs {
		if msg.Role == wire.MessageRoleAssistant && len(msg.ToolCalls) == 0 && !wire.IsAgentNoteMessage(msg) {
			last = msg
		}
	}
	g := last.Grounding
	if g == nil || !g.Traced || g.HostAssembled || g.EvidenceOptional {
		t.Fatalf("closeout %q grounding = %+v", last.Content, g)
	}
	verdicts := map[string]string{}
	for _, cited := range g.CitedEvidence {
		verdicts[cited.Path] = string(cited.Verdict)
	}
	if verdicts["notes.txt"] != "traced" || verdicts["lines.txt"] != "traced" {
		t.Fatalf("verdicts = %v, citations %+v", verdicts, g.CitedEvidence)
	}
	if strings.Contains(last.Content, copied) {
		t.Fatalf("the copied tag was not presented as a citation: %q", last.Content)
	}
}

// A check passes its input and its output on, so a read that verify judges or
// runs proves the lines that the same read proves without it, and the host
// takes a citation of them.
func TestAVerifiedReadProvesItsLines(t *testing.T) {
	reads := []struct{ command, lines string }{
		{"cat -n notes.txt | verify", "notes.txt:1-2"},
		{"echo first; cat -n lines.txt | sed -n '2,3p' | verify", "lines.txt:2-3"},
		{"cat -n body.txt | verify | sed -n '3,4p'", "body.txt:3-4"},
		{"verify", "main.txt:1-2"},
		{"verify | sed -n '2p'", "main.txt:2"},
	}
	shown := make([]string, len(reads))
	var steps []CitableStep
	for i := range reads {
		step := CitableStep{Command: reads[i].command}
		if i > 0 {
			step.Text = func(req modelcall.CompletionRequest) string {
				shown[i-1] = newestToolContent(req)
				return ""
			}
		}
		steps = append(steps, step)
	}
	script := &CitableScriptLLM{Steps: append(steps, CitableStep{Text: func(req modelcall.CompletionRequest) string {
		shown[len(reads)-1] = newestToolContent(req)
		return "The second note stands in [notes.txt:2], and bravo in [lines.txt:2]."
	}})}
	h, session := deliveryTagSession(t, script, map[string]string{
		"main.txt": "one\ntwo\n",
		filepath.Join(settingsoverlay.DirName(), "verify.yaml"): "test: \"cat -n main.txt\"\n",
	})
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "read the files")
	testutil.FailErr(t, "prompt", err)
	for i, read := range reads {
		if tags := deliveryTagRE.FindAllStringSubmatch(shown[i], -1); len(tags) != 1 || tags[0][2] != read.lines {
			t.Errorf("%s shows lines %q, want %s: %s", read.command, tags, read.lines, shown[i])
		}
	}
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "read messages", err)
	traced := map[string]string{}
	for _, msg := range msgs {
		if msg.Grounding != nil {
			for _, cited := range msg.Grounding.CitedEvidence {
				traced[cited.Path] = string(cited.Verdict)
			}
		}
	}
	if traced["notes.txt"] != "traced" || traced["lines.txt"] != "traced" {
		t.Errorf("verdicts of the citations = %v", traced)
	}
}

// `cat -n` keeps counting across files, so a later file's printed numbers are not its
// lines. Its tag states the real range, and a coordinate inside that range is refused
// until an excerpt verifies it. The script's second answer is reached only by that refusal.
func TestNumberedReadOfSeveralFilesKeepsLaterFilesUnnumbered(t *testing.T) {
	var printed string
	script := &CitableScriptLLM{Steps: []CitableStep{
		{Command: "cat -n notes.txt body.txt"},
		{Text: func(req modelcall.CompletionRequest) string {
			printed = newestToolContent(req)
			return "The note is second [notes.txt:2], and the body opens with the third printed row [body.txt:3]."
		}},
		{Text: func(modelcall.CompletionRequest) string {
			return `[cite: c2 => body.txt:2 "second row of the body"]`
		}},
	}}
	h, session := deliveryTagSession(t, script)
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "read the files")
	testutil.FailErr(t, "prompt", err)
	tags := deliveryTagRE.FindAllStringSubmatch(printed, -1)
	if len(tags) != 2 || tags[0][2] != "notes.txt:1-2" || tags[1][2] != "body.txt:1-4" {
		t.Fatalf("tags = %q in %s", tags, printed)
	}
	if !strings.Contains(printed, "3\tfirst row of the body") {
		t.Fatalf("stdout changed: %s", printed)
	}
	if script.next != len(script.Steps) {
		t.Fatalf("a printed number from a later file was accepted after %d of %d steps", script.next, len(script.Steps))
	}
	g := lastAnswerGrounding(t, h, session)
	if g == nil || !g.Traced || g.HostAssembled {
		t.Fatalf("grounding = %+v", g)
	}
	verdicts := map[string]string{}
	for _, cited := range g.CitedEvidence {
		verdicts[fmt.Sprintf("%s:%d", cited.Path, cited.Line)] = string(cited.Verdict)
	}
	if verdicts["body.txt:2"] != "matched" || verdicts["notes.txt:2"] != "traced" {
		t.Fatalf("verdicts = %v", verdicts)
	}
}

// The same delivery still supports what needs no count: a verified excerpt and the handle.
func TestLaterFileOfNumberedReadCitesByExcerptAndHandle(t *testing.T) {
	script := &CitableScriptLLM{Steps: []CitableStep{
		{Command: "cat -n notes.txt body.txt"},
		{Text: func(req modelcall.CompletionRequest) string {
			tags := deliveryTagRE.FindAllStringSubmatch(newestToolContent(req), -1)
			return `The body continues [body.txt:2 "second row of the body"], as read [` + tags[1][1] + `].`
		}},
	}}
	h, session := deliveryTagSession(t, script)
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "read the files")
	testutil.FailErr(t, "prompt", err)
	g := lastAnswerGrounding(t, h, session)
	if script.next != len(script.Steps) || g == nil || !g.Traced || g.HostAssembled || len(g.CitedEvidence) != 2 {
		t.Fatalf("steps %d, grounding %+v", script.next, g)
	}
}

// `grep -n` prints each line's own number beside its path, however many files it reads.
func TestNumberedSearchOfSeveralFilesKeepsItsLines(t *testing.T) {
	script := &CitableScriptLLM{Steps: []CitableStep{
		{Command: "grep -n -e second -e bravo notes.txt lines.txt"},
		{Text: func(modelcall.CompletionRequest) string {
			return "The note is second [notes.txt:2], and the section holds bravo [lines.txt:2]."
		}},
	}}
	h, session := deliveryTagSession(t, script)
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "search the files")
	testutil.FailErr(t, "prompt", err)
	g := lastAnswerGrounding(t, h, session)
	if script.next != len(script.Steps) || g == nil || !g.Traced || g.HostAssembled || len(g.CitedEvidence) != 2 {
		t.Fatalf("grep coordinates: steps %d, grounding %+v", script.next, g)
	}
}

func lastAnswerGrounding(t *testing.T, h *Harness, session string) *wire.CitationGrounding {
	t.Helper()
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "read messages", err)
	var last wire.Message
	for _, msg := range msgs {
		if msg.Role == wire.MessageRoleAssistant && len(msg.ToolCalls) == 0 && !wire.IsAgentNoteMessage(msg) {
			last = msg
		}
	}
	return last.Grounding
}

// Transformed output still has a command handle. File coordinates need a mapped source span.
func TestPipelineCoordinateRepairsThroughACommandExcerpt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		excerpt     string
		delivery    string
		wantMatched bool
	}{
		{name: "verified excerpt", excerpt: "second row of the body", delivery: "second row of the body", wantMatched: true},
		{name: "cross-line excerpt", excerpt: "bravo charlie", delivery: "bravo\n     3\tcharlie", wantMatched: true},
		{name: "sub-floor excerpt", excerpt: "bravo", delivery: "bravo"},
		{name: "envelope reference", excerpt: "output:program-source:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var delivered string
			script := &CitableScriptLLM{Steps: []CitableStep{
				{Command: "cat -n lines.txt body.txt | sed -n '2,6p' | tr '[:upper:]' '[:lower:]'"},
				{Text: func(req modelcall.CompletionRequest) string {
					delivered = newestToolContent(req)
					return "The pipeline printed [lines.txt:2]."
				}},
				{Text: func(modelcall.CompletionRequest) string {
					return fmt.Sprintf("The pipeline printed [command#1 %q].", tc.excerpt)
				}},
			}}
			h, session := deliveryTagSession(t, script)
			_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "read the files")
			testutil.FailErr(t, "prompt", err)
			if script.next != len(script.Steps) {
				t.Fatalf("the bare coordinate was accepted after %d of %d steps", script.next, len(script.Steps))
			}
			if !strings.Contains(delivered, "[command#1]") {
				t.Fatalf("pipeline did not deliver command#1: %s", delivered)
			}
			visible := tc.delivery
			if visible == "" {
				if strings.Contains(delivered, tc.excerpt) {
					t.Fatalf("pipeline delivered envelope reference %q: %s", tc.excerpt, delivered)
				}
			} else if !strings.Contains(delivered, visible) {
				t.Fatalf("pipeline did not deliver %q: %s", visible, delivered)
			}
			g := lastAnswerGrounding(t, h, session)
			if g == nil {
				t.Fatal("missing grounding result")
			}
			if tc.wantMatched {
				if !g.Traced || g.HostAssembled || len(g.CitedEvidence) != 1 {
					t.Fatalf("grounding = %+v", g)
				}
				if cited := g.CitedEvidence[0]; cited.Handle != "command#1" || cited.Excerpt != tc.excerpt || cited.Verdict != wire.CitationVerdictMatched {
					t.Fatalf("cited evidence = %+v, want command#1 with matched excerpt %q", cited, tc.excerpt)
				}
				return
			}
			if g.Traced || !g.HostAssembled || g.HintCode != policycode.InvestHandleNotObserved.String() {
				t.Fatalf("grounding = %+v, want refusal of unsupported command excerpt", g)
			}
			for _, cited := range g.CitedEvidence {
				if cited.Excerpt == tc.excerpt && cited.Verdict != wire.CitationVerdictUnverifiable {
					t.Fatalf("cited evidence = %+v, want unsupported excerpt refused", cited)
				}
			}
		})
	}
}

// A host operation that returns source windows records them from its own result, so a
// window cites by its handle and by path. Operations that return no source text keep
// only their command handle.
func TestProgramOperationWindowsAreCitableThroughTheRealPath(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	const source = "package audit\n\n// Alpha adds one.\nfunc Alpha(n int) int {\n\treturn n + 1\n}\n"
	var windowResult, listResult, countResult string
	var handle, path, lines string
	script := &CitableScriptLLM{Steps: []CitableStep{
		{Command: "cat audit.go"},
		{Text: func(req modelcall.CompletionRequest) string {
			windowResult = newestToolContent(req)
			return ""
		}, Command: "ls ."},
		{Text: func(req modelcall.CompletionRequest) string {
			listResult = newestToolContent(req)
			return ""
		}, Command: "wc -l audit.go"},
		{Text: func(req modelcall.CompletionRequest) string {
			countResult = newestToolContent(req)
			if match := deliveryTagRE.FindStringSubmatch(windowResult); match != nil {
				handle = match[1]
				path, lines, _ = strings.Cut(match[2], ":")
			}
			first, _, _ := strings.Cut(lines, "-")
			return "Alpha is in the window [" + handle + ":" + first + "], which also cites by path [" + path + ":" + first + "]."
		}},
	}}
	h := BuildForTest(t, WithLLMClient(script))
	dir := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "audit.go"), []byte(source), 0o644))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "read the file")
	testutil.FailErr(t, "prompt", err)

	if handle == "" || path != "audit.go" {
		t.Fatalf("cat gave no window tag: %s", windowResult)
	}
	for name, result := range map[string]string{"ls": listResult, "wc": countResult} {
		if deliveryTagRE.MatchString(result) || !strings.Contains(result, "command#") {
			t.Fatalf("%s should hold only its command handle: %.300s", name, result)
		}
	}
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read messages", err)
	var last wire.Message
	for _, msg := range msgs {
		if msg.Role == wire.MessageRoleAssistant && len(msg.ToolCalls) == 0 && !wire.IsAgentNoteMessage(msg) {
			last = msg
		}
	}
	g := last.Grounding
	if g == nil || !g.Traced || g.HostAssembled || g.HintCode != "" || len(g.CitedEvidence) == 0 {
		t.Fatalf("closeout %q grounding = %+v", last.Content, g)
	}
	for _, cited := range g.CitedEvidence {
		if cited.Path != path || cited.Handle != handle {
			t.Fatalf("citation %+v, want %s on %s", cited, handle, path)
		}
	}
}

func TestPrintedPipelineLineSupportsReadCitation(t *testing.T) {
	for _, command := range []string{
		"cat -n body.txt | grep -v fourth",
		"head -n 5 body.txt | nl -ba",
	} {
		t.Run(command, func(t *testing.T) {
			var printed string
			script := &CitableScriptLLM{Steps: []CitableStep{
				{Command: command},
				{Text: func(req modelcall.CompletionRequest) string {
					printed = newestToolContent(req)
					return `The second row identifies the body [read#1:2 "second row of the body"].`
				}},
			}}
			h, session := deliveryTagSession(t, script)
			_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "read the second row")
			testutil.FailErr(t, "prompt", err)
			if !strings.Contains(printed, "2\tsecond row of the body") {
				t.Fatalf("missing numbered row in provider result %q", printed)
			}
			g := lastAnswerGrounding(t, h, session)
			if g == nil || !g.Traced || g.HostAssembled || len(g.CitedEvidence) != 1 {
				t.Fatalf("printed %q, grounding %+v", printed, g)
			}
			cited := g.CitedEvidence[0]
			if cited.Path != "body.txt" || cited.Line != 2 || cited.Verdict != "matched" {
				t.Fatalf("printed %q, citation %+v", printed, cited)
			}
		})
	}
}
