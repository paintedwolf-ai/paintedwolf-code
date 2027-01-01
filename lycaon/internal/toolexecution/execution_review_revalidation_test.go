package toolexecution_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecutionReviewHonorsReviewedReasonAndLaterDeny(t *testing.T) {
	for _, scenario := range []struct{ deny, cancel, host, newAsk, missingProducer, sandboxOff bool }{
		{host: true}, {deny: true, host: true}, {cancel: true, host: true}, {newAsk: true, host: true}, {missingProducer: true, host: true},
		{}, {deny: true}, {cancel: true}, {newAsk: true}, {missingProducer: true},
		{sandboxOff: true}, {sandboxOff: true, deny: true}, {sandboxOff: true, cancel: true}, {sandboxOff: true, newAsk: true},
	} {
		name := fmt.Sprintf("deny-during-review-%t", scenario.deny)
		if scenario.cancel {
			name = "cancel-during-review"
		}
		if scenario.newAsk {
			name = "new-ask-during-review"
		}
		if scenario.missingProducer {
			name = "explicit-review-of-missing-producer"
		}
		if scenario.sandboxOff {
			name += "-sandbox-off"
		} else if !scenario.host {
			name += "-confined"
		}
		t.Run(name, func(t *testing.T) {
			admissiontest.Enable(t)
			t.Setenv("LYCAON_SANDBOX", "on")
			t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
			if scenario.sandboxOff {
				t.Setenv("LYCAON_SANDBOX", "off")
			}
			stageApprovals(t, settings.ApprovalEffectAsk)
			root := t.TempDir()
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create policy store", err)
			config := settings.ApprovalConfig{Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectAsk}}}
			testutil.FailErr(t, "install independent ask", store.PutProject(root, config))
			sources := settingstest.EmptySources()
			if scenario.missingProducer {
				sources.Detections = nil
			}
			approvals := settings.NewRuleApprovalGate(store, sources)
			boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
			registry := tools.NewDefaultRegistry()
			entered := make(chan struct{}, 1)
			testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				if _, reject := tools.ConfineRequestForSpawn(ctx, tc, nil); reject != nil {
					return "", reject
				}
				entered <- struct{}{}
				return "done", nil
			}))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
			manager := &separateReviewHITL{asyncHITL: asyncHITL{requested: make(chan struct{}, 4)}}
			executor.Approvals.SetCheckpointManager(t.Context(), manager, approvals)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			args := map[string]any{"command": "printf fixture"}
			if scenario.host {
				args["capability_request"] = map[string]any{"host_execution": true}
			}
			go func() {
				_, err := executor.Invoke(ctx, "command", args, tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
					Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				})
				done <- err
			}()
			select {
			case <-manager.requested:
			case err := <-done:
				t.Fatalf("returned before required review: %v", err)
			case <-ctx.Done():
				t.Fatal("required review never arrived")
			}
			contained := manager.request.ProposedAction.Execution.Contained
			if contained.HostExecution != scenario.host || contained.FSJailed != (!scenario.host && !scenario.sandboxOff) {
				t.Fatalf("review fixture has wrong physical boundary facts: %+v", contained)
			}
			expectedGate := api.GateUserRule
			if scenario.missingProducer {
				expectedGate = api.GateIncompleteFacts
			}
			if manager.request.Decision == nil || !slices.Contains(manager.request.Decision.Gates(), expectedGate) {
				t.Fatalf("review omitted independent ask: %+v", manager.request)
			}
			if len(entered) != 0 {
				t.Fatal("handler entered before review")
			}
			if scenario.deny {
				config.Rules[0].Effect = settings.ApprovalEffectDeny
				testutil.FailErr(t, "install deny during human wait", store.PutProject(root, config))
			}
			if scenario.newAsk {
				config.Rules = append(config.Rules, settings.ApprovalRule{Category: settings.ApprovalCategoryCommand, Pattern: "printf *", Effect: settings.ApprovalEffectAsk})
				testutil.FailErr(t, "add independent command review during wait", store.PutProject(root, config))
			}
			if scenario.cancel {
				cancel()
			} else {
				manager.approve()
			}
			if scenario.newAsk {
				select {
				case <-manager.requested:
				case err := <-done:
					t.Fatalf("new requirement did not reach review: %v", err)
				case <-ctx.Done():
					t.Fatal("new requirement never reached review")
				}
				if len(entered) != 0 || !slices.ContainsFunc(manager.request.ApprovalMatches, func(rule hitl.ApprovalRuleMatch) bool {
					return rule.Category == "command" && rule.Pattern == "printf *"
				}) {
					t.Fatal("new requirement was omitted or dispatched before review")
				}
				manager.approve()
			}
			select {
			case err = <-done:
			case <-manager.requested:
				t.Fatalf("unchanged reviewed reasons requested another approval: decision=%+v matches=%+v", manager.request.Decision, manager.request.ApprovalMatches)
			}
			if scenario.cancel {
				if !errors.Is(err, context.Canceled) || len(entered) != 0 || len(approvals.ListGrants("task")) != 0 {
					t.Fatalf("canceled review retained authority or reached handler: err=%v entered=%d", err, len(entered))
				}
			} else if scenario.deny {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != policycode.ApprovalRuleDenied || len(entered) != 0 {
					t.Fatalf("late deny did not stop handler: err=%v entered=%d", err, len(entered))
				}
			} else {
				testutil.FailErr(t, "execute reviewed action", err)
				if len(entered) != 1 {
					t.Fatal("reviewed action never reached handler")
				}
			}
			if len(manager.requested) != 0 {
				t.Fatal("same reviewed reason requested another approval")
			}
		})
	}
}

