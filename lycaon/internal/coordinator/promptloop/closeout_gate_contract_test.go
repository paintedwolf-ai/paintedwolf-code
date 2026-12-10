package promptloop

import (
	"context"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const contractArtifact = "90dcba36-946a-46c6-933d-e94207b897ab"

// retiredCloseoutWords never reach the model in a closeout refusal.
var retiredCloseoutWords = []string{"citations fence", "cited_evidence", "cited_urls", "artifact_ids", "trailing", "verification.method", "typed references", `"synthesis"`}

type closeoutContract struct {
	loop     *PromptLoop
	selected *oar.Decision
	rules    *oar.RuleSet
	fired    []string
	friction int
	accepted int
	noted    []string
	issues   []guidance.ReportDocumentIssue
	assemble func(forcedBy []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding)
	saved    api.Message
}

// newCloseoutContract runs the shipped policy, kicks and hint catalog over a ledger
// holding one read of a.go lines 1 to 5 and one fetched page.
func newCloseoutContract(t *testing.T) *closeoutContract {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	root := testutil.CheckoutRoot(t)
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	t.Cleanup(anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return reg }))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)
	hints := loadCoordinatorTestHintConfig(t)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	ledger := evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", SourceTool: "read",
			Body:       []string{"1|one", "2|two", "3|three", "4|four", "5|five"},
			LineRanges: []evidence.LineRange{{Start: 1, End: 5}}},
		{Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url", URL: "https://example.test/seen"},
	})
	c := &closeoutContract{rules: rules}
	c.loop = NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig:     hints,
			RejectFmt:      guidance.NewStaticRejectFormatter(hints),
			EvidenceLedger: closeoutLedgerReader{ledger: ledger},
			EvaluateCloseoutBlock: func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				gc.Session.SessionID = sess.ID
				result, err := pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorCloseoutCheck, gc)
				if err != nil || result.Decision == nil {
					return nil, err
				}
				c.fired = append(c.fired, result.Decision.Code.String())
				if result.Decision.Effect != oarcore.EffectBlock {
					return nil, nil
				}
				c.selected = result.Decision
				return result.Decision, nil
			},
			CheckRunReportDocument: func(context.Context, string, guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error) {
				return c.issues, nil
			},

			AssembleLedgerCloseout: func(_ context.Context, _, _ string, forcedBy []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
				return c.assemble(forcedBy, draft, retries)
			}, CloseoutTrackingDeps: CloseoutTrackingDeps{OnGroundedSynthesisAccepted: func(context.Context, *api.Session, string) { c.accepted++ },
				RecordGroundingFriction: func(context.Context, string) guidance.GroundingFriction {
					c.friction++
					return guidance.GroundingFriction{Remaining: 5}
				},
				NoteCloseoutGroundingReject: func(_ context.Context, _, code, _ string, _ guidance.CloseoutDraft, _ []jsonshape.Issue) (int, string) {
					c.noted = append(c.noted, code)
					return 1, ""
				},
				RenderHostKick: func(ctx context.Context, reader prompts.Reader, id string, data map[string]any) (string, error) {
					return engine.RenderKick(ctx, reader, id, data)
				}},
		},
		Projection: ProjectionDeps{
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
			AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage: func(_ context.Context, _, _ string, message api.Message) error {
				c.saved = message
				return nil
			},
		},
	})
	c.assemble = func(forcedBy []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
		return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, "implement_synthesis", guidance.CloseoutEvidence{Ledger: ledger}, draft, nil, forcedBy[0], retries)
	}
	return c
}

func contractHistory(content string) []api.Message {
	return []api.Message{
		{ID: "user", Role: api.MessageRoleUser, Content: "Inspect it.", Visibility: api.MessageVisibilityTranscript},
		{ID: "call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "r1", Name: "read"}}},
		{ID: "result", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}, ToolResult: &api.ToolResult{ToolCallID: "r1", Tool: "read", Outcome: api.ToolResultOutcomeCompleted}},
		{ID: "slot", Role: api.MessageRoleAssistant, Content: content},
	}
}

// refusalBody is the host nudge the model reads next.
func refusalBody(t *testing.T, history []api.Message) string {
	t.Helper()
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == api.MessageRoleUser {
			return history[i].Content
		}
	}
	t.Fatal("no refusal in history")
	return ""
}

