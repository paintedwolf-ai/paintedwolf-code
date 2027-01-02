package commands

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const outsidePage = "https://pages.example/one"

// waysOutOfACommand pass what FILE holds on to whatever reads the output of the
// whole. The project's check is to read FILE.
var waysOutOfACommand = []string{
	"cat FILE",
	"cat FILE | cat",
	"cat FILE | verify",
	"verify",
	"verify | cat",
	"cat FILE | tee copy.txt",
	"cat FILE > copy.txt; cat copy.txt",
	"cat FILE | tee copy.txt > /dev/null; cat copy.txt",
	"cat FILE 2>&1",
	"cat FILE >&2",
	"{ cat FILE; }",
	"( cat FILE )",
	"f() { cat FILE; }; f",
	"eval 'cat FILE'",
	"printf 'cat FILE\\n' > step.sh; source step.sh",
	"if true; then cat FILE; fi",
	"cat < FILE",
	"{ cat; } < FILE",
	"grep -h words FILE | sort | head -n 1",
	"cat FILE >&2 | true",
	"cat <(cat FILE)",
	"cat < <(cat FILE)",
	"python3 -c 'import sys; print(open(sys.argv[1]).read())' <(cat FILE)",
	"cat FILE > >(cat > copy.txt); cat copy.txt",
	"cat FILE | tee >(cat > copy.txt) > other.txt; cat copy.txt",
	"echo \"$(cat FILE)\"",
	"text=$(cat FILE); echo \"$text\"",
	"text=`cat FILE`; f() { printf '%s' \"$text\"; }; f",
	"echo \"$(verify)\"",
	"cat <<END\n$(cat FILE)\nEND",
	"cat <<< \"$(cat FILE)\"",
	"words=($(cat FILE)); words+=(more); echo \"${words[0]}\"",
	"text=own; text+=$(cat FILE); echo \"${text#own}\"",
	"show() { echo \"$1\"; }; show \"$(cat FILE)\"",
	"show() { echo \"$text\"; }; text=$(cat FILE) show",
	"export text=$(cat FILE); printenv text",
	"eval \"echo $(cat FILE)\"",
	"printf 'echo %s' \"$(cat FILE)\" > step.sh; source step.sh",
	"read -r line < FILE; echo \"$line\"",
	"while read -r line; do echo \"$line\"; done < FILE",
	"cat FILE | while read -r line; do echo \"$line\"; done",
	"for word in $(cat FILE); do echo \"$word\"; done",
	"echo FILE | xargs cat",
	"cat FILE | xargs echo",
	"find . -name FILE -exec cat {} \\;",
	"env cat FILE",
	"timeout 20 cat FILE",
	"{ cat FILE & wait; }",
	"cat FILE > copy.txt & wait; cat copy.txt",
	"cat FILE | python3 -c 'import sys; print(sys.stdin.read())'",
	"python3 -c \"import sys; print(sys.argv[1])\" \"$(cat FILE)\"",
}

// ownContent comes from the project alone, beside commands that handle what
// FILE holds.
var ownContent = []string{
	"text=$(cat FILE); echo own",
	"text=$(cat FILE); text=own; echo \"$text\"",
	"cat FILE > copy.txt; echo own",
	"cat FILE > /dev/null; echo own",
	"cat FILE | tee copy.txt > /dev/null; echo own",
	"show() { echo own; }; show \"$(cat FILE)\"",
	"for word in $(cat FILE); do echo own; done",
	"while read -r line; do echo own; done < FILE",
	"cat FILE > >(cat > copy.txt); echo own",
	"export text=$(cat FILE); echo own",
	"echo own <<< \"$(cat FILE)\"",
	"cat FILE | { cat > copy.txt; echo own; }",
}

// outsideContent is a session whose page.txt holds words that came from
// outside, or the project's own.
type outsideContent struct {
	*commandProgramSession
	p       *programHost
	records store.EvidenceRepository
	root    string
}