// Every new checkpoint requires its own human reply; the first reply must not
// make a later checkpoint automatically approved in the fixture.
type separateReviewHITL struct{ asyncHITL }

func (m *separateReviewHITL) RequestCheckpoint(ctx context.Context, request hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.approved.Store(false)
	return m.asyncHITL.RequestCheckpoint(ctx, request)
}

// A row that stands for a tool is applied by the rules that hold at its commit,
// whether the commit waited for a person or for an earlier commit. An answer
// that was given is not asked for again. This holds for every tool that a
// declared record operation stands for.
func TestARecordCommitFollowsTheRulesOfItsToolUntilItIsApplied(t *testing.T) {
	const ask, deny = settings.ApprovalEffectAsk, settings.ApprovalEffectDeny
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			for _, tool := range op.ReleasedTools {
				for name, c := range map[string]struct {
					// The rule at first, while the first card is open, and while an
					// earlier commit holds this one.
					first, asked, held settings.ApprovalEffect
					cards              int
				}{
					"denied while the card is open": {first: ask, asked: deny, cards: 1},
					"denied during the wait":        {first: ask, held: deny, cards: 1},
					"a question since the wait":     {first: noRule, held: ask, cards: 1},
					"nothing changes":               {first: ask, held: ask, cards: 1},
					"nothing is asked":              {first: noRule, held: noRule},
				} {
					t.Run(op.ID+"/"+tool+"/"+name, func(t *testing.T) {
						stageApprovals(t, settings.ApprovalEffectAsk)
						w := newRuledCommit(t, tool)
						w.rule(t, c.first)
						release := func() {}
						if c.held != "" {
							release = w.hold(t)
						}
						done := w.commit(t)
						cards := 0
						answer := func() {
							t.Helper()
							w.awaitCard(t, done)
							cards++
						}
						if c.first == ask {
							answer()
							if c.asked != "" {
								w.rule(t, c.asked)
							}
							w.manager.approve()
						}
						if c.held != "" {
							w.awaitHeld(t, done)
							w.rule(t, c.held)
							release()
							if c.first != ask && c.held == ask {
								answer()
								w.manager.approve()
							}
						}
						var err error
						select {
						case err = <-done:
						case <-w.manager.requested:
							t.Fatal("the person was asked again")
						}
						applied := w.bench.Effects(recordcommitstest.Findings, "row")
						if c.asked == deny || c.held == deny {
							var refused *recordrelations.RequestRefusedError
							if !errors.As(w.outcome, &refused) || refused.Code != policycode.ApprovalRuleDenied || len(applied) != 0 {
								t.Fatalf("applied %v under a deny: %v", applied, w.outcome)
							}
						} else if err != nil || len(applied) != 1 {
							t.Fatalf("applied %v: %v", applied, err)
						}
						if cards != c.cards {
							t.Fatalf("%d cards, want %d", cards, c.cards)
						}
					})
				}
			}
		}
	}
}

