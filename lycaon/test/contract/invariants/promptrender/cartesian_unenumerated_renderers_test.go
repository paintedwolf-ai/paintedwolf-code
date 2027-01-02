package promptrender_test

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/promptattach/docformat"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/session/turnnudges"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

// GAP-18: gate-feedback leaves are discovered from the catalog (never hardcoded),
// and every discovered leaf renders non-empty output with signals present and absent.
func TestGateFeedbackLeavesDiscoveredFromCatalog(t *testing.T) {
	t.Parallel()
	s, err := promptrender.LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)
	gateCat, err := feedback.LoadGateFeedbackCatalogWithCatalog(s.Catalog)
	contractcheck.FailErr(t, "LoadGateFeedbackCatalogWithCatalog", err)

	leaves := gateCat.GateIDs()
	if len(leaves) == 0 {
		t.Fatalf("gate-feedback catalog discovered 0 leaves")
	}
	if !slices.IsSorted(leaves) {
		t.Fatalf("gate-feedback GateIDs not sorted: %v", leaves)
	}
	for _, leaf := range leaves {
		for _, withSignals := range []bool{true, false} {
			fCtx := map[string]any{}
			if withSignals {
				fCtx = feedback.PlanStubGateExtras("")
				fCtx["advance_when_gate_met"] = "coordinator"
				fCtx["review_agents"] = []string{"skeptic"}
			}
			out, rErr := gateCat.RenderGateFeedback(t.Context(), leaf, fCtx)
			contractcheck.FailErr(t, "RenderGateFeedback "+leaf, rErr)
			if strings.TrimSpace(out) == "" {
				t.Errorf("gate-feedback leaf %q (withSignals=%t) rendered empty", leaf, withSignals)
			}
		}
	}
}

// GAP-15: RenderBlueprintInject across reachable nil/blank/no-frontmatter/frontmatter states.
func TestBlueprintInjectCartesianWitness(t *testing.T) {
	t.Parallel()
	s, err := promptrender.LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)
	renderer := prompts.NewInjectRenderer(s.Engine())

	// Non-trigger states must return empty output without error.
	noOpCases := []struct {
		name     string
		renderer *prompts.InjectRenderer
		view     *inject.BlueprintView
	}{
		{"nil_renderer", nil, &inject.BlueprintView{Path: "docs/bp.md"}},
		{"nil_view", renderer, nil},
		{"blank_path", renderer, &inject.BlueprintView{Path: "   "}},
	}
	for _, tc := range noOpCases {
		out, rErr := inject.RenderBlueprintInject(t.Context(), tc.renderer, "sess-bp", tc.view)
		contractcheck.FailErr(t, "RenderBlueprintInject "+tc.name, rErr)
		if out != "" {
			t.Errorf("%s: got %q, want empty", tc.name, out)
		}
	}

	// Positive states: path only, and path with multiple frontmatter rows.
	positiveCases := []struct {
		name     string
		view     *inject.BlueprintView
		contains []string
	}{
		{
			name:     "path_without_frontmatter",
			view:     &inject.BlueprintView{Path: "docs/blueprints/release.md"},
			contains: []string{inject.BlueprintInjectSentinel, "docs/blueprints/release.md"},
		},
		{
			name: "path_with_frontmatter",
			view: &inject.BlueprintView{
				Path: "docs/blueprints/release.md",
				Frontmatter: []inject.BlueprintField{
					{Key: "status", Value: "active"},
					{Key: "owner", Value: "platform"},
				},
			},
			contains: []string{inject.BlueprintInjectSentinel, "docs/blueprints/release.md", "status", "active", "owner", "platform"},
		},
	}
	for _, tc := range positiveCases {
		out, rErr := inject.RenderBlueprintInject(t.Context(), renderer, "sess-bp", tc.view)
		contractcheck.FailErr(t, "RenderBlueprintInject "+tc.name, rErr)
		for _, want := range tc.contains {
			if !strings.Contains(out, want) {
				t.Errorf("%s: missing %q in rendered blueprint inject:\n%s", tc.name, want, out)
			}
		}
	}
}

