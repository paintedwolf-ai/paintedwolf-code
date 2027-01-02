package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func outsideCommandFolder(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "home directory", err)
	if hostHome := os.Getenv("PW_TEST_HOST_HOME"); hostHome != "" {
		home = hostHome
	}
	//nolint:usetesting // Must reside under the user home directory outside the project and system temp roots.
	folder, err := os.MkdirTemp(home, "paintedwolf-command-outside-*")
	testutil.FailErr(t, "outside folder", err)
	t.Cleanup(func() { _ = os.RemoveAll(folder) })
	return folder
}

func runCommandWithApprovals(t *testing.T, s *commandProgramSession, options ...string) []wire.CheckpointEvent {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.prompt(t.Context()) }()
	kind := wire.CheckpointKindToolApproval
	var checkpoints []wire.CheckpointEvent
	var runErr error
	testutil.WaitFor(t, "the command ends, answering its approvals", func() bool {
		select {
		case runErr = <-done:
			return true
		default:
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
		if err != nil || len(pending) == 0 {
			return false
		}
		for _, checkpoint := range pending {
			if len(checkpoints) >= len(options) {
				t.Fatalf("unexpected approval card: %+v", checkpoint.ToolApproval.Plan)
			}
			checkpoints = append(checkpoints, checkpoint)
			option := options[len(checkpoints)-1]
			if option == "decline" {
				_, err := s.h.Sessions.Checkpoints.ResolveCheckpoint(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, kind, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "decline approval", err)
				continue
			}
			plan := checkpoint.ToolApproval.Plan
			option, folder := strings.CutSuffix(option, "/folder")
			switch option {
			case "recommended":
				option = plan.RecommendedOptionID
			case "once":
				option = onceOptionID(plan)
			}
			if !slices.ContainsFunc(plan.Options, func(candidate wire.ApprovalOption) bool { return candidate.ID == option }) {
				t.Fatalf("approval option %q missing from plan: %+v", option, plan)
			}
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, option,
				hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, folder)))
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	testutil.FailErr(t, "complete command", runErr)
	if len(checkpoints) != len(options) {
		plans := make([]wire.ApprovalPlan, 0, len(checkpoints))
		for _, checkpoint := range checkpoints {
			plans = append(plans, checkpoint.ToolApproval.Plan)
		}
		outcome := s.outcome(t, "program-1")
		if outcome.Refusal != nil {
			t.Logf("refusal detail: %+v", *outcome.Refusal)
		}
		t.Fatalf("approval cards = %d, want %d; plans: %+v; outcome: %+v", len(checkpoints), len(options), plans, outcome)
	}
	return checkpoints
}

func TestNativeOutsideReadDeclineRetainsTypedRefusal(t *testing.T) {
	p := newProgramHost(t)
	outside := outsideCommandFolder(t)
	file := filepath.Join(outside, "private.txt")
	testutil.FailErr(t, "seed private file", os.WriteFile(file, []byte("not delivered"), 0o600))
	s := p.program(t, "printf 'before\\n'; cat '"+file+"'", "")
	runCommandWithApprovals(t, s, "decline")
	outcome := s.outcome(t, "program-1")
	if outcome.Refusal == nil || outcome.Refusal.Code == "" || outcome.Stdout != "before\n" || outcome.Status == 0 {
		t.Fatalf("declined read lost its typed refusal or partial result: %+v", outcome)
	}
}

func TestNativeOutsideWriteUsesAdmittedFolder(t *testing.T) {
	p := newProgramHost(t)
	outside := outsideCommandFolder(t)
	destination := filepath.Join(outside, "copied.txt")
	s := p.program(t, "cp notes.txt '"+destination+"'", "")
	cards := runCommandWithApprovals(t, s, "recommended")
	if !slices.Contains(cards[0].ToolApproval.Plan.Reasons, wire.GateOutsideRootsWrite) {
		t.Fatalf("outside write did not reach approval: %+v", cards[0].ToolApproval.Plan)
	}
	if got := s.outcome(t, "program-1"); got.Status != 0 {
		t.Fatalf("approved native write = %+v", got)
	}
	data, err := os.ReadFile(destination)
	testutil.FailErr(t, "read copied file", err)
	if string(data) != "first note\nsecond note\n" {
		t.Fatalf("copied bytes = %q", data)
	}
}