// An approval counts for the folder that the person saw. When the project's
// folder moves while the card is open, the person decides about the new one too.
func TestAnApprovalOfARecordCommitStaysWithItsFolder(t *testing.T) {
	for _, approved := range []bool{true, false} {
		t.Run(fmt.Sprintf("second answer %t", approved), func(t *testing.T) {
			stageApprovals(t, settings.ApprovalEffectAsk)
			w := newRuledCommit(t, "task")
			testutil.FailErr(t, "set the rule", w.rules.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: w.tool, Effect: settings.ApprovalEffectAsk},
			}}))
			done := w.commit(t)
			w.awaitCard(t, done)
			moved := t.TempDir()
			w.folder.Store(&moved)
			w.manager.approve()
			w.awaitCard(t, done)
			want := 1
			if !approved {
				want = 0
				testutil.FailErr(t, "deny in the new folder", w.rules.PutProject(moved, settings.ApprovalConfig{Rules: []settings.ApprovalRule{
					{Category: settings.ApprovalCategoryTool, Pattern: w.tool, Effect: settings.ApprovalEffectDeny},
				}}))
			}
			w.manager.approve()
			err := <-done
			if applied := w.bench.Effects(recordcommitstest.Findings, "row"); len(applied) != want || (err == nil) != approved {
				t.Fatalf("applied %v: %v", applied, err)
			}
		})
	}
}

// withFiles is a service whose requests touch files.
type withFiles struct {
	recordcommits.Service
	files func(row string) []recordcommits.ActFile
}

func (s withFiles) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	act, err := s.Service.Act(r)
	row, _ := r.ID.(string)
	act.Files = s.files(row)
	return act, err
}