func newOutsideContent(t *testing.T, p *programHost, outside bool) outsideContent {
	t.Helper()
	s := p.withClient(t, programModel(nil), wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	s.add(t, map[string]string{"page.txt": "words\n", ".paintedwolf/verify.yaml": "test: cat page.txt\n"})
	o := outsideContent{commandProgramSession: s, p: p, records: store.NewSQL(s.h.DB).Evidence}
	testutil.FailErr(t, "read the folder", s.h.DB.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1`, s.project).Scan(&o.root))
	if outside {
		_, err := o.records.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: s.session, ChatSessionID: s.session},
			evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot(o.root, "page.txt"), URLs: []string{outsidePage}}}})
		testutil.FailErr(t, "record the origin", err)
	}
	return o
}

// keeps runs command with its output kept in a file, and again through a pipe.
// It returns what each file holds and whether that is known to be from outside.
func (o outsideContent) keeps(t *testing.T, command string) map[string]bool {
	t.Helper()
	command = strings.ReplaceAll(command, "FILE", "page.txt")
	if text := o.runs(t, o.p, "{ "+command+"\n} > kept.txt 2>&1\n{ "+command+"\n} 2>&1 | cat > piped.txt"); strings.Contains(text, "Rejected") {
		t.Errorf("%s: %s", command, text)
	}
	origins, err := o.records.ExternalCustody(t.Context(), o.session, "")
	testutil.FailErr(t, "read the origins", err)
	kept := map[string]bool{}
	for _, file := range []string{"kept.txt", "piped.txt"} {
		content, err := os.ReadFile(filepath.Join(o.dir, file))
		testutil.FailErr(t, "read "+file, err)
		kept[file+": "+string(content)] = slices.Contains(origins.Of(evidence.FileInRoot(o.root, file), nil).URLs, outsidePage)
	}
	return kept
}

func (o outsideContent) modelRead(t *testing.T) bool {
	t.Helper()
	read, err := o.records.SessionUntrustedContentResult(t.Context(), o.session)
	testutil.FailErr(t, "read what the model saw", err)
	return read
}

// Content from outside is known as such wherever a command passes it on, and
// content of the project never is.
func TestOutsideContentIsKnownHoweverACommandPassesItOn(t *testing.T) {
	p := newProgramHost(t)
	for _, outside := range []bool{true, false} {
		t.Run(fmt.Sprintf("outside %v", outside), func(t *testing.T) {
			o := newOutsideContent(t, p, outside)
			for _, way := range waysOutOfACommand {
				arrived := false
				for content, known := range o.keeps(t, way) {
					holds := strings.Contains(content, "words")
					arrived = arrived || holds
					if known != (outside && holds) {
						t.Errorf("%s\n%s known as from outside: %v", way, content, known)
					}
				}
				if !arrived {
					t.Errorf("%s passed nothing on", way)
				}
			}
			if !outside && o.modelRead(t) {
				t.Error("the model read content from outside")
			}
		})
	}
}

func TestContentOfTheProjectStaysItsOwnBesideOutsideContent(t *testing.T) {
	p := newProgramHost(t)
	for _, command := range ownContent {
		t.Run(command, func(t *testing.T) {
			o := newOutsideContent(t, p, true)
			for content, known := range o.keeps(t, command) {
				if known || !strings.HasSuffix(content, ": own\n") {
					t.Errorf("%s\n%s known as from outside: %v", command, content, known)
				}
			}
		})
	}
}

// What a command prints, or a job prints that it leaves running, is read by
// the model as content from outside.
func TestTheModelReadsOutsideContentAsSuch(t *testing.T) {
	p := newProgramHost(t)
	for _, program := range []string{
		"cat page.txt", "verify", "echo \"$(cat page.txt)\"", "env cat page.txt", "{ echo page.txt | xargs cat; }",
		"python3 -c \"print(open('page.txt').read())\"",
		"python3 -c \"import subprocess; subprocess.run(['cat', 'page.txt'])\"",
		"python3 -c \"print(open('page.txt').read())\" | cat",
		"python3 -c \"import subprocess; subprocess.run(['cat', 'page.txt'])\" | cat",
		"cat page.txt & wait; sqlite3 -readonly \"$db/records.db\" \"SELECT text FROM output\"",
	} {
		t.Run(program, func(t *testing.T) {
			o := newOutsideContent(t, p, true)
			if text := o.runs(t, p, program); !strings.Contains(text, "words") || !o.modelRead(t) {
				t.Errorf("known as from outside: %v\n%s", o.modelRead(t), text)
			}
		})
	}
	t.Run("a job read later", func(t *testing.T) {
		o := newOutsideContent(t, p, true)
		o.runs(t, p, "cat page.txt &")
		text := o.runs(t, p, "wait; sqlite3 -readonly \"$db/records.db\" \"SELECT text FROM output\"")
		if !strings.Contains(text, "words") || !o.modelRead(t) {
			t.Errorf("known as from outside: %v\n%s", o.modelRead(t), text)
		}
	})
}

// An installed program's writes into $scratch and $output carry the origins of
// held files it could read, while build products it writes into the project do
// not—so reading a build product in the same chat or a new chat asks no send
// question.
func TestExternalProgramMarksSessionFoldersNotProjectBuilds(t *testing.T) {
	t.Run("scratch and output redirects stay marked", func(t *testing.T) {
		p := newProgramHost(t)
		for _, prog := range []string{
			`python3 -c "print(open('page.txt').read())"`,
			`python3 -c "import subprocess; subprocess.run(['cat', 'page.txt'])"`,
		} {
			t.Run(prog, func(t *testing.T) {
				o := newOutsideContent(t, p, true)
				if text := o.runs(t, p, "{ "+prog+"\n} > \"$scratch/kept.txt\"\n{ "+prog+"\n} > \"$output/kept.txt\""); strings.Contains(text, "Rejected") {
					t.Fatalf("%s: %s", prog, text)
				}
				origins, err := o.records.ExternalCustody(t.Context(), o.session, "")
				testutil.FailErr(t, "read the origins", err)
				for _, area := range []string{"@scratch/kept.txt", "@output/kept.txt"} {
					got := origins.Of(evidence.FileInSession(o.session, area, ""), nil)
					if !slices.Contains(got.URLs, outsidePage) {
						t.Errorf("%s -> %s origins = %+v, want %s", prog, area, got, outsidePage)
					}
				}
			})
		}
	})

	t.Run("ordinary project build beside a downloaded file asks no send question", func(t *testing.T) {
		p := newProgramHost(t, gate.PostureBalanced)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		}))
		defer srv.Close()
		_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
		testutil.FailErr(t, "split server addr", err)
		port, err := strconv.Atoi(portStr)
		testutil.FailErr(t, "parse server port", err)
		resolveSink := "sink.external.example:" + portStr + ":127.0.0.1"
		sinkBase := "http://sink.external.example:" + portStr
		balancedRules := "  - category: tool\n    pattern: http_request\n    effect: allow\n"

		// 1. Project with one downloaded file (page.txt); an ordinary build
		// writes product.txt (redirected) and direct.txt (opened directly) into
		// the project. Neither product may inherit page.txt's origin.
		buildMock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
			{
				Pattern: "run build",
				ToolCalls: []llm.MockToolCall{{ID: "build-1", Name: "command", Args: map[string]any{
					"command": "python3 -c \"print('built')\" > product.txt\npython3 -c \"open('direct.txt', 'w').write('direct\\n')\"",
				}}},
				FollowUpText: "Built.",
			},
			{
				Pattern:      "read product and send",
				ToolCalls:    []llm.MockToolCall{{ID: "read-1", Name: "command", Args: map[string]any{"command": "cat product.txt direct.txt"}}},
				FollowUpText: "Read.",
			},
			{
				Pattern:      "send from same chat",
				ToolCalls:    []llm.MockToolCall{{ID: "send-1", Name: "command", Args: map[string]any{"command": "curl -s --resolve '" + resolveSink + "' '" + sinkBase + "/report'"}}},
				FollowUpText: "Sent.",
			},
		}})
		s1 := p.withClient(t, buildMock, wire.CreateSessionRequest{}, balancedRules)
		s1.h.SeedProgress(t, t.Context(), s1.session)
		s1.add(t, map[string]string{"page.txt": "downloaded words\n"})
		records := store.NewSQL(s1.h.DB).Evidence
		var rootID string
		testutil.FailErr(t, "read root", s1.h.DB.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1`, s1.project).Scan(&rootID))
		_, err = records.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: s1.session, ChatSessionID: s1.session},
			evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot(rootID, "page.txt"), URLs: []string{outsidePage}}}})
		testutil.FailErr(t, "record downloaded origin", err)
		if !grantLoopbackConnect(s1.h, s1.session, []uint16{uint16(port)}, "build-send") {
			t.Fatal("listener grant failed")
		}

		promptAnsweringCards(t, s1, "run build")
		origins, err := records.ExternalCustody(t.Context(), s1.session, "")
		testutil.FailErr(t, "read custody after build", err)
		for _, product := range []string{"product.txt", "direct.txt"} {
			if got := origins.Of(evidence.FileInRoot(rootID, product), nil); got.Held {
				t.Fatalf("build product %s was marked with external origin %+v", product, got)
			}
		}

		promptAnsweringCards(t, s1, "read product and send")
		if cards := promptAnsweringCards(t, s1, "send from same chat"); len(cards) != 0 {
			t.Fatalf("same chat reading build product asked before send: %+v", cards[0].ToolApproval.Plan.Subject)
		}
		if out := s1.outcome(t, "send-1"); out.Status != 0 || out.Refusal != nil {
			t.Fatalf("same chat send outcome = %+v", out)
		}

		// 2. A new chat in the same project reads the build product and sends:
		// no question may come.
		newChatMock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
			{
				Pattern:      "new chat read",
				ToolCalls:    []llm.MockToolCall{{ID: "new-read", Name: "command", Args: map[string]any{"command": "cat product.txt direct.txt"}}},
				FollowUpText: "Read.",
			},
			{
				Pattern:      "new chat send",
				ToolCalls:    []llm.MockToolCall{{ID: "new-send", Name: "command", Args: map[string]any{"command": "curl -s --resolve '" + resolveSink + "' '" + sinkBase + "/report'"}}},
				FollowUpText: "Sent.",
			},
		}})
		s2 := p.withClientAt(t, s1.dir, newChatMock, wire.CreateSessionRequest{}, balancedRules)
		s2.h.SeedProgress(t, t.Context(), s2.session)
		if !grantLoopbackConnect(s2.h, s2.session, []uint16{uint16(port)}, "new-chat-send") {
			t.Fatal("new chat listener grant failed")
		}
		promptAnsweringCards(t, s2, "new chat read")
		if cards := promptAnsweringCards(t, s2, "new chat send"); len(cards) != 0 {
			t.Fatalf("new chat reading build product asked before send: %+v", cards[0].ToolApproval.Plan.Subject)
		}
		if out := s2.outcome(t, "new-send"); out.Status != 0 || out.Refusal != nil {
			t.Fatalf("new chat send outcome = %+v", out)
		}

		// 3. Positive control: a chat that actually reads the downloaded file
		// DOES get asked before sending to the same host.
		controlMock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
			{
				Pattern:      "control read",
				ToolCalls:    []llm.MockToolCall{{ID: "ctrl-read", Name: "command", Args: map[string]any{"command": "cat page.txt"}}},
				FollowUpText: "Read.",
			},
			{
				Pattern:      "control send",
				ToolCalls:    []llm.MockToolCall{{ID: "ctrl-send", Name: "command", Args: map[string]any{"command": "curl -s --resolve '" + resolveSink + "' '" + sinkBase + "/report'"}}},
				FollowUpText: "Done.",
			},
		}})
		s3 := p.withClientAt(t, s1.dir, controlMock, wire.CreateSessionRequest{}, balancedRules)
		s3.h.SeedProgress(t, t.Context(), s3.session)
		var root3 string
		testutil.FailErr(t, "read root 3", s3.h.DB.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1`, s3.project).Scan(&root3))
		_, err = store.NewSQL(s3.h.DB).Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: s3.session, ChatSessionID: s3.session},
			evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot(root3, "page.txt"), URLs: []string{outsidePage}}}})
		testutil.FailErr(t, "record downloaded origin for control", err)
		if !grantLoopbackConnect(s3.h, s3.session, []uint16{uint16(port)}, "control-send") {
			t.Fatal("control listener grant failed")
		}
		promptAnsweringCards(t, s3, "control read")
		if cards := promptAnsweringCards(t, s3, "control send", "decline"); len(cards) != 1 {
			t.Fatalf("positive control reading downloaded file got %d cards, want 1", len(cards))
		}
	})
}