// TestDeletesInBracesNameEveryPath deletes a scratch folder and one outside the
// project, written as one pair of braces. Whatever asks, a yes covers only what
// a card named, and a rule about the second path holds.
func TestDeletesInBracesNameEveryPath(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	askTool := func(tool string) []settings.ApprovalRule {
		return []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: tool, Effect: settings.ApprovalEffectAsk}}
	}
	for _, tc := range []struct {
		name, program string
		rules         func(kept string) []settings.ApprovalRule
		granted, held bool
	}{
		{name: "outside path", program: "rm"},
		{name: "rule on the operation", program: "rm", rules: func(string) []settings.ApprovalRule { return askTool("delete") }},
		{name: "rule on command", program: "rm", rules: func(string) []settings.ApprovalRule { return askTool("command") }},
		{name: "requested folder", program: "rm", granted: true},
		{name: "requested folder and rule on command", program: "rm", granted: true, rules: func(string) []settings.ApprovalRule { return askTool("command") }},
		{name: "external program", program: "/bin/rm", granted: true, rules: func(string) []settings.ApprovalRule { return askTool("command") }},
		{name: "second path denied", program: "rm", held: true, rules: func(kept string) []settings.ApprovalRule {
			return []settings.ApprovalRule{{Category: settings.ApprovalCategoryPath, Pattern: kept, Effect: settings.ApprovalEffectDeny}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside := outsideCommandFolder(t)
			kept := filepath.Join(outside, "kept")
			testutil.FailErr(t, "create the outside folder", os.Mkdir(kept, 0o700))
			var rules []settings.ApprovalRule
			if tc.rules != nil {
				rules = tc.rules(kept)
			}
			testutil.FailErr(t, "save approval rules", p.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureBalanced, Rules: rules}))
			args := map[string]any{"command": `mkdir -p "$scratch/build"; ` + tc.program + ` -rf {$scratch/build,` + kept + `}; ls "$scratch"`}
			if tc.granted {
				args["capability_request"] = map[string]any{"write_root": outside}
			}
			s := p.programWithArgs(t, args, wire.CreateSessionRequest{}, "")
			var targets []wire.ApprovalTarget
			named := false
			runCommandApprovingAll(t, s, func(plan wire.ApprovalPlan) {
				targets = append(targets, plan.Subject.Targets...)
				if _, err := os.Lstat(kept); err == nil && slices.ContainsFunc(plan.Subject.Targets, func(target wire.ApprovalTarget) bool {
					return targetNamesPath(target, kept)
				}) {
					named = true
				}
			})
			_, statErr := os.Lstat(kept)
			outcome := s.outcome(t, "program-1")
			if tc.held {
				if statErr != nil {
					t.Fatalf("the rule did not hold the second path: %v", statErr)
				}
				if outcome.Refusal == nil || outcome.Refusal.Code != policycode.ApprovalRuleDenied.String() || outcome.Refusal.Details["rule_pattern"] != kept {
					t.Fatalf("the rule is not the reason of the refusal: %+v", outcome.Refusal)
				}
				return
			}
			if !os.IsNotExist(statErr) || strings.Contains(outcome.Stdout, "build") {
				t.Fatalf("the delete left something: %v, outcome=%+v", statErr, outcome)
			}
			if !named {
				t.Fatalf("%s was deleted, and no card asked for it while it was there: %+v", kept, targets)
			}
		})
	}
}

// targetNamesPath reports whether a card's target is the path, or a command
// with exactly that path among its words.
func targetNamesPath(target wire.ApprovalTarget, path string) bool {
	return slices.Contains(strings.FieldsFunc(target.Label, func(r rune) bool {
		return strings.ContainsRune(" \n;,{}'\"", r)
	}), path)
}