// The files of a row are judged as those of any other write: by the rules for
// their place, and as agent policy. Nothing is applied before the answer, and no
// saved approval opens what a rule denies.
func TestTheFilesOfARecordCommitAreJudged(t *testing.T) {
	kept := settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: "kept", Effect: settings.ApprovalEffectAsk}
	denied := settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: "kept", Effect: settings.ApprovalEffectDeny}
	for name, c := range map[string]struct {
		file string
		// moved is the file by the time the person answers the first card.
		moved string
		// before is the content that the write replaces, edited what it is by then.
		before, edited string
		rules          []settings.ApprovalRule
		cards          int
		deny           bool
		// writes is set when a rule asks about every tool that writes files.
		writes bool
	}{
		"no rule":          {file: "other/a.txt", rules: []settings.ApprovalRule{kept}},
		"a rule asks":      {file: "kept/a.txt", rules: []settings.ApprovalRule{kept}, cards: 1},
		"another file":     {file: "kept/a.txt", moved: "kept/b.txt", rules: []settings.ApprovalRule{kept}, cards: 2},
		"tools that write": {file: "other/a.txt", writes: true, cards: 1},
		"a rule denies":    {file: "kept/a.txt", rules: []settings.ApprovalRule{denied}, deny: true},
		"agent policy":     {file: "AGENTS.md", cards: 1},
		"agent workflows":  {file: ".paintedwolf/workflows/review.yaml", cards: 1},
		"same content":     {file: ".paintedwolf/workflows/review.yaml", before: "one", edited: "one", cards: 1},
		"other content":    {file: ".paintedwolf/workflows/review.yaml", before: "one", edited: "two", cards: 2},
	} {
		t.Run(name, func(t *testing.T) {
			if c.writes {
				stageApprovals(t, settings.ApprovalEffectAsk)
			}
			w := newRuledCommit(t, "task")
			writes := func(path, before string) *recordcommits.ActFile {
				file := &recordcommits.ActFile{Path: path, Write: true}
				if before != "" {
					file.Change = &recordcommits.ContentChange{Before: []byte(before), Exists: true, After: []byte("saved")}
				}
				return file
			}
			w.file.Store(writes(c.file, c.before))
			testutil.FailErr(t, "set the rules", w.rules.PutProject(w.root, settings.ApprovalConfig{Rules: c.rules}))
			if c.deny {
				_, err := w.approvals.ApplyGrant(hitl.ApprovalGrant{
					ID: "folder", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "task",
					Predicate: hitl.ApprovalGrantPredicate{
						Category: hitl.ApprovalGrantCategoryPath, Pattern: w.root,
						Path: &pathgrant.Path{Path: w.root, Access: pathgrant.AccessWrite, Tree: true, Rules: []string{"kept"}},
					},
				})
				testutil.FailErr(t, "approve the folder", err)
			}
			done := w.commit(t)
			for card := range c.cards {
				w.awaitCard(t, done)
				if c.before != "" {
					replaced := c.before
					if card > 0 {
						replaced = c.edited
					}
					changes := w.manager.request.ApprovalPlan.Presentation.FileChanges
					if len(changes) != 1 || changes[0].Before != replaced || changes[0].After != "saved" {
						t.Fatalf("the card shows %+v, want %q replaced", changes, replaced)
					}
				}
				if c.moved != "" || c.edited != "" {
					w.file.Store(writes(cmp.Or(c.moved, c.file), c.edited))
				}
				if applied := w.bench.Effects(recordcommitstest.Findings, "row"); len(applied) != 0 {
					t.Fatalf("applied %v before the answer", applied)
				}
				w.manager.approve()
			}
			select {
			case <-done:
			case <-w.manager.requested:
				t.Fatal("the person was asked again")
			}
			if applied := w.bench.Effects(recordcommitstest.Findings, "row"); (len(applied) != 1) != c.deny {
				t.Fatalf("applied %v: %v", applied, w.outcome)
			}
		})
	}
}