// GAP-17: turnnudges.Service.SecretWithheld positive delivery (with & without user guidance)
// for chats and workers, and non-trigger negative cases (nil session, nil service).
func TestSecretWithheldNudgeCartesianWitness(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s, err := promptrender.LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)

	states, err := hoststate.CoordinatorStates(t.Context())
	contractcheck.FailErr(t, "CoordinatorStates", err)
	idx := slices.IndexFunc(states, func(st hoststate.CoordinatorState) bool {
		return !st.Excluded && st.Overlay.ID == "stock" && st.SessionMode == api.SessionModeAgent
	})
	if idx < 0 {
		t.Fatalf("no stock Agent coordinator state found")
	}
	auth, err := hoststate.FreezeTurnAuthority(t.Context(), states[idx])
	contractcheck.FailErr(t, "FreezeTurnAuthority", err)

	svc := turnnudges.New(turnload.NewLedger(), nil)
	svc.SetPrompts(s.Engine())
	coordSess := &api.Session{ID: "coord-secret-withheld"}

	// Positive: with user guidance.
	withGuidance := svc.SecretWithheld(t.Context(), coordSess, auth.Reader, "use a mock fixture token instead")
	if withGuidance.Empty() {
		t.Fatalf("SecretWithheld (with guidance) returned empty nudge")
	}
	if withGuidance.SignalID != string(anchor.OutboundSecretWithheld) {
		t.Errorf("SignalID = %q, want %q", withGuidance.SignalID, anchor.OutboundSecretWithheld)
	}
	for _, want := range []string{"[host:coordinator-secret-withheld]", "The user said what to do instead: use a mock fixture token instead"} {
		if !strings.Contains(withGuidance.Content, want) {
			t.Errorf("with-guidance nudge missing %q:\n%s", want, withGuidance.Content)
		}
	}

	// Positive: empty/whitespace guidance omits the optional clause.
	noGuidance := svc.SecretWithheld(t.Context(), coordSess, auth.Reader, "   ")
	if noGuidance.Empty() {
		t.Fatalf("SecretWithheld (empty guidance) returned empty nudge")
	}
	if !strings.Contains(noGuidance.Content, "[host:coordinator-secret-withheld]") {
		t.Errorf("empty-guidance nudge missing header:\n%s", noGuidance.Content)
	}
	if strings.Contains(noGuidance.Content, "The user said what to do instead:") {
		t.Errorf("empty-guidance nudge should omit user-guidance clause:\n%s", noGuidance.Content)
	}

	// A worker's own request can be withheld, so it gets the same notice.
	workerSess := &api.Session{ID: "worker-child", ParentSessionID: "coord-secret-withheld"}
	if got := svc.SecretWithheld(t.Context(), workerSess, auth.Reader, "use a mock fixture token instead"); got.Content != withGuidance.Content {
		t.Errorf("a worker's notice = %q, want the chat's %q", got.Content, withGuidance.Content)
	}

	// Negative non-triggers: nil session, nil service.
	if got := svc.SecretWithheld(t.Context(), nil, auth.Reader, "ignored"); !got.Empty() {
		t.Errorf("nil session should not receive SecretWithheld nudge, got %+v", got)
	}
	var nilSvc *turnnudges.Service
	if got := nilSvc.SecretWithheld(t.Context(), coordSess, auth.Reader, "ignored"); !got.Empty() {
		t.Errorf("nil service should not receive SecretWithheld nudge, got %+v", got)
	}
}