func TestDeclaredAbsentWriteRootCreatesOnlyAfterApproval(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, answer := range []string{"decline", "recommended"} {
		t.Run(answer, func(t *testing.T) {
			root := filepath.Join(outsideCommandFolder(t), "new")
			destination := filepath.Join(root, "copied.txt")
			s := p.programWithArgs(t, map[string]any{
				"command":            "cp notes.txt '" + destination + "'",
				"capability_request": map[string]any{"write_root": root + "/"},
			}, wire.CreateSessionRequest{}, "")
			cards := runCommandWithApprovals(t, s, answer)
			plan := cards[0].ToolApproval.Plan
			targets, subjects := plan.Subject.Targets, plan.PathSubjects
			if len(targets) != 1 || targets[0].Label != root || len(subjects) != 1 || !subjects[0].Folder ||
				!slices.Contains(subjects[0].Create, root) {
				t.Fatalf("approval did not disclose the exact folder creation: %+v %+v", targets, subjects)
			}
			if answer == "decline" {
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatalf("declined folder was created: %v", err)
				}
				return
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 {
				t.Fatalf("command did not use the new folder: %+v", got)
			}
			info, err := os.Lstat(root)
			testutil.FailErr(t, "stat approved folder", err)
			if !info.IsDir() || info.Mode().Perm() != 0o700 {
				t.Fatalf("approved folder mode = %v", info.Mode())
			}
			data, err := os.ReadFile(destination)
			testutil.FailErr(t, "read confined command output", err)
			if string(data) != "first note\nsecond note\n" {
				t.Fatalf("copied bytes = %q", data)
			}
		})
	}
}

func TestNativeChildrenReceiveCommandPathCapabilityRequests(t *testing.T) {
	p := newProgramHost(t)
	outside := outsideCommandFolder(t)
	file := filepath.Join(outside, "id_ed25519")
	testutil.FailErr(t, "seed capability input", os.WriteFile(file, []byte("capability bytes\n"), 0o600))
	for _, tc := range []struct {
		name, command, field, grant string
		want                        string
		subject                     wire.ApprovalSubjectKind
		answers                     []string
	}{
		{name: "read_path", command: "cat '" + file + "'", field: "read_path", grant: file, want: "capability bytes\n", subject: wire.ApprovalSubjectKindPathAccess, answers: []string{"recommended"}},
		{name: "write_root", command: "cp notes.txt '" + filepath.Join(outside, "output.txt") + "'", field: "write_root", grant: outside, subject: wire.ApprovalSubjectKindPathAccess, answers: []string{"recommended"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.programWithArgs(t, map[string]any{
				"command":            tc.command,
				"capability_request": map[string]any{tc.field: tc.grant},
			}, wire.CreateSessionRequest{}, "")
			cards := runCommandWithApprovals(t, s, tc.answers...)
			if !slices.ContainsFunc(cards, func(card wire.CheckpointEvent) bool {
				plan := card.ToolApproval.Plan
				return plan.Subject.Kind == tc.subject && slices.ContainsFunc(plan.Subject.Targets, func(target wire.ApprovalTarget) bool {
					return target.Label == tc.grant
				})
			}) {
				plans := make([]wire.ApprovalPlan, len(cards))
				for i, card := range cards {
					plans[i] = card.ToolApproval.Plan
				}
				t.Fatalf("%s was not reviewed by native child: %+v", tc.field, plans)
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != tc.want {
				t.Fatalf("%s native child = %+v", tc.field, got)
			}
		})
	}
}

func TestNativeCommandApprovalCardCounts(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			p.usePosture(t, posture)
			contained := p.program(t, "cat notes.txt", "")
			runCommandWithApprovals(t, contained)
			if got := contained.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "first note\nsecond note\n" {
				t.Fatalf("contained read = %+v", got)
			}

			scratch := p.program(t, "cp notes.txt \"$scratch\"/copied.txt", "")
			if posture == gate.PostureStrict {
				runCommandWithApprovals(t, scratch, "recommended")
			} else {
				runCommandWithApprovals(t, scratch)
			}
			if got := scratch.outcome(t, "program-1"); got.Status != 0 {
				t.Fatalf("scratch write = %+v", got)
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "local service\n") }))
			t.Cleanup(server.Close)
			parsed, err := url.Parse(server.URL)
			testutil.FailErr(t, "parse local server", err)
			port, err := strconv.ParseUint(parsed.Port(), 10, 16)
			testutil.FailErr(t, "parse local port", err)

			granted := p.program(t, "curl -s '"+server.URL+"'", "")
			if !grantLoopbackConnect(granted.h, granted.session, []uint16{uint16(port)}, "granted-listener") {
				t.Fatal("listener grant failed")
			}
			runCommandWithApprovals(t, granted)
			if got := granted.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "local service\n" {
				t.Fatalf("granted service = %+v", got)
			}

			foreign := p.program(t, "curl -s '"+server.URL+"'; curl -s '"+server.URL+"'", "")
			switch posture {
			case gate.PostureStrict:
				runCommandWithApprovals(t, foreign, "recommended")
			case gate.PostureBalanced:
				runCommandWithApprovals(t, foreign, "recommended")
			default:
				runCommandWithApprovals(t, foreign)
			}
			if got := foreign.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "local service\nlocal service\n" {
				t.Fatalf("foreign service = %+v", got)
			}
		})
	}
}