// A person answers once for all that a commit asks: several rows, a row that two
// rules are about, or several files, also where one of them is approved already.
// The yes is for this one commit and nothing else.
func TestOneAnswerSettlesACommit(t *testing.T) {
	outside := t.TempDir()
	write := func(paths ...string) (files []recordcommits.ActFile) {
		for _, path := range paths {
			files = append(files, recordcommits.ActFile{Path: path, Write: true})
		}
		return files
	}
	kept := settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: "kept", Effect: settings.ApprovalEffectAsk}
	act := settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: "task", Effect: settings.ApprovalEffectAsk}
	outsideA, outsideB := filepath.Join(outside, "a.txt"), filepath.Join(outside, "b.txt")
	for name, c := range map[string]struct {
		rows    map[string][]recordcommits.ActFile
		rules   []settings.ApprovalRule
		granted string
	}{
		"rows under one rule":                {rows: map[string][]recordcommits.ActFile{"one": nil, "two": nil}, rules: []settings.ApprovalRule{act}},
		"the act and its file":               {rows: map[string][]recordcommits.ActFile{"one": write("kept/a.txt")}, rules: []settings.ApprovalRule{act, kept}},
		"a file for each row":                {rows: map[string][]recordcommits.ActFile{"one": write("kept/a.txt"), "two": write("kept/b.txt")}, rules: []settings.ApprovalRule{kept}},
		"one file for both rows":             {rows: map[string][]recordcommits.ActFile{"one": write("kept/a.txt"), "two": write("kept/a.txt")}, rules: []settings.ApprovalRule{kept}},
		"two files of a row":                 {rows: map[string][]recordcommits.ActFile{"one": write("kept/a.txt", "kept/b.txt")}, rules: []settings.ApprovalRule{kept}},
		"the act and files outside":          {rows: map[string][]recordcommits.ActFile{"one": nil, "two": write(outsideA, outsideB)}, rules: []settings.ApprovalRule{act}},
		"files outside, one approved before": {rows: map[string][]recordcommits.ActFile{"one": write(outsideA, outsideB), "two": write(outsideB)}, granted: outsideA},
	} {
		t.Run(name, func(t *testing.T) {
			w := newRuledCommit(t, "task")
			w.rows = c.rows
			testutil.FailErr(t, "set the rules", w.rules.PutProject(w.root, settings.ApprovalConfig{Rules: c.rules}))
			if c.granted != "" {
				path := pathgrant.Canonical(c.granted)
				_, err := w.approvals.ApplyGrant(hitl.ApprovalGrant{
					ID: "file", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "task",
					Predicate: hitl.ApprovalGrantPredicate{
						Category: hitl.ApprovalGrantCategoryPath, Pattern: path, Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessWrite},
					},
				})
				testutil.FailErr(t, "approve the file", err)
			}
			done := w.commit(t)
			w.awaitCard(t, done)
			var stated strings.Builder
			for _, target := range w.manager.request.ApprovalPlan.Subject.Targets {
				stated.WriteString(target.Label + "\n")
			}
			for row, files := range c.rows {
				if !strings.Contains(stated.String(), row) {
					t.Errorf("the card leaves out row %q: %q", row, stated.String())
				}
				for _, file := range files {
					if !strings.Contains(stated.String(), file.Path) {
						t.Errorf("the card leaves out %q: %q", file.Path, stated.String())
					}
				}
			}
			w.manager.approve()
			select {
			case <-done:
			case <-w.manager.requested:
				t.Fatal("the person was asked again")
			}
			if applied := w.bench.Effects(recordcommitstest.Findings, "row"); len(applied) != len(c.rows) {
				t.Fatalf("applied %v: %v", applied, w.outcome)
			}
		})
	}
}

// ruledCommit is an executor whose one tool commits a row that stands for
// another tool.
type ruledCommit struct {
	tool, root string
	bench      *recordcommitstest.Bench
	rules      *settings.ApprovalStore
	approvals  hitl.ApprovalGate
	manager    *separateReviewHITL
	executor   *toolexecution.Executor
	held       chan struct{}
	// folder is where the project is now.
	folder atomic.Pointer[string]
	// file is what the row writes now, if it writes one.
	file atomic.Pointer[recordcommits.ActFile]
	// rows are the rows of the commit with their files, when it is more than one.
	rows map[string][]recordcommits.ActFile
	// outcome is what the commit told the tool, which reports it in its own words.
	outcome error
}

const (
	committingTool = "read"
	// noRule leaves a tool to the defaults, which allow it.
	noRule settings.ApprovalEffect = "no rule"
)