// GAP-11: internal/pythoncatalog discovery, help, examples, and read-only pip renderers.
func TestPythonCatalogRenderersCartesianWitness(t *testing.T) {
	t.Parallel()
	rawManifest, err := json.Marshal(pythoncatalog.ImageManifest{
		SchemaVersion: pythoncatalog.ImageManifestSchemaVersion,
		ImageID:       "pw-py-cartesian-fixture",
		BuiltAt:       "2026-12-05T00:00:00Z",
		Target:        "wasm32-wasi",
		PackagesRoot:  "/site-packages",
		Interpreter:   pythoncatalog.InterpreterInfo{Name: "CPython", Version: "3.12.9"},
		Distributions: []pythoncatalog.DistributionRecord{
			{Name: "PyYAML", NormalizedName: "pyyaml", Version: "6.0.2", License: "MIT", Public: true, Imports: []string{"yaml"}, DistInfoPath: "PyYAML-6.0.2.dist-info"},
			{Name: "pypdf", NormalizedName: "pypdf", Version: "5.4.0", License: "BSD-3-Clause", Public: true, Imports: []string{"pypdf"}, DistInfoPath: "pypdf-5.4.0.dist-info"},
			{Name: "json5", NormalizedName: "json5", Version: "0.10.0", License: "Apache-2.0", Public: true, Imports: []string{"json5"}, DistInfoPath: "json5-0.10.0.dist-info"},
			{Name: "Pillow", NormalizedName: "pillow", Version: "11.1.0", License: "MIT-CMU", Public: true, Imports: []string{"PIL"}, DistInfoPath: "pillow-11.1.0.dist-info"},
		},
		BundledFonts: []pythoncatalog.BundledFontRecord{
			{
				Family:    "DejaVu Sans",
				Style:     "Regular",
				ImagePath: "fonts/DejaVuSans.ttf",
				GuestPath: "/fonts/DejaVuSans.ttf",
				SHA256:    strings.Repeat("a", 64),
				License:   "Bitstream Vera",
			},
		},
		StdlibCapabilities: []string{"json", "csv", "sqlite3"},
	})
	contractcheck.FailErr(t, "marshal fixture manifest", err)
	manifest, err := pythoncatalog.ParseImageManifest(rawManifest)
	contractcheck.FailErr(t, "ParseImageManifest", err)
	contractcheck.FailErr(t, "manifest.Validate", manifest.Validate())

	publicDists := manifest.PublicDistributions()
	if len(publicDists) == 0 {
		t.Fatalf("bundled python manifest has 0 public distributions")
	}

	// Compact discovery summary.
	compact := pythoncatalog.RenderCompactDiscoverySummary(manifest)
	for _, want := range []string{manifest.Interpreter.Version, pythoncatalog.ExternalPythonRoute} {
		if !strings.Contains(compact, want) {
			t.Errorf("RenderCompactDiscoverySummary missing %q", want)
		}
	}

	// The inventory command must enumerate every public distribution in the manifest.
	inventory, err := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{pythoncatalog.InventorySubcommand}, false)
	contractcheck.FailErr(t, pythoncatalog.InventoryCommand, err)
	if inventory.ExitStatus != 0 {
		t.Errorf("%s: exit=%d stderr=%q", pythoncatalog.InventoryCommand, inventory.ExitStatus, inventory.Stderr)
	}
	for _, d := range publicDists {
		if !strings.Contains(inventory.Stdout, d.Name) {
			t.Errorf("%s omitted public distribution %q", pythoncatalog.InventoryCommand, d.Name)
		}
	}

	// Targeted help: empty == compact, matching dist, and miss fallback.
	if got := pythoncatalog.RenderTargetedHelp(manifest, "  ", false); got != compact {
		t.Errorf("RenderTargetedHelp(empty) diverged from RenderCompactDiscoverySummary")
	}
	first := publicDists[0]
	if got := pythoncatalog.RenderTargetedHelp(manifest, first.Name, false); !strings.Contains(got, first.Name) {
		t.Errorf("RenderTargetedHelp(%q) missing package name:\n%s", first.Name, got)
	}
	if got := pythoncatalog.RenderTargetedHelp(manifest, "zz_nonexistent_capability_xyz", false); !strings.Contains(got, pythoncatalog.InventoryCommand) {
		t.Errorf("RenderTargetedHelp(miss) does not lead to %q:\n%s", pythoncatalog.InventoryCommand, got)
	}

	// Curated examples: every example whose distribution/stdlib is present in manifest is discoverable.
	for _, ex := range pythoncatalog.OnDemandExamples() {
		if ex.Distribution != "" {
			if _, ok := manifest.FindDistribution(ex.Distribution); !ok {
				continue
			}
		}
		if ex.StdlibModule != "" && !slices.Contains(manifest.StdlibCapabilities, ex.StdlibModule) {
			continue
		}
		if len(ex.TaskPhrases) == 0 {
			continue
		}
		// Words around what it asks for do not hide an example.
		for _, query := range []string{ex.ID + " zz_unknown_word", "zz_unknown_word " + ex.TaskPhrases[0] + " zz_other_word"} {
			if got := pythoncatalog.RenderTargetedHelp(manifest, query, false); !strings.Contains(got, "("+ex.ID+")") {
				t.Errorf("RenderTargetedHelp(%q) does not lead to example %q:\n%s", query, ex.ID, got)
			}
		}
		rendered, matched := pythoncatalog.RenderPackageExamples(manifest, ex.TaskPhrases[0])
		if matched == 0 || !strings.Contains(rendered, ex.Title) {
			t.Errorf("example %q (%q) not rendered via task phrase %q (matched=%d)", ex.ID, ex.Title, ex.TaskPhrases[0], matched)
		}
	}

	// ExecuteReadOnlyPip across read-only forms, missing package, mutation diagnostics, and invalid args.
	listCols, err := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{"list"}, false)
	contractcheck.FailErr(t, "pip list", err)
	if listCols.ExitStatus != 0 || !strings.Contains(listCols.Stdout, first.Name) {
		t.Errorf("pip list failed: exit=%d stdout=%q stderr=%q", listCols.ExitStatus, listCols.Stdout, listCols.Stderr)
	}

	listJSON, err := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{"list", "--format=json"}, false)
	contractcheck.FailErr(t, "pip list --format=json", err)
	var rows []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	contractcheck.FailErr(t, "unmarshal pip list json", json.Unmarshal([]byte(listJSON.Stdout), &rows))
	if listJSON.ExitStatus != 0 || len(rows) != len(manifest.Distributions) {
		t.Errorf("pip list --format=json: exit=%d len=%d want %d", listJSON.ExitStatus, len(rows), len(manifest.Distributions))
	}

	freezeRes, err := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{"freeze"}, false)
	contractcheck.FailErr(t, "pip freeze", err)
	if freezeRes.ExitStatus != 0 || !strings.Contains(freezeRes.Stdout, first.Name+"=="+first.Version) {
		t.Errorf("pip freeze missing %s==%s", first.Name, first.Version)
	}

	showHit, err := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{"show", first.Name}, false)
	contractcheck.FailErr(t, "pip show hit", err)
	if showHit.ExitStatus != 0 || !strings.Contains(showHit.Stdout, "Name: "+first.Name) {
		t.Errorf("pip show %q failed: exit=%d stdout=%q", first.Name, showHit.ExitStatus, showHit.Stdout)
	}

	showMiss, err := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{"show", "definitely_not_installed_pkg"}, false)
	contractcheck.FailErr(t, "pip show miss", err)
	if showMiss.ExitStatus != 1 || showMiss.Diagnostic == nil {
		t.Errorf("pip show miss: exit=%d diag=%v, want exit=1 and diagnostic", showMiss.ExitStatus, showMiss.Diagnostic)
	}

	for _, mut := range []string{"install", "uninstall", "download", "wheel", "upgrade"} {
		res, mErr := pythoncatalog.ExecuteReadOnlyPip(manifest, []string{mut, "requests"}, false)
		contractcheck.FailErr(t, "pip "+mut, mErr)
		if res.ExitStatus != 1 || res.Diagnostic == nil || res.Diagnostic.Kind != pythoncatalog.DiagnosticImageMutation {
			t.Errorf("pip %s: exit=%d diag=%+v, want exit=1 and %s", mut, res.ExitStatus, res.Diagnostic, pythoncatalog.DiagnosticImageMutation)
		}
	}

	for _, badArgs := range [][]string{{}, {"unsupported-subcmd"}} {
		res, bErr := pythoncatalog.ExecuteReadOnlyPip(manifest, badArgs, false)
		contractcheck.FailErr(t, "pip bad args", bErr)
		if res.ExitStatus != 2 || strings.TrimSpace(res.Stderr) == "" {
			t.Errorf("pip %v: exit=%d stderr=%q, want exit=2 and usage/error", badArgs, res.ExitStatus, res.Stderr)
		}
	}
}