// drive is one tool-free response down the real closeout path.
func (c *closeoutContract) drive(t *testing.T, surface, content string, reportPhase bool, history []api.Message) (closeoutCommitOutcome, *promptLoopTurnState) {
	t.Helper()
	frame := testReportFrame()
	frame.Runtime.ReportDocumentEnabled = reportPhase
	st := &promptLoopTurnState{coordinatorFrame: frame, draftSlotID: "slot", draftSlotAppended: true, turnStreamState: turnStreamState{offeredToolNames: []string{"read"}}, turnBatchState: turnBatchState{turnTools: []string{"read"}}}
	st.reader = testCoordinatorReader(t, st.offeredToolNames...)
	sess := &api.Session{ID: "contract-" + t.Name(), WorkspacePath: t.TempDir()}
	assistant := api.Message{ID: "slot", Role: api.MessageRoleAssistant, Content: content}
	read, err := c.loop.Closeout.readCloseoutDraft(t.Context(), sess, surface, st, history, assistant)
	testutil.FailErr(t, "read the closeout", err)
	out, err := c.loop.Closeout.handleAcceptedCloseoutReport(t.Context(), sess, sess.ID, surface, st, history, assistant, read)
	testutil.FailErr(t, "handle the closeout", err)
	return out, st
}

// AC-COMPAT-09, D2: each rule fires on its Markdown trigger, on the budget it belongs
// to, and the refusal the model reads teaches no retired form.
func TestMarkdownCloseoutRulesFireOnTheirTriggers(t *testing.T) {
	for _, tc := range []struct {
		name, code, surface, content string
		reportPhase, document        bool
		issue                        policycode.Code
	}{
		{name: "unobserved handle", code: policycode.SynthHandleNotInLegs.String(), surface: "implement_synthesis", content: "Done [read#9:1]."},
		{name: "unobserved handle", code: policycode.InvestHandleNotObserved.String(), surface: "implement_investigate", content: "Done [read#9:1]."},
		{name: "unobserved path", code: policycode.SynthHandleNotInLegs.String(), surface: "implement_synthesis", content: "Done [phantom.go:1]."},
		{name: "unobserved artifact", code: policycode.SynthHandleNotInLegs.String(), surface: "implement_synthesis", content: "Done [read#1:2].\n[artifact:" + contractArtifact + "]"},
		{name: "unobserved link", code: policycode.SynthUrlNotObserved.String(), surface: "implement_synthesis", content: "Per [a page](https://example.test/unseen) [read#1:2]."},
		{name: "unobserved link", code: policycode.InvestUrlNotObserved.String(), surface: "implement_investigate", content: "Per <https://example.test/unseen> [read#1:2]."},
		{name: "range past the observation", code: policycode.SynthCitationUnverifiable.String(), surface: "implement_synthesis", content: "Done [read#1:4-9]."},
		{name: "line past the observation", code: policycode.InvestCitationUnverifiable.String(), surface: "implement_investigate", content: "Done [read#1:99]."},
		{name: "image embed", code: policycode.PresentMarkdownEmbed.String(), surface: "implement_synthesis", content: "Done [read#1:2].\n\n![image](" + contractArtifact + ")"},
		{name: "HTML image embed", code: policycode.PresentMarkdownEmbed.String(), surface: "implement_investigate", content: `Done [read#1:2]. <img src="` + contractArtifact + `">`},
		{name: "unobserved image", code: policycode.PresentImageUnobserved.String(), surface: "implement_synthesis", content: "Done [read#1:2].\n\n![capture](https://placeholder.example/648x440?text=Capture)"},
		{name: "unobserved HTML image", code: policycode.PresentImageUnobserved.String(), surface: "implement_investigate", content: `Done [read#1:2]. <img src="data:image/png;base64,AAAA">`},
		{name: "repair with nothing to repair", code: policycode.CitationRepairInvalid.String(), surface: "implement_synthesis", content: "Done [read#1:2].\n[cite: c1 => read#1:3]"},
		{name: "malformed node", code: policycode.CitationSyntaxInvalid.String(), surface: "implement_investigate", content: "Done [read#1:2\nmore [read#1:3]."},
		{name: "invalid verification", code: policycode.CitationSyntaxInvalid.String(), surface: "implement_synthesis", content: "Done [read#1:2].\n[verify: thoroughly - Looked]"},
		{name: "unobserved where entry", code: policycode.SynthHandleNotInLegs.String(), surface: "implement_synthesis", reportPhase: true,
			content: "Done [read#1:2].\n\n```json\n{\"findings\":[{\"id\":\"f\",\"title\":\"T\",\"where\":[{\"path\":\"phantom.go\",\"line\":1}]}]}\n```"},
		{name: "misplaced fence member", code: policycode.ReportFenceUnreadable.String(), surface: "implement_synthesis", reportPhase: true, document: true,
			content: "Done [read#1:2].\n\n```json\n{\"findings\":[{\"id\":\"f\",\"title\":\"T\",\"ask\":{\"do\":\"x\"}}]}\n```"},
		{name: "document invalid", code: policycode.ReportDocumentInvalid.String(), surface: "implement_synthesis", reportPhase: true, document: true, content: "Done [read#1:2].", issue: policycode.ReportDocumentInvalid},
		{name: "claim unreported", code: policycode.ReportClaimUnreported.String(), surface: "implement_synthesis", reportPhase: true, document: true, content: "Done [read#1:2].", issue: policycode.ReportClaimUnreported},
		{name: "inventory unaccounted", code: policycode.ReportInventoryUnaccounted.String(), surface: "implement_synthesis", reportPhase: true, document: true, content: "Done [read#1:2].", issue: policycode.ReportInventoryUnaccounted},
	} {
		t.Run(tc.code+"/"+tc.name, func(t *testing.T) {
			c := newCloseoutContract(t)
			if !tc.issue.IsZero() {
				c.issues = []guidance.ReportDocumentIssue{{Code: tc.issue, Reason: "a named requirement", Offenders: []string{"f1"}, Count: 1}}
			}
			out, st := c.drive(t, tc.surface, tc.content, tc.reportPhase, contractHistory(tc.content))
			if c.selected == nil || c.selected.Code.String() != tc.code {
				t.Fatalf("selected = %+v, want %s", c.selected, tc.code)
			}
			if !out.retry || out.committed || out.exhausted {
				t.Fatalf("outcome = %+v, want a retry", out)
			}
			if len(c.noted) != 1 || c.noted[0] != tc.code {
				t.Fatalf("noted = %v", c.noted)
			}
			if tc.document {
				if st.closeoutRetry.documentAttempt != 1 || st.closeoutRetry.attempt != 0 || c.friction != 0 {
					t.Fatalf("a document refusal spent the citation budget: %+v friction=%d", st.closeoutRetry, c.friction)
				}
			} else if guidance.PresentationObservation(tc.code) != "" {
				// Nothing was cited wrongly, so it spends the citation limit alone.
				if st.closeoutRetry.attempt != 1 || st.closeoutRetry.documentAttempt != 0 || c.friction != 0 {
					t.Fatalf("a presentation refusal spent %+v friction=%d", st.closeoutRetry, c.friction)
				}
			} else if st.closeoutRetry.attempt != 1 || st.closeoutRetry.documentAttempt != 0 || c.friction != 1 {
				t.Fatalf("a citation refusal spent %+v friction=%d", st.closeoutRetry, c.friction)
			}
			body := refusalBody(t, out.history)
			if !strings.Contains(body, "Code: "+tc.code) {
				t.Fatalf("refusal lacks its code:\n%s", body)
			}
			for _, retired := range retiredCloseoutWords {
				if strings.Contains(body, retired) {
					t.Fatalf("refusal teaches retired %q:\n%s", retired, body)
				}
			}
		})
	}
}