func TestNativeOutsideReadUsesFolderApprovalAndAdmittedPathFrame(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		for _, choice := range []struct {
			name    string
			options []string
		}{
			{name: "once", options: []string{"once", "once"}},
			{name: "chat", options: []string{"recommended/folder"}},
		} {
			t.Run(string(posture)+"/"+choice.name, func(t *testing.T) {
				p.usePosture(t, posture)
				outside := outsideCommandFolder(t)
				first, second := filepath.Join(outside, "first.txt"), filepath.Join(outside, "second.txt")
				testutil.FailErr(t, "seed first file", os.WriteFile(first, []byte("first outside\n"), 0o600))
				testutil.FailErr(t, "seed second file", os.WriteFile(second, []byte("second outside\n"), 0o600))
				s := p.program(t, "cat '"+first+"'; cat '"+second+"'", "")
				cards := runCommandWithApprovals(t, s, choice.options...)
				plan := cards[0].ToolApproval.Plan
				face := slices.IndexFunc(plan.Options, func(option wire.ApprovalOption) bool { return option.ID == plan.RecommendedOptionID })
				if face < 0 || plan.Options[face].Rung != "chat" || !slices.Contains(plan.Reasons, wire.GateOutsideRootsRead) {
					t.Fatalf("outside read did not face the chat grant: %+v", cards[0].ToolApproval.Plan)
				}
				if len(plan.PathSubjects) == 0 || plan.PathSubjects[0].Path != first {
					t.Fatalf("outside read card does not name the requested file: %+v", plan)
				}
				outcome := s.outcome(t, "program-1")
				if outcome.State != "completed" || outcome.Status != 0 || outcome.Stdout != "first outside\nsecond outside\n" {
					t.Fatalf("approved native reads were not delivered: %+v", outcome)
				}
			})
		}
	}
}

func TestNativePathBuiltinsUseAdmittedFolder(t *testing.T) {
	p := newProgramHost(t)
	outside := outsideCommandFolder(t)
	file := filepath.Join(outside, "input.txt")
	testutil.FailErr(t, "seed path input", os.WriteFile(file, []byte("path input\n"), 0o600))
	for _, tc := range []struct{ name, command, subject, want string }{
		{name: "realpath", command: "realpath '" + file + "'", subject: file, want: file + "\n"},
		{name: "cd", command: "cd '" + outside + "'; cat input.txt", subject: outside, want: "path input\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.program(t, tc.command, "")
			cards := runCommandWithApprovals(t, s, "recommended/folder")
			plan := cards[0].ToolApproval.Plan
			if !slices.Contains(plan.Reasons, wire.GateOutsideRootsRead) || len(plan.PathSubjects) == 0 || plan.PathSubjects[0].Path != tc.subject {
				t.Fatalf("path builtin approved wrong scope: %+v", plan)
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != tc.want {
				t.Fatalf("path builtin outcome = %+v", got)
			}
		})
	}
}

func TestSedScriptFileProjectsOutsideEffects(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			p.usePosture(t, posture)
			outside := outsideCommandFolder(t)
			input := filepath.Join(outside, "input.txt")
			testutil.FailErr(t, "seed sed input", os.WriteFile(input, []byte("outside sed\n"), 0o600))
			s := p.program(t, "sed -f script.sed notes.txt", "")
			testutil.FailErr(t, "seed sed script", os.WriteFile(filepath.Join(s.dir, "script.sed"), []byte("1r "+input+"\n"), 0o600))
			cards := runCommandWithApprovals(t, s, "recommended")
			if !slices.Contains(cards[0].ToolApproval.Plan.Reasons, wire.GateOutsideRootsRead) {
				t.Fatalf("sed -f read was not projected: %+v", cards[0].ToolApproval.Plan)
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "first note\noutside sed\nsecond note\n" {
				t.Fatalf("sed -f result = %+v", got)
			}
			written := filepath.Join(outside, "written.txt")
			writer := p.program(t, "sed -f script.sed notes.txt", "")
			testutil.FailErr(t, "seed sed write script", os.WriteFile(filepath.Join(writer.dir, "script.sed"), []byte("w "+written+"\n"), 0o600))
			writeCards := runCommandWithApprovals(t, writer, "recommended")
			if !slices.Contains(writeCards[0].ToolApproval.Plan.Reasons, wire.GateOutsideRootsWrite) {
				t.Fatalf("sed -f write was not projected: %+v", writeCards[0].ToolApproval.Plan)
			}
			if got := writer.outcome(t, "program-1"); got.Status != 0 {
				t.Fatalf("sed -f write result = %+v", got)
			}
			data, err := os.ReadFile(written)
			testutil.FailErr(t, "read sed output", err)
			if string(data) != "first note\nsecond note\n" {
				t.Fatalf("sed -f write = %q", data)
			}
		})
	}
}