// GAP-20: internal/promptattach model-facing framing, hints, docformat, forwarding, and ingestion.
func TestPromptAttachRenderersCartesianWitness(t *testing.T) {
	t.Parallel()

	// FormatFence: untruncated, truncated, and embedded triple-backtick fence expansion.
	for _, truncated := range []bool{false, true} {
		fenced := promptattach.FormatFence(`a"b.txt`, "text/plain", "line1\n```code```\nline2", truncated, `bytes="20"`)
		if !strings.HasPrefix(fenced, "````attachment ") {
			t.Errorf("FormatFence(truncated=%t) did not expand fence past embedded backticks:\n%s", truncated, fenced)
		}
		if !strings.Contains(fenced, `filename="a\"b.txt"`) {
			t.Errorf("FormatFence did not escape filename quotes:\n%s", fenced)
		}
	}

	// BodyHint: structured query MIME vs plain text.
	if got := promptattach.BodyHint("application/json", "a.json"); !strings.Contains(got, "jq . a.json") {
		t.Errorf("BodyHint(json) missing jq command: %q", got)
	}
	if got := promptattach.BodyHint("text/plain", "a.txt"); !strings.Contains(got, "grep -n PATTERN a.txt") {
		t.Errorf("BodyHint(text) missing grep command: %q", got)
	}
	if got := promptattach.TruncationMarker(10, 40); got != "[attachment truncated: kept 10 of 40 bytes]" {
		t.Errorf("TruncationMarker = %q", got)
	}
	if got := promptattach.VideoHint("clip.mp4"); !strings.Contains(got, "clip.mp4") {
		t.Errorf("VideoHint missing path: %q", got)
	}
	if got := promptattach.SubjectBindingNotice(nil); !strings.Contains(got, "user attachment(s)") {
		t.Errorf("SubjectBindingNotice(nil) = %q, want generic attachment notice", got)
	}
	if got := promptattach.SubjectBindingNotice([]string{"spec.pdf", "notes.txt"}); !strings.Contains(got, "spec.pdf") || !strings.Contains(got, "notes.txt") {
		t.Errorf("SubjectBindingNotice missing sources: %q", got)
	}

	// ForwardedAttachment.Hint across all 5 ForwardedKind variants.
	forwardedCases := []struct {
		att  promptattach.ForwardedAttachment
		want string
	}{
		{promptattach.ForwardedAttachment{Filename: "a.txt", MIME: "text/plain", Path: "p/a.txt", SizeBytes: 10, Kind: promptattach.ForwardedPayload}, "sed -n 1,80p p/a.txt"},
		{promptattach.ForwardedAttachment{Filename: "img.png", MIME: "image/png", Path: "p/img.png", SizeBytes: 10, Kind: promptattach.ForwardedPayload}, promptattach.PathImageHintPrefix + "p/img.png]"},
		{promptattach.ForwardedAttachment{Filename: "f.go", MIME: "text/plain", Path: "src/f.go", Kind: promptattach.ForwardedPathFile, StartLine: 10, EndLine: 25}, promptattach.PathFileHintPrefix + "src/f.go:10-25]"},
		{promptattach.ForwardedAttachment{Filename: "dir", Path: "src/pkg", Kind: promptattach.ForwardedPathFolder}, promptattach.PathFolderHintPrefix + "src/pkg]"},
		{promptattach.ForwardedAttachment{Filename: "ext.go", MIME: "text/plain", Path: "/ext/ext.go", Kind: promptattach.ForwardedExternalFile, StartLine: 5}, promptattach.PathFileHintPrefix + "/ext/ext.go:5]"},
		{promptattach.ForwardedAttachment{Filename: "extdir", Path: "/ext/dir", Kind: promptattach.ForwardedExternalFolder}, promptattach.PathFolderHintPrefix + "/ext/dir]"},
	}
	for _, tc := range forwardedCases {
		if got := tc.att.Hint(); !strings.Contains(got, tc.want) {
			t.Errorf("ForwardedAttachment(%s).Hint() = %q, want substring %q", tc.att.Kind, got, tc.want)
		}
	}

	// docformat detection across all 8 document formats + negative non-document.
	allDocFormats := []docformat.Format{
		docformat.PDF, docformat.DOCX, docformat.XLSX, docformat.PPTX,
		docformat.ODT, docformat.ODS, docformat.ODP, docformat.RTF,
	}
	for _, f := range allDocFormats {
		detected, ok := docformat.Detect("sample"+docformat.Ext(f), docformat.MIME(f), nil)
		if !ok || detected != f {
			t.Errorf("docformat.Detect(%s) = (%q, %t), want (%q, true)", f, detected, ok, f)
		}
	}
	if _, ok := docformat.Detect("plain.txt", "text/plain", []byte("hello")); ok {
		t.Errorf("docformat.Detect falsely classified text/plain as document")
	}

	// End-to-end IngestAttachments: plain text, structured JSON, RTF extraction, and dedup.
	store := blobstore.Store{Root: t.TempDir(), Dir: "prompt-attachments"}
	caps := promptattach.Active()
	txtReceipt, err := promptattach.Upload(t.Context(), store, caps, nil, "notes.txt", "text/plain", bytes.NewReader([]byte("hello attachment\nsecond line\n")))
	contractcheck.FailErr(t, "Upload text", err)
	jsonReceipt, err := promptattach.Upload(t.Context(), store, caps, nil, "data.json", "application/json", bytes.NewReader([]byte(`{"ok":true}`)))
	contractcheck.FailErr(t, "Upload json", err)
	rtfReceipt, err := promptattach.Upload(t.Context(), store, caps, nil, "brief.rtf", "application/rtf", bytes.NewReader([]byte(`{\rtf1\ansi Cartesian RTF body}`)))
	contractcheck.FailErr(t, "Upload rtf", err)

	ingested, err := promptattach.IngestAttachments(t.Context(), store, caps, promptattach.NewTurnPreviewBudget(caps), nil, []api.PromptAttachmentPart{
		{BlobID: txtReceipt.BlobID},
		{BlobID: txtReceipt.BlobID}, // duplicate blob ID must deduplicate
		{BlobID: jsonReceipt.BlobID},
		{BlobID: rtfReceipt.BlobID},
	})
	contractcheck.FailErr(t, "IngestAttachments", err)
	if len(ingested.Parts) != 3 {
		t.Fatalf("IngestAttachments parts = %d, want 3 (deduplicated)", len(ingested.Parts))
	}
	joined := promptattach.JoinUserText("Inspect these attachments.", ingested.Fences())
	for _, want := range []string{"Inspect these attachments.", "hello attachment", `{"ok":true}`, "jq .", "Cartesian RTF body"} {
		if !strings.Contains(joined, want) {
			t.Errorf("JoinUserText missing %q:\n%s", want, joined)
		}
	}
}