// pongoReferenceRE finds the expression inside an output node or a tag.
var pongoReferenceRE = regexp.MustCompile(`(?s)\{\{(.*?)\}\}|\{%-?\s*(?:if|elif|for)\s+(.*?)\s*-?%\}`)

var pongoIdentifierRE = regexp.MustCompile(`"[^"]*"|\|\s*\w+(?::\s*"[^"]*")?|[A-Za-z_][A-Za-z0-9_.]*`)

// kickVariables is every context name a template reads. A loop's own variable and
// a member of one are not context names.
func kickVariables(t *testing.T, ref string) map[string]bool {
	t.Helper()
	raw, _, err := (prompts.BundledLayout{}).ReadBundled(ref)
	testutil.FailErr(t, "read "+ref, err)
	out := map[string]bool{}
	locals := map[string]bool{"forloop": true}
	for _, match := range pongoReferenceRE.FindAllStringSubmatch(string(raw), -1) {
		expr := match[1] + match[2]
		if local, source, isLoop := strings.Cut(expr, " in "); isLoop {
			locals[strings.TrimSpace(local)] = true
			expr = source
		}
		for _, token := range pongoIdentifierRE.FindAllString(expr, -1) {
			if token[0] == '"' || token[0] == '|' || token == "and" || token == "or" || token == "not" {
				continue
			}
			out[strings.SplitN(token, ".", 2)[0]] = true
		}
	}
	for local := range locals {
		delete(out, local)
	}
	return out
}