func newRuledCommit(t *testing.T, tool string) *ruledCommit {
	t.Helper()
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	w := &ruledCommit{tool: tool, root: t.TempDir(), held: make(chan struct{}, 1)}
	w.folder.Store(&w.root)
	w.bench = recordcommitstest.New(t, "task")
	w.bench.After = recordcommitstest.Never
	w.bench.Serve = func(_ string, base recordcommits.Service) recordcommits.Service {
		return withFiles{base, func(row string) []recordcommits.ActFile {
			if w.rows != nil {
				return w.rows[row]
			}
			if file := w.file.Load(); file != nil {
				return []recordcommits.ActFile{*file}
			}
			return nil
		}}
	}
	w.bench.Faults.OnRollback = func() {
		select {
		case w.held <- struct{}{}:
		default:
		}
	}
	w.bench.Open()
	var err error
	w.rules, err = settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create policy store", err)
	w.approvals = settings.NewRuleApprovalGate(w.rules, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), []sandbox.ToolProfile{{
		ID: "implement", Tools: map[string]bool{committingTool: true, tool: true}, CommandEffects: toolcontract.AllCommandEffects(),
		RecordWriteOperations: recordcommitstest.Operations(),
	}})
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register the committing tool", registry.Register(committingTool, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		call := w.bench.Store.Begin("task", "call", "task")
		requests := findingRow("row")
		if w.rows != nil {
			requests = nil
			for _, name := range slices.Sorted(maps.Keys(w.rows)) {
				request := findingRow(name)[0]
				request.Position = len(requests) + 1
				requests = append(requests, request)
			}
		}
		proposal, err := call.Propose(ctx, "row", requests, tc.Host.RecordRequests.Admission())
		if err == nil {
			_, err = call.Commit(ctx, proposal)
		}
		w.outcome = err
		return "", err
	}))
	w.executor = toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), w.approvals), registry, "implement")
	w.executor.Records.SetWrites(toolexecution.RecordWrites{
		Store: w.bench.Store, Relations: standingFor(tool), Profiles: boundary,
		Rules: recordcommitstest.NoRules,
		Current: func(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) {
			tc.Source.Roots = []projectroot.RootRef{{ID: "root", Path: *w.folder.Load(), IsPrimary: true}}
			return tc, nil
		},
	})
	w.manager = &separateReviewHITL{asyncHITL: asyncHITL{requested: make(chan struct{}, 4)}}
	w.executor.Approvals.SetCheckpointManager(t.Context(), w.manager, w.approvals)
	return w
}

// standingFor is the bench's catalog, whose findings stand for calls of tool.
func standingFor(tool string) []recordrelations.Relation {
	return recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
		op := &specs[recordrelations.SharedFindings].Operations[0]
		op.ReleasedTools = []string{tool}
		op.Approval = recordrelations.RowApproval{Tier: recordrelations.TierReversible, Title: "Save a finding", Text: "{summary}"}
	})
}

func findingRow(name string) []recordrelations.WriteRequest {
	return []recordrelations.WriteRequest{{
		Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Operation: "shared_findings.insert", Op: recordrelations.RequestInsert,
		Columns: []string{"summary"}, Values: map[string]any{"finding_id": name, "summary": name}, ID: name, Settles: recordrelations.SettleCommit,
	}}
}

func (w *ruledCommit) rule(t *testing.T, effect settings.ApprovalEffect) {
	t.Helper()
	var config settings.ApprovalConfig
	if effect != noRule {
		config.Rules = []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: w.tool, Effect: effect}}
	}
	testutil.FailErr(t, "set the rule", w.rules.PutProject(w.root, config))
}

// hold leaves an earlier commit unfinished until release is called.
func (w *ruledCommit) hold(t *testing.T) (release func()) {
	t.Helper()
	call := w.bench.Store.Begin("task", "earlier", "task")
	proposal, err := call.Propose(t.Context(), "earlier", findingRow("earlier"), recordcommits.Admission{})
	testutil.FailErr(t, "propose the earlier commit", err)
	pending, err := call.Prepare(t.Context(), proposal, "root", 1)
	testutil.FailErr(t, "prepare the earlier commit", err)
	return func() {
		_, err := pending.Finish(t.Context(), recordcommits.RootUntouched)
		testutil.FailErr(t, "withdraw the earlier commit", err)
	}
}

func (w *ruledCommit) commit(t *testing.T) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := w.executor.Invoke(t.Context(), committingTool, map[string]any{}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: w.root, IsPrimary: true}}, ActiveRootID: "root"},
		})
		done <- err
	}()
	return done
}

func (w *ruledCommit) awaitCard(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case <-w.manager.requested:
	case err := <-done:
		t.Fatalf("ended without asking: %v", err)
	}
}

func (w *ruledCommit) awaitHeld(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case <-w.held:
	case err := <-done:
		t.Fatalf("ended without waiting: %v", err)
	}
}