func TestSedOutsideScriptFileRequiresReadApproval(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			p.usePosture(t, posture)
			outside := outsideCommandFolder(t)
			script := filepath.Join(outside, "replace.sed")
			testutil.FailErr(t, "seed outside sed script", os.WriteFile(script, []byte("s/first/changed/\n"), 0o600))
			s := p.program(t, "sed -f '"+script+"' notes.txt", "")
			cards := runCommandWithApprovals(t, s, "recommended")
			if len(cards) != 1 || !slices.Contains(cards[0].ToolApproval.Plan.Reasons, wire.GateOutsideRootsRead) {
				t.Fatalf("outside sed script approval = %+v", cards)
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "changed note\nsecond note\n" {
				t.Fatalf("outside sed script result = %+v", got)
			}
		})
	}
}

func TestSedOutsideScriptDisclosesOutsideEffects(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			p.usePosture(t, posture)
			sourceFolder := outsideCommandFolder(t)
			effectFolder := outsideCommandFolder(t)
			input := filepath.Join(effectFolder, "input.txt")
			testutil.FailErr(t, "seed sed input", os.WriteFile(input, []byte("outside sed\n"), 0o600))
			script := filepath.Join(sourceFolder, "read.sed")
			testutil.FailErr(t, "seed outside sed script", os.WriteFile(script, []byte("1r "+input+"\n"), 0o600))
			s := p.program(t, "sed -f '"+script+"' notes.txt", "")
			cards := runCommandWithApprovals(t, s, "recommended", "recommended")
			for i, card := range cards {
				if !slices.Contains(card.ToolApproval.Plan.Reasons, wire.GateOutsideRootsRead) {
					t.Fatalf("sed read card %d = %+v", i, card.ToolApproval.Plan)
				}
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "first note\noutside sed\nsecond note\n" {
				t.Fatalf("outside sed read result = %+v", got)
			}
		})
	}
}

func TestSedOutsideScriptWriteReceiptAfterStagedApproval(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			p.usePosture(t, posture)
			sourceFolder := outsideCommandFolder(t)
			writeFolder := outsideCommandFolder(t)
			written := filepath.Join(writeFolder, "written.txt")
			script := filepath.Join(sourceFolder, "write.sed")
			testutil.FailErr(t, "seed outside sed script", os.WriteFile(script, []byte("w "+written+"\n"), 0o600))
			s := p.program(t, "sed -f '"+script+"' notes.txt", "")
			cards := runCommandWithApprovals(t, s, "recommended", "recommended")
			if !slices.Contains(cards[0].ToolApproval.Plan.Reasons, wire.GateOutsideRootsRead) || !slices.Contains(cards[1].ToolApproval.Plan.Reasons, wire.GateOutsideRootsWrite) {
				t.Fatalf("staged sed cards = %+v", cards)
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 {
				t.Fatalf("staged sed write result = %+v", got)
			}
			data, err := os.ReadFile(written)
			testutil.FailErr(t, "read staged sed output", err)
			if string(data) != "first note\nsecond note\n" {
				t.Fatalf("staged sed write = %q", data)
			}
			var operation, command, mode, certainty string
			var started, pins int
			err = s.h.DB.QueryRowContext(t.Context(), `SELECT e.operation_id,e.native_command,e.effect_mode,e.owner_started,e.effect_certainty,
				(SELECT count(*) FROM invocation_program_revision_pins pin WHERE pin.execution_id=e.id AND pin.path=?)
				FROM invocation_program_executions e JOIN invocation_programs p ON p.id=e.program_id
				JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE r.session_id=? AND e.operation_id='sed'`, script, s.session).Scan(&operation, &command, &mode, &started, &certainty, &pins)
			testutil.FailErr(t, "read staged sed receipt", err)
			if operation != "sed" || command != "sed" || mode != "w-command" || started != 1 || certainty != "completed" || pins != 1 {
				t.Fatalf("staged sed receipt = %q %q %q started=%d certainty=%q pins=%d", operation, command, mode, started, certainty, pins)
			}
			declined := p.program(t, "sed -f '"+script+"' notes.txt", "")
			runCommandWithApprovals(t, declined, "recommended", "decline")
			if got := declined.outcome(t, "program-1"); got.CompletedEffects != 0 || got.Status == 0 {
				t.Fatalf("declined staged sed effect = %+v", got)
			}
			err = declined.h.DB.QueryRowContext(t.Context(), `SELECT e.owner_started,e.effect_certainty,
				(SELECT count(*) FROM invocation_program_revision_pins pin WHERE pin.execution_id=e.id AND pin.path=?)
				FROM invocation_program_executions e JOIN invocation_programs p ON p.id=e.program_id
				JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE r.session_id=? AND e.operation_id='sed'`, script, declined.session).Scan(&started, &certainty, &pins)
			testutil.FailErr(t, "read declined staged sed receipt", err)
			if started != 0 || certainty == "completed" || pins != 1 {
				t.Fatalf("declined staged sed receipt: started=%d certainty=%q pins=%d", started, certainty, pins)
			}
		})
	}
}