// AC-COMPAT-08: a repair kick reads exactly what the real path sends it. A name the
// builder never sends renders as a silent fallback, which is how a retired form or an
// empty document reaches the model. A key the kick does not read must belong to the
// facts the closeout refusals' policy declares or reads, or to the builder both kicks share.
func TestRepairKicksReadWhatTheRealPathSends(t *testing.T) {
	const documentContent = "Done [read#1:2].\n\n```json\n{\"headline\":\"H\",\"cited_evidence\":[{\"evidence\":\"read#1\"}]}\n```"
	for _, tc := range []struct {
		kick, content string
		reportPhase   bool
		// sharedOnly are sent to both repair kicks by one builder.
		sharedOnly []string
	}{
		{kick: "coordinator-citation-grounding", content: "Done [read#9:1].", sharedOnly: []string{"pinned_body_chars", "worker_leg"}},
		{kick: "coordinator-report-document", content: documentContent, reportPhase: true, sharedOnly: []string{"drafted_synthesis", "can_recall", "mints", "worker_leg"}},
	} {
		t.Run(tc.kick, func(t *testing.T) {
			c := newCloseoutContract(t)
			var sent map[string]any
			engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
			c.loop.Closeout.Deps.RenderHostKick = func(ctx context.Context, reader prompts.Reader, id string, data map[string]any) (string, error) {
				if id == tc.kick {
					if merged, err := prompts.Vars(reader, data); err == nil {
						sent = merged
					} else {
						sent = data
					}
				}
				return engine.RenderKick(ctx, reader, id, data)
			}
			c.drive(t, "implement_synthesis", tc.content, tc.reportPhase, contractHistory(tc.content))
			if sent == nil {
				t.Fatalf("%s never rendered", tc.kick)
			}
			reads := kickVariables(t, "guidance/"+tc.kick+".md")
			for name := range reads {
				if _, ok := sent[name]; !ok {
					t.Errorf("%s reads %q, which the real path does not send (sent %v)", tc.kick, name, slices.Sorted(maps.Keys(sent)))
				}
			}
			if c.selected == nil {
				t.Fatalf("%s rendered without a selected refusal", tc.kick)
			}
			policyFacts := refusalCopyFacts(t, c.rules, c.selected.Rule)
			for name := range sent {
				if _, isPolicyFact := policyFacts[name]; !reads[name] && !isPolicyFact && !slices.Contains(tc.sharedOnly, name) && !prompts.IsDeclaredOrReservedReaderFact(name) {
					t.Errorf("%s is sent %q and does not read it", tc.kick, name)
				}
			}
		})
	}
}

// refusalCopyFacts are the occurrence facts the rules on the selected
// refusal's anchor declare in requires_facts or bind in their copy, by kick data
// name. One builder feeds that anchor, and the observation picks which rule fires.
func refusalCopyFacts(t *testing.T, rules *oar.RuleSet, ruleID string) map[string]bool {
	t.Helper()
	selected, ok := rules.Get(ruleID)
	if !ok {
		t.Fatalf("refusal rule %q is not loaded", ruleID)
	}
	out := map[string]bool{}
	add := func(name string) { out[strings.TrimPrefix(name, "paintedwolf.")] = true }
	for _, rule := range rules.OnAnchor(selected.Anchor) {
		for _, name := range rule.RequiresFacts {
			add(name)
		}
		c := rule.Copy
		for _, member := range []string{c.Title, c.What, c.Cause, c.Why, c.Fix, c.Instead, c.Message} {
			bindings, err := oarcore.ParseCopy(member)
			testutil.FailErr(t, "parse "+rule.ID+" copy", err)
			for _, b := range bindings {
				add(b.Name)
			}
		}
	}
	return out
}

// AC-CLO-13: a retired fence member is refused by name on the document budget, and
// the retained document the kick returns holds no retired member.
func TestRetiredFenceMembersSpendOnlyTheDocumentBudget(t *testing.T) {
	c := newCloseoutContract(t)
	content := "Done [read#1:2].\n\n```json\n{\"headline\":\"H\",\"cited_evidence\":[{\"evidence\":\"read#1\"}],\"verification\":{\"method\":\"targeted\",\"reason\":\"r\"}}\n```"
	out, st := c.drive(t, "implement_synthesis", content, true, contractHistory(content))
	if c.selected == nil || c.selected.Code != policycode.ReportFenceUnreadable || !out.retry {
		t.Fatalf("selected = %+v outcome = %+v", c.selected, out)
	}
	if st.closeoutRetry.documentAttempt != 1 || st.closeoutRetry.attempt != 0 || c.friction != 0 {
		t.Fatalf("budgets = %+v friction=%d", st.closeoutRetry, c.friction)
	}
	body := refusalBody(t, out.history)
	start := strings.Index(body, "```json")
	if start < 0 {
		t.Fatalf("no json fence:\n%s", body)
	}
	fence := body[start:]
	end := strings.Index(fence[3:], "```")
	if end < 0 {
		t.Fatalf("unterminated json fence:\n%s", body)
	}
	fence = fence[:end+3]
	if strings.Contains(fence, "cited_evidence") || !strings.Contains(fence, `"headline":"H"`) {
		t.Fatalf("retained fence:\n%s", fence)
	}
}