type capturePromptSummarizer struct {
	prompts []string
}

func (c *capturePromptSummarizer) Summarize(_ context.Context, _, userPrompt string, _ int) (string, error) {
	c.prompts = append(c.prompts, userPrompt)
	return `{"facts":["observed"],"completed":[],"reacquire":[]}`, nil
}

// GAP-21: compaction summary page preserves attachment provenance and distinguishes
// host_secret_redaction vs host_secret_references across compaction transitions.
func TestCompactionInputPreservationCartesianWitness(t *testing.T) {
	t.Parallel()

	secretSpan := api.RedactedSpan{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}
	refSpan := api.RedactedSpan{Field: "content", Start: 6, Length: 59, Kind: api.RedactionKindManagedReference}

	cases := []struct {
		name           string
		msg            compaction.ContextMessage
		wantRedaction  bool
		wantReferences bool
		wantSubstrings []string
	}{
		{
			name:           "clean_assistant_no_transport_leak",
			msg:            compaction.ContextMessage{Role: string(api.MessageRoleAssistant), Content: "Inspected repository cleanly."},
			wantRedaction:  false,
			wantReferences: false,
			wantSubstrings: []string{"Inspected repository cleanly."},
		},
		{
			name: "secret_redaction_only",
			msg: compaction.ContextMessage{
				Role: string(api.MessageRoleTool), Content: "token=[REDACTED]",
				ContextMessageProvenance: compaction.ContextMessageProvenance{
					HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{secretSpan}),
				},
			},
			wantRedaction:  true,
			wantReferences: false,
		},
		{
			name: "managed_reference_only",
			msg: compaction.ContextMessage{
				Role: string(api.MessageRoleTool), Content: "token={{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}",
				ContextMessageProvenance: compaction.ContextMessageProvenance{
					HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{refSpan}),
				},
			},
			wantRedaction:  false,
			wantReferences: true,
		},
		{
			name: "secret_redaction_and_managed_reference",
			msg: compaction.ContextMessage{
				Role: string(api.MessageRoleTool), Content: "raw=[REDACTED] ref={{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}",
				ContextMessageProvenance: compaction.ContextMessageProvenance{
					HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{secretSpan, refSpan}),
				},
			},
			wantRedaction:  true,
			wantReferences: true,
		},
		{
			name: "attachment_content_part_preserved",
			msg: compaction.ContextMessage{
				Role:    string(api.MessageRoleUser),
				Content: "Review attached report.",
				ContentParts: []api.MessageContentPart{
					{Content: "Review attached report.", Origin: api.MessageOriginUser},
					{
						Content:   "```attachment filename=\"report.txt\" mime=\"text/plain\" truncated=\"false\"\nquarterly summary\n```",
						Origin:    api.MessageOriginAttachment,
						Source:    "report.txt",
						MediaType: "text/plain",
						Path:      ".paintedwolf/attachments/report.txt",
						SizeBytes: 18,
					},
				},
			},
			wantRedaction:  false,
			wantReferences: false,
			wantSubstrings: []string{"quarterly summary", "report.txt"},
		},
	}

	currentReq := &api.Message{Role: api.MessageRoleUser, Content: "Continue verification."}
	cfg := compaction.DefaultCompactionConfig()
	cfg.SummaryInputTokens = 8192
	cfg.SummaryMessageTokens = 512
	for _, tc := range cases {
		capture := &capturePromptSummarizer{}
		apiMsg := compaction.ContextMessageToAPI(tc.msg)
		apiMsg.ID = "msg-" + tc.name
		apiMsg.Ord = 1
		_, err := compaction.NewSimpleCompactor(cfg, capture).EnrichContinuation(t.Context(), compaction.SessionInfo{
			ID:             "sess-compact-cartesian",
			CurrentRequest: currentReq,
		}, []api.Message{apiMsg}, &messageview.Continuation{ThroughOrd: 1}, nil)
		contractcheck.FailErr(t, "EnrichContinuation "+tc.name, err)
		if len(capture.prompts) != 1 {
			t.Errorf("%s: captured prompts=%d, want 1", tc.name, len(capture.prompts))
			continue
		}
		prompt := capture.prompts[0]
		if got := strings.Contains(prompt, "host_secret_redaction=true"); got != tc.wantRedaction {
			t.Errorf("%s: host_secret_redaction=true present=%t, want %t", tc.name, got, tc.wantRedaction)
		}
		if got := strings.Contains(prompt, "host_secret_references=true"); got != tc.wantReferences {
			t.Errorf("%s: host_secret_references=true present=%t, want %t", tc.name, got, tc.wantReferences)
		}
		for _, want := range tc.wantSubstrings {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s: missing %q in compaction input:\n%s", tc.name, want, prompt)
			}
		}
	}

	// Non-positive token budget must fail closed.
	zeroCfg := cfg
	zeroCfg.SummaryInputTokens = 0
	if _, err := compaction.NewSimpleCompactor(zeroCfg, &capturePromptSummarizer{}).EnrichContinuation(
		t.Context(),
		compaction.SessionInfo{ID: "s"},
		[]api.Message{{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: "x"}},
		&messageview.Continuation{ThroughOrd: 1},
		nil,
	); err == nil {
		t.Errorf("EnrichContinuation(SummaryInputTokens=0) succeeded, want error")
	}
}