func TestYqExpressionAndFileApprovalCounts(t *testing.T) {
	p := newProgramHost(t)
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		t.Run(string(posture), func(t *testing.T) {
			p.usePosture(t, posture)
			expression := p.program(t, "printf 'x: 1\\n' | yq .x", "")
			runCommandWithApprovals(t, expression)
			if got := expression.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "1\n" {
				t.Fatalf("expression result = %+v", got)
			}
			outside := outsideCommandFolder(t)
			file := filepath.Join(outside, "data.yaml")
			testutil.FailErr(t, "seed yq input", os.WriteFile(file, []byte("x: 2\n"), 0o600))
			ambiguous := p.program(t, "yq -n '"+file+"'", "")
			runCommandWithApprovals(t, ambiguous)
			if got := ambiguous.outcome(t, "program-1"); got.Status == 0 {
				t.Fatalf("path-shaped expression unexpectedly read a file: %+v", got)
			}
			input := p.program(t, "yq .x '"+file+"'", "")
			cards := runCommandWithApprovals(t, input, "recommended")
			if !slices.Contains(cards[0].ToolApproval.Plan.Reasons, wire.GateOutsideRootsRead) {
				t.Fatalf("yq file was not projected: %+v", cards[0].ToolApproval.Plan)
			}
			if got := input.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "2\n" {
				t.Fatalf("file result = %+v", got)
			}
			fileOnly := p.program(t, "yq '"+file+"'", "")
			fileCards := runCommandWithApprovals(t, fileOnly, "recommended")
			plan := fileCards[0].ToolApproval.Plan
			face := slices.IndexFunc(plan.Options, func(option wire.ApprovalOption) bool { return option.ID == plan.RecommendedOptionID })
			if face < 0 || plan.Options[face].Rung != "chat" || !slices.Contains(plan.Reasons, wire.GateOutsideRootsRead) || len(plan.PathSubjects) == 0 || plan.PathSubjects[0].Path != file {
				t.Fatalf("file-only yq did not face a Chat grant for its file: %+v", plan)
			}
			if got := fileOnly.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "x: 2\n" {
				t.Fatalf("file-only result = %+v", got)
			}
		})
	}
}

// onceOptionID is the card's own one-shot option: the current action on an
// ordinary card, or this exact access on a path card.
func onceOptionID(plan wire.ApprovalPlan) string {
	for _, option := range plan.Options {
		if option.Rung == wire.ApprovalOptionRungOnce && !option.Disabled {
			return option.ID
		}
	}
	return ""
}

// chosenPathRungs answers each path subject at its exact path, or a file at
// its containing folder when folder is set.
func chosenPathRungs(plan wire.ApprovalPlan, folder bool) []int {
	rungs := make([]int, len(plan.PathSubjects))
	for i, subject := range plan.PathSubjects {
		if folder && !subject.Folder && !subject.Exact {
			rungs[i] = 1
		}
	}
	return rungs
}