// AC-CLO-05: the requirement decision hands an uncited answer to host assembly with
// no model bounce, and says so.
func TestUncitedAnswerWithCurrentEvidenceHostAssembles(t *testing.T) {
	for _, tc := range []struct{ surface, code string }{
		{"implement_synthesis", policycode.SynthCitationsRequired.String()},
		{"implement_investigate", policycode.InvestCitationsRequired.String()},
	} {
		t.Run(tc.code, func(t *testing.T) {
			c := newCloseoutContract(t)
			const content = "An uncited answer.\n[verify: inspection - Read only]"
			out, st := c.drive(t, tc.surface, content, false, contractHistory(content))
			if !out.committed || c.selected != nil || st.closeoutRetry.attempt != 0 || c.friction != 0 {
				t.Fatalf("outcome = %+v selected = %+v retry = %+v", out, c.selected, st.closeoutRetry)
			}
			if len(c.fired) == 0 || c.fired[0] != tc.code {
				t.Fatalf("fired = %v, want the warning", c.fired)
			}
			// D6: host attachment is no grounded synthesis.
			if c.accepted != 0 {
				t.Fatalf("batch latch fired on a host-assembled report")
			}
			g := out.assistantMsg.Grounding
			if g == nil || !g.HostAssembled || g.Traced || g.HintCode != tc.code || g.RetryCount != 0 {
				t.Fatalf("grounding = %+v", g)
			}
			if out.assistantMsg.Content != "An uncited answer." {
				t.Fatalf("display = %q", out.assistantMsg.Content)
			}
			if g.Verification == nil || g.Verification.Method != "inspection" {
				t.Fatalf("verification = %+v", g.Verification)
			}
		})
	}
}

// AC-CLO-16: a repeated closeout ends the turn without assembling a duplicate, and
// notes are no prior closeout. Comparison is on resolved citations, so citing the
// handle again repeats what was stored as a path.
func TestRepeatedCloseoutEndsWithoutAssembly(t *testing.T) {
	prior := api.Message{ID: "prior", Role: api.MessageRoleAssistant, Content: "Earlier.", Visibility: api.MessageVisibilityTranscript,
		Grounding: &api.CitationGrounding{Traced: true, CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "read#1", Path: "a.go", Line: 2}}}}
	note := prior
	note.ID, note.Kind = "note", api.MessageKindAgentNote
	for _, tc := range []struct {
		name, code, surface string
		row                 api.Message
		repeated            bool
	}{
		{"synthesis", policycode.SynthNoNewEvidence.String(), "implement_synthesis", prior, true},
		{"investigate", policycode.InvestNoNewEvidence.String(), "implement_investigate", prior, true},
		{"a note is no closeout", "", "implement_synthesis", note, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCloseoutContract(t)
			const content = "Earlier again [read#1:2]."
			history := contractHistory(content)
			history = append(history[:3:3], tc.row, history[3])
			out, _ := c.drive(t, tc.surface, content, false, history)
			if tc.repeated {
				if c.selected == nil || c.selected.Code.String() != tc.code || !out.endWithoutAssemble || out.committed || out.retry {
					t.Fatalf("selected = %+v outcome = %+v", c.selected, out)
				}
				return
			}
			if !out.committed || c.selected != nil {
				t.Fatalf("selected = %+v outcome = %+v", c.selected, out)
			}
		})
	}
}

// AC-CLO-18: repeating an offender ends the cycle before the budget does, whatever
// the repair ID it arrives under.
func TestRepeatedOffenderExhausts(t *testing.T) {
	c := newCloseoutContract(t)
	const content = "Done [read#9:1]."
	frame := testReportFrame()
	frame.Runtime.ReportDocumentEnabled = false
	st := &promptLoopTurnState{coordinatorFrame: frame, draftSlotID: "slot", draftSlotAppended: true, turnStreamState: turnStreamState{offeredToolNames: []string{"read"}}, turnBatchState: turnBatchState{turnTools: []string{"read"}}}
	st.reader = testCoordinatorReader(t, st.offeredToolNames...)
	sess := &api.Session{ID: "contract-repeat", WorkspacePath: t.TempDir()}
	assistant := api.Message{ID: "slot", Role: api.MessageRoleAssistant, Content: content}
	read, err := c.loop.Closeout.readCloseoutDraft(t.Context(), sess, "implement_synthesis", st, contractHistory(content), assistant)
	testutil.FailErr(t, "read", err)
	first, err := c.loop.Closeout.handleAcceptedCloseoutReport(t.Context(), sess, sess.ID, "implement_synthesis", st, contractHistory(content), assistant, read)
	testutil.FailErr(t, "first refusal", err)
	if !first.retry {
		t.Fatalf("first = %+v", first)
	}
	second, err := c.loop.Closeout.handleAcceptedCloseoutReport(t.Context(), sess, sess.ID, "implement_synthesis", st, contractHistory(content), assistant, read)
	testutil.FailErr(t, "second refusal", err)
	if !second.exhausted || second.retry {
		t.Fatalf("second = %+v, want the repeat to exhaust", second)
	}
}