// Every read of a web source says which part it holds, and calls it whole only
// when it is: extent x cached x inline, mapped and ranged views.
func TestFetchedPartCartesianWitness(t *testing.T) {
	t.Parallel()
	short, long := "one line", strings.Repeat("one line of a long source\n", 1000)
	for _, extent := range []string{"", "pages 1-2 of 3", "the first 10 bytes of a longer source", "the first 10 bytes of the text of pages 1-2 of 3"} {
		for _, text := range []string{short, long} {
			for _, cached := range []bool{false, true} {
				res := webresearch.FetchURLResult{URL: "https://example.org/report", Status: 200, ContentType: "application/pdf", Text: text, Extent: extent}
				for view, got := range map[string]string{
					"first view": webresearch.FormatFetchResult(res, fileoutline.Result{}, false, cached),
					"range":      webresearch.FormatFetchRange(res, 1, 5),
					"past end":   webresearch.FormatFetchRange(res, 5000, 5),
				} {
					if extent != "" && (!strings.Contains(got, extent) || strings.Contains(got, "Full body")) {
						t.Errorf("%s of %q (cached %v) does not say its part:\n%s", view, extent, cached, got)
					}
					if extent == "" && (strings.Contains(got, "read: ") || strings.Contains(got, "The part that was read")) {
						t.Errorf("%s of a whole source names a part:\n%s", view, got)
					}
				}
			}
		}
	}
}