// AC-CLO-01, AC-COMPAT-09: rules stay silent on what is not their trigger, and a valid
// closeout commits a completion report whose display has no protocol node.
func TestValidMarkdownCloseoutCommitsWithoutFalseChecks(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		reportPhase         bool
	}{
		{name: "AC-CLO-01 citations", content: "The timeout moved [read#1:2].", want: "The timeout moved [a.go:2](a.go#L2)."},
		{name: "a range", content: "The block [read#1:2-4].", want: "The block [a.go:2-4](a.go#L2-L4)."},
		{name: "an observed link", content: "Per [the page](https://example.test/seen) [read#1:2].", want: "Per [the page](https://example.test/seen) [a.go:2](a.go#L2)."},
		{name: "directives leave the display", content: "Done [read#1:2].\n[verify: targeted - Ran it]", want: "Done [a.go:2](a.go#L2)."},
		{name: "D15 a fence-led closeout", content: "```\nnot a citation [read#9:1]\n```\n\nDone [read#1:2].", want: "```\nnot a citation [read#9:1]\n```\n\nDone [a.go:2](a.go#L2)."},
		{name: "a literal embed example", content: "Never `![x](" + contractArtifact + ")`, per [read#1:2].", want: "Never `![x](" + contractArtifact + ")`, per [a.go:2](a.go#L2)."},
		{name: "AC-CLO-15 a trailing JSON example", content: "Done [read#1:2].\n\n```json\n{\"cited_evidence\":[]}\n```", want: "Done [a.go:2](a.go#L2).\n\n```json\n{\"cited_evidence\":[]}\n```"},
		{name: "literal code stays exempt from the echo", content: "Never paste `<task job_id=\"j\">` [read#1:2].", want: "Never paste `<task job_id=\"j\">` [a.go:2](a.go#L2)."},
		{name: "a report phase document", reportPhase: true, content: "Done [read#1:2].\n\n```json\n{\"headline\":\"H\"}\n```", want: "Done [a.go:2](a.go#L2)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCloseoutContract(t)
			out, _ := c.drive(t, "implement_synthesis", tc.content, tc.reportPhase, contractHistory(tc.content))
			if !out.committed || c.selected != nil || len(c.fired) != 0 {
				t.Fatalf("outcome = %+v selected = %+v fired = %v", out, c.selected, c.fired)
			}
			msg := out.assistantMsg
			if msg.Content != tc.want {
				t.Fatalf("display = %q, want %q", msg.Content, tc.want)
			}
			if msg.Kind != api.MessageKindCompletionReport || msg.CompletionReport == nil || msg.Visibility != api.MessageVisibilityTranscript {
				t.Fatalf("message = %+v", msg)
			}
			g := msg.Grounding
			if g == nil || !g.Traced || g.EvidenceOptional || g.HostAssembled {
				t.Fatalf("grounding = %+v", g)
			}
			// D6: the one-report-per-batch latch closes on the grounded report.
			if c.accepted != 1 {
				t.Fatalf("batch latch fired %d times", c.accepted)
			}
			// D7: no closeout check claims a citation sat in prose.
			if g.ProseLeakCount != 0 || g.ProseAdvisoryCount != 0 {
				t.Fatalf("prose counts: %+v", g)
			}
			for _, check := range g.Checks {
				if check.ID == "prose_duplication" || check.ID == "prose_advisories" || strings.Contains(check.Summary, "typed") {
					t.Fatalf("false check: %+v", check)
				}
			}
		})
	}
}

// D6: an exempt reply is grounded, so it closes the batch too.
func TestEvidenceOptionalReplyClosesTheBatch(t *testing.T) {
	c := newCloseoutContract(t)
	const content = "You're welcome."
	history := []api.Message{{ID: "user", Role: api.MessageRoleUser, Content: "Thanks."}, {ID: "slot", Role: api.MessageRoleAssistant, Content: content}}
	out, _ := c.drive(t, "implement_synthesis", content, false, history)
	if !out.committed || c.accepted != 1 || !out.assistantMsg.Grounding.EvidenceOptional {
		t.Fatalf("outcome = %+v accepted = %d", out, c.accepted)
	}
}

// AC-CLO-17: declaring a verification reports the assessment and manufactures no
// receipt: nothing but the citation is evidence.
func TestVerificationDeclarationIsAnAssessmentOnly(t *testing.T) {
	c := newCloseoutContract(t)
	const content = "Done [read#1:2].\n[verify: project - All green]"
	out, _ := c.drive(t, "implement_synthesis", content, false, contractHistory(content))
	g := out.assistantMsg.Grounding
	if g == nil || g.Verification == nil || g.Verification.Method != "project" || g.Verification.Reason != "All green" {
		t.Fatalf("grounding = %+v", g)
	}
	if len(g.CitedEvidence) != 1 || g.CitedEvidence[0].Handle != "read#1" {
		t.Fatalf("cited = %+v", g.CitedEvidence)
	}
}

// Document repair replaces the whole fence, including citations.
func TestCloseoutDocumentDefectRefusedBeforeCitations(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hints := loadCoordinatorTestHintConfig(t)
	st := &promptLoopTurnState{
		coordinatorFrame: testReportFrame(), draftSlotID: "slot-1", draftSlotAppended: true, turnBatchState: turnBatchState{turnTools: []string{"read"}},
	}
	st.reader = testCoordinatorReader(t, st.offeredToolNames...)
	ledger := evidence.Ledger{
		Handles: map[string]evidence.Record{
			"read#1": {Handle: "read#1", Kind: "read", Path: "src/a.go", Body: []string{"package main"}},
		},
		ByPath:       map[string][]string{"src/a.go": {"read#1"}},
		PathFidelity: map[string]string{"src/a.go": "structured"},
	}
	var assembled bool
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig:     hints,
			RejectFmt:      guidance.NewStaticRejectFormatter(hints),
			EvidenceLedger: closeoutLedgerReader{ledger: ledger},
			CheckRunReportDocument: func(_ context.Context, _ string, _ guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error) {
				return []guidance.ReportDocumentIssue{{
					Code:   policycode.ReportClaimUnreported,
					Reason: `finding "c9" has no answers`,
					Count:  1,
				}}, nil
			},
			EvaluateCloseoutBlock: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				code := policycode.ReportClaimUnreported
				if gc.Rejection.RejectObservation != guidance.ReportDocumentObservation(code.String()) {
					t.Fatalf("observation = %q, want the document defect refused before the citation check", gc.Rejection.RejectObservation)
				}
				return &oar.Decision{Code: code, Data: gc.RejectData[code.String()]}, nil
			},
			AssembleLedgerCloseout: func(_ context.Context, _, _ string, _ []string, _ guidance.CloseoutDraft, _ int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
				assembled = true
				return guidance.CoordinatorCompletionReport{Synthesis: "assembled"}, nil
			}, CloseoutTrackingDeps: CloseoutTrackingDeps{NoteCloseoutGroundingReject: func(_ context.Context, _, code, _ string, _ guidance.CloseoutDraft, _ []jsonshape.Issue) (int, string) {
				return 1, ""
			}},
		},
		Projection: ProjectionDeps{
			AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
			UpdateMessage:      func(context.Context, string, string, api.Message) error { return nil },
		},
	})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "research"},
		{ID: "slot-1", Role: api.MessageRoleAssistant, Content: "no citations here", Visibility: api.MessageVisibilityInternal},
	}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		context.Background(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()},
		"s1", "implement_synthesis", st, history,
		api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: "no citations here"},
		markdownRead("no citations here [missing#1]", false),
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if assembled {
		t.Fatal("a document-defective draft must not be assembled for commit")
	}
	if out.committed || !out.retry {
		t.Fatalf("outcome = %+v, want a document refusal with a repair retry", out)
	}
	codes := st.closeoutRetry.codes
	if len(codes) != 1 || codes[0] != policycode.ReportClaimUnreported.String() {
		t.Fatalf("refusal codes = %v, want the document defect refused first", codes)
	}
}

func TestCloseoutReportUsesOnePolicyOccurrence(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	root := testutil.CheckoutRoot(t)
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)
	cfg := loadCoordinatorTestHintConfig(t)
	for _, code := range []string{policycode.PresentMarkdownEmbed.String(), policycode.PresentImageUnobserved.String(), policycode.InvestNoNewEvidence.String(), policycode.SynthNoNewEvidence.String()} {
		rule, _ := rules.Get(code)
		rule.OnFire = []oar.OnFireAction{oar.OnFireIncrementCounter}
	}
	for _, tc := range []struct {
		name, surface, evidence, body, code string
		duplicate                           bool
	}{
		{"format precedes citation repair", "implement_investigate", "missing#1", "![image](90dcba36-946a-46c6-933d-e94207b897ab)", policycode.PresentMarkdownEmbed.String(), false},
		{"unobserved image precedes citation repair", "implement_investigate", "missing#1", "![capture](https://placeholder.example/648x440?text=Capture)", policycode.PresentImageUnobserved.String(), false},
		{"investigate duplicate", "implement_investigate", "command#1", "Earlier result.", policycode.InvestNoNewEvidence.String(), true},
		{"synthesis duplicate", "implement_synthesis", "command#1", "Earlier result.", policycode.SynthNoNewEvidence.String(), true},
		{"new observation", "implement_investigate", "command#2", "New result.", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &api.Session{ID: t.Name(), WorkspacePath: t.TempDir()}
			history := []api.Message{
				{ID: "user", Role: api.MessageRoleUser, Content: "Inspect the result.", Visibility: api.MessageVisibilityTranscript},
				{ID: "prior", Role: api.MessageRoleAssistant, Content: "Earlier result.", Visibility: api.MessageVisibilityTranscript, Grounding: &api.CitationGrounding{CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "command#1"}}}},
				{ID: "draft", Role: api.MessageRoleAssistant},
			}
			calls := 0
			var selected *oar.Decision
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Closeout: CloseoutDeps{
					HintConfig:     cfg,
					RejectFmt:      guidance.NewStaticRejectFormatter(cfg),
					EvidenceLedger: closeoutLedgerReader{ledger: evidence.AssembleLedger([]evidence.Record{{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand, Body: []string{"prior"}}, {Handle: "command#2", Kind: "command", Shape: evidence.ShapeCommand, Body: []string{"new"}}})},
					EvaluateCloseoutBlock: func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
						calls++
						gc.Session.SessionID = sess.ID
						result, err := pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorCloseoutCheck, gc)
						if err != nil {
							return nil, err
						}
						selected = result.Decision
						return selected, nil
					},
				},
				Projection: ProjectionDeps{
					AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
				},
			})
			st := &promptLoopTurnState{draftSlotID: "draft", draftSlotAppended: true, turnBatchState: turnBatchState{turnTools: []string{"command"}}}
			st.reader = testCoordinatorReader(t, st.offeredToolNames...)
			read := markdownRead(tc.body+" ["+tc.evidence+"]", false)
			out, err := loop.Closeout.handleAcceptedCloseoutReport(t.Context(), sess, sess.ID, tc.surface, st, history, history[2], read)
			testutil.FailErr(t, "check report", err)
			if calls != 1 {
				t.Fatalf("report generated %d policy occurrences", calls)
			}
			if tc.code == "" {
				if !out.committed {
					t.Fatalf("new evidence did not commit: %+v", out)
				}
				return
			}
			if selected == nil || selected.Code.String() != tc.code || !carriesRuleCopy(selected.Copy) {
				t.Fatalf("closeout did not retain evaluated decision: %+v", selected)
			}
			if out.committed || out.endWithoutAssemble != tc.duplicate || out.retry == tc.duplicate {
				t.Fatalf("closeout lifecycle changed: %+v", out)
			}
			rule, _ := rules.Get(tc.code)
			if count := pipeline.Counters().Get(sess.ID, rule.Qualified(), oar.CounterFire); count != 1 {
				t.Fatalf("rule fired %d times", count)
			}
		})
	}
}

// AC-CLO-12: an accepted report's finding keeps the source its fence named.
func TestCommittedFindingKeepsItsWhere(t *testing.T) {
	c := newCloseoutContract(t)
	content := "Done [read#1:2].\n\n```json\n{\"findings\":[{\"id\":\"f\",\"title\":\"T\",\"where\":[{\"path\":\"a.go\",\"line\":2}]}]}\n```"
	out, _ := c.drive(t, "implement_synthesis", content, true, contractHistory(content))
	if !out.committed || c.selected != nil {
		t.Fatalf("outcome = %+v selected = %+v", out, c.selected)
	}
	meta := out.assistantMsg.CompletionReport
	if meta == nil || len(meta.Findings) != 1 || len(meta.Findings[0].Where) != 1 {
		t.Fatalf("report metadata = %+v", meta)
	}
	if where := meta.Findings[0].Where[0]; where.Path != "a.go" || where.Line != 2 {
		t.Fatalf("where = %+v", where)
	}
}

// carriesRuleCopy reports whether a decision kept the rule's evaluated copy:
// every shipped rule says what happened and why.
func carriesRuleCopy(copy map[string]string) bool {
	for _, member := range []string{"what", "cause"} {
		if copy[member] == "" {
			return false
		}
	}
	return true
}
