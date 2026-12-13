package command

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func TestFitChangedFilesExactBoundaryAndEscapedBytes(t *testing.T) {
	base := ProgramOutcome{
		ProgramID:        "prog-budget",
		DetailRef:        "output:program-source:prog-budget",
		State:            "completed",
		Status:           0,
		ExecutedChildren: 1,
		CompletedEffects: 3,
	}
	// Include quotes, backslashes, tabs, newlines, and multibyte Unicode to verify
	// literaljson.Marshal exact byte accounting.
	effects := []string{
		`$scratch/a"quote.yml`,
		`$scratch/b\slash.yml`,
		"$scratch/c\ttab-λ.yml",
		"$scratch/d\nnewline-entry.yml",
		"$scratch/nested/directory/longer-filename-01.yml",
		"$scratch/nested/directory/longer-filename-02.yml",
	}
	full := base
	full.ChangedFiles = effects
	fullEncoded, err := literaljson.Marshal(full)
	testutil.FailErr(t, "marshal exact fit", err)
	exactBudget := len(fullEncoded)

	// Exact fit: all effects included, no omission or truncation metadata.
	gotExact, err := fitChangedFiles(base, effects, 0, exactBudget, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit exact", err)
	if !slices.Equal(gotExact.ChangedFiles, effects) {
		t.Fatalf("exact fit changed_files = %v, want %v", gotExact.ChangedFiles, effects)
	}
	if gotExact.OmittedChangedFiles != 0 || gotExact.ChangedFilesTruncated || gotExact.ChangedFilesPath != "" {
		t.Fatalf("exact fit set overflow metadata: %+v", gotExact)
	}

	// 1 byte over: overflow triggers, longest prefix including overflow metadata fits exactBudget-1.
	gotOver, err := fitChangedFiles(base, effects, 0, exactBudget-1, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit 1 byte over", err)
	if !gotOver.ChangedFilesTruncated || gotOver.OmittedChangedFiles == 0 || gotOver.ChangedFilesPath != "$output/prog-budget.effects" {
		t.Fatalf("1 byte over did not mark overflow: %+v", gotOver)
	}
	if len(gotOver.ChangedFiles)+gotOver.OmittedChangedFiles != len(effects) {
		t.Fatalf("prefix %d + omitted %d != total %d", len(gotOver.ChangedFiles), gotOver.OmittedChangedFiles, len(effects))
	}
	overEncoded, err := literaljson.Marshal(gotOver)
	testutil.FailErr(t, "marshal overflow", err)
	if len(gotOver.ChangedFiles) > 0 && len(overEncoded) > exactBudget-1 {
		t.Fatalf("overflow receipt %d bytes exceeds budget %d", len(overEncoded), exactBudget-1)
	}
	// Verify prefix is maximal: adding one more effect would exceed exactBudget-1.
	if len(gotOver.ChangedFiles) < len(effects) {
		next := gotOver
		next.ChangedFiles = effects[:len(gotOver.ChangedFiles)+1]
		next.OmittedChangedFiles = len(effects) - len(next.ChangedFiles)
		nextEncoded, err := literaljson.Marshal(next)
		testutil.FailErr(t, "marshal next prefix", err)
		if len(nextEncoded) <= exactBudget-1 {
			t.Fatalf("prefix was not maximal: prefix %d fit in %d bytes (budget %d)", len(next.ChangedFiles), len(nextEncoded), exactBudget-1)
		}
	}

	// Upstream pre-omitted count forces truncation even when retained slice fits budget.
	gotPre, err := fitChangedFiles(base, effects[:1], 5, exactBudget+512, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit pre-omitted", err)
	if !gotPre.ChangedFilesTruncated || gotPre.OmittedChangedFiles != 5 || !slices.Equal(gotPre.ChangedFiles, effects[:1]) {
		t.Fatalf("pre-omitted fit = %+v, want truncated with 5 omitted and 1 retained", gotPre)
	}

	// Zero-prefix tight-budget edge case: even when 0-prefix + full overflow metadata
	// exceeds budget, serialized output must still respect <= budget whenever base fits.
	baseEncoded, err := literaljson.Marshal(base)
	testutil.FailErr(t, "marshal base", err)
	for _, tightBudget := range []int{len(baseEncoded), len(baseEncoded) + 32, len(baseEncoded) + 64} {
		gotTight, err := fitChangedFiles(base, effects, 0, tightBudget, "$output/prog-budget.effects")
		testutil.FailErr(t, "fit tight budget", err)
		tightBytes, err := literaljson.Marshal(gotTight)
		testutil.FailErr(t, "marshal tight budget", err)
		if len(tightBytes) > tightBudget {
			t.Fatalf("tight budget %d exceeded: serialized %d bytes (%s)", tightBudget, len(tightBytes), tightBytes)
		}
		if len(gotTight.ChangedFiles) != 0 {
			t.Fatalf("tight budget %d unexpectedly kept changed_files: %+v", tightBudget, gotTight.ChangedFiles)
		}
	}
}

func TestSnapshotChangedFilesUsesCanonicalDisplayAndDeduplicatesInOrder(t *testing.T) {
	tctx, app, lib, scratchDir, outputDir := dirDisplayContext(t)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	tctx.RecordChangedFile(filepath.Join(scratchDir, "docker-compose.yml"))
	tctx.RecordChangedFile(filepath.Join(app, "src", "main.go"))
	tctx.RecordChangedFile(filepath.Join(lib, "pkg", "util.go"))
	tctx.RecordChangedFile(filepath.Join(outputDir, "report.txt"))
	tctx.RecordChangedFile(filepath.Join(scratchDir, "docker-compose.yml"))

	got, preOmitted, incomplete := snapshotChangedFiles(tctx)
	want := []string{
		"$scratch/docker-compose.yml",
		"src/main.go",
		"@lib/pkg/util.go",
		"$output/report.txt",
	}
	if preOmitted != 0 || incomplete || !slices.Equal(got, want) {
		t.Fatalf("snapshotChangedFiles = (%v, %d, %v), want (%v, 0, false)", got, preOmitted, incomplete, want)
	}
	for _, entry := range got {
		if filepath.IsAbs(entry) {
			t.Fatalf("canonical address leaked machine-absolute path: %q", entry)
		}
	}
}

func TestApplyChangedFilesOverflowPublishesSessionScopedEffectsAndTruncatesContext(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	folders := scratch.New(cfg)
	own, err := folders.Ensure("session-own")
	testutil.FailErr(t, "own session folders", err)
	other, err := folders.Ensure("session-other")
	testutil.FailErr(t, "other session folders", err)

	appDir := resolvedTempDir(t)
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "session-own"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root-app", Label: "app", Path: appDir, IsPrimary: true}},
			ActiveRootID: "root-app",
		},
		Host: tools.InvocationHost{
			ModelContextWindow: 16384, // 12 KiB command output budget
			SessionScratchDir:  own.Scratch,
			SessionOutputDir:   own.Output,
		},
		Effects: tools.InvocationEffects{Out: out},
	}

	// Exercise > tools.MaxChangedFiles (4096), a filename containing a literal
	// newline, AND repeated post-cap writes interleaved with new post-cap paths
	// to verify lossless bounded-memory spilling, exact first-seen-order dedup,
	// and unambiguous JSONL paging.
	const totalUnique = tools.MaxChangedFiles + 9
	wantAll := make([]string, 0, totalUnique)
	for i := range tools.MaxChangedFiles {
		var rel string
		if i == 1 {
			rel = "nested/with\nnewline/file-001.go"
		} else {
			rel = fmt.Sprintf("nested/module-%04d/very-long-component-name-file-%04d.go", i, i)
		}
		abs := filepath.Join(appDir, filepath.FromSlash(rel))
		tc.RecordSourcePath(abs, api.NavigationEntryKindFile)
		tc.RecordChangedFile(abs)
		wantAll = append(wantAll, rel)
	}
	postCapRels := make([]string, 9)
	for i := range postCapRels {
		postCapRels[i] = fmt.Sprintf("nested/postcap-%02d/very-long-component-name-post-%02d.go", i, i)
		wantAll = append(wantAll, postCapRels[i])
	}
	// Interleave repeated post-cap paths (and a repeat of prefix[0]) with new post-cap paths.
	interleaved := []string{
		postCapRels[0], postCapRels[1], postCapRels[0], postCapRels[2],
		wantAll[0], postCapRels[1], postCapRels[3], postCapRels[4],
		postCapRels[2], postCapRels[5], postCapRels[6], postCapRels[0],
		postCapRels[7], postCapRels[8], postCapRels[8], postCapRels[3],
	}
	for _, rel := range interleaved {
		abs := filepath.Join(appDir, filepath.FromSlash(rel))
		tc.RecordSourcePath(abs, api.NavigationEntryKindFile)
		tc.RecordChangedFile(abs)
	}
	if len(out.ChangedFiles) != tools.MaxChangedFiles {
		t.Fatalf("bounded accumulator retained %d, want cap %d", len(out.ChangedFiles), tools.MaxChangedFiles)
	}

	run := &programRun{
		tc:   tc,
		root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-overflow"}},
	}
	base := ProgramOutcome{
		ProgramID:        "prog-overflow",
		DetailRef:        "output:program-source:prog-overflow",
		State:            "completed",
		Status:           0,
		ExecutedChildren: 1,
		CompletedEffects: totalUnique,
	}
	fitted, err := applyChangedFiles(run, base)
	testutil.FailErr(t, "applyChangedFiles", err)

	if !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles == 0 {
		t.Fatalf("expected overflow truncation, got %+v", fitted)
	}
	if fitted.ChangedFilesPath != "$output/prog-overflow.effects" {
		t.Fatalf("ChangedFilesPath = %q, want $output/prog-overflow.effects", fitted.ChangedFilesPath)
	}
	if len(fitted.ChangedFiles)+fitted.OmittedChangedFiles != totalUnique {
		t.Fatalf("prefix %d + omitted %d != deduplicated total %d", len(fitted.ChangedFiles), fitted.OmittedChangedFiles, totalUnique)
	}
	if out.SourceContext == nil || !out.SourceContext.Truncated {
		t.Fatalf("overflow did not mark SourceContext truncated: %+v", out.SourceContext)
	}

	// Verify serialized JSON fits within the 12 KiB budget.
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal fitted overflow outcome", err)
	if len(encoded) > CommandOutputBudget(tc.Host.ModelContextWindow) {
		t.Fatalf("serialized outcome %d bytes exceeds budget %d", len(encoded), CommandOutputBudget(tc.Host.ModelContextWindow))
	}

	// Verify owning session can read $output/prog-overflow.effects as unambiguous
	// JSONL in pages without gaps or duplicates, including >4096 spilled entries
	// and filenames containing literal newlines.
	ownReads := projectpaths.NewReadSession(nil, tc)
	defer ownReads.Close()
	resolved, err := ownReads.Resolve(t.Context(), "@output/prog-overflow.effects")
	testutil.FailErr(t, "resolve own effects file", err)
	file, err := ownReads.Open(t.Context(), resolved)
	testutil.FailErr(t, "open own effects file", err)
	var allDecoded []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var entry string
		testutil.FailErr(t, "decode jsonl effects line", json.Unmarshal(scanner.Bytes(), &entry))
		allDecoded = append(allDecoded, entry)
	}
	testutil.FailErr(t, "scan effects file", scanner.Err())
	testutil.FailErr(t, "close effects file", file.Close())

	// Simulate paged reads (page size 250) without gaps or duplicates.
	var paged []string
	const pageSize = 250
	for start := 0; start < len(allDecoded); start += pageSize {
		end := min(start+pageSize, len(allDecoded))
		paged = append(paged, allDecoded[start:end]...)
	}
	if !slices.Equal(paged, wantAll) {
		t.Fatalf("paged effects mismatch: got %d entries, want %d (entry[1]=%q, last=%q)", len(paged), len(wantAll), paged[1], paged[len(paged)-1])
	}

	// Verify another session cannot read owning session's effects file.
	otherTC := tc
	otherTC.Identity.SessionID = "session-other"
	otherTC.Host.SessionScratchDir = other.Scratch
	otherTC.Host.SessionOutputDir = other.Output
	otherReads := projectpaths.NewReadSession(nil, otherTC)
	defer otherReads.Close()
	if _, err := otherReads.Resolve(t.Context(), filepath.Join(own.Output, "prog-overflow.effects")); err == nil {
		t.Fatal("other session was able to resolve owning session's effects file")
	}

	// Verify SourceContext.Truncated prevents bare-name binding even for files on the first page,
	// and unseen pages do NOT establish fitted context.
	proj := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-app", Label: "app", Path: appDir, IsPrimary: true}},
	}
	unseenBase := filepath.Base(wantAll[totalUnique-1])
	firstBase := filepath.Base(wantAll[0])
	reply := fmt.Sprintf("Updated `%s` and `%s`.", firstBase, unseenBase)
	refs := navigationref.BuildProjectPathReferences(proj, reply, out.SourceContext, "root-app")
	if len(refs) != 0 {
		t.Fatalf("truncated context or unseen page bound bare names: %+v", refs)
	}
}

func TestCommandEffectsEndToEndSessionFolderAmbiguityTrimmedFailureAndUncertain(t *testing.T) {
	appDir := resolvedTempDir(t)
	proj := &project.Project{
		ID:    "proj-e2e",
		Roots: []project.Root{{ID: "root-app", Label: "app", Path: appDir, IsPrimary: true}},
	}

	makeToolMsg := func(msgID, callID, progID string, status int, state string, outcome ProgramOutcome, sc *api.SourceContext) api.Message {
		raw, err := literaljson.Marshal(outcome)
		testutil.FailErr(t, "marshal outcome", err)
		st := status
		return api.Message{
			ID:            msgID,
			Role:          api.MessageRoleTool,
			Origin:        api.MessageOriginTool,
			Authority:     api.ContentAuthorityNone,
			TrustTier:     api.ContentTrustTierUntrusted,
			Content:       string(raw),
			SourceContext: sc,
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: callID,
				Content:    string(raw),
				Outcome:    api.ToolResultOutcomeCompleted,
				Invocation: &api.InvocationReceipt{ID: "inv-" + callID, Tool: "command", ToolCallID: callID, Invoked: true},
				CommandProgram: &api.CommandProgramReceipt{
					ID:              progID,
					ParentReceiptID: "inv-" + callID,
					State:           state,
					StatusCode:      &st,
				},
			},
		}
	}

	runReplyPipeline := func(msgs []api.Message, reply string) (*api.SourceContext, []api.NavigationReference) {
		projected := transcript.ProjectFor(transcript.AudiencePublisher, msgs)
		req, capture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{Messages: projected})
		req.CaptureSources()
		completionCtx := capture.ForCompletion(&modelcall.Completion{Content: reply})
		replyCtx := sourceref.Mentioned(completionCtx, reply)
		refs := navigationref.BuildProjectPathReferences(proj, reply, replyCtx, "root-app")
		return replyCtx, refs
	}

	// 1. Session-folder write + bare-name reply resolves through fitted request.
	out1 := &tools.ToolInvocationOut{}
	tc1 := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root-app", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "root-app"},
		Effects:  tools.InvocationEffects{Out: out1},
	}
	fileA := filepath.Join(appDir, "dir1", "config.yaml")
	tc1.RecordSourcePath(fileA, api.NavigationEntryKindFile)
	tc1.RecordChangedFile(fileA)
	run1 := &programRun{tc: tc1, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-1"}}}
	outcome1, err := applyChangedFiles(run1, ProgramOutcome{ProgramID: "prog-1", State: "completed", Status: 0, CompletedEffects: 1})
	testutil.FailErr(t, "applyChangedFiles 1", err)
	msg1 := makeToolMsg("msg-1", "call-1", "prog-1", 0, "completed", outcome1, out1.SourceContext)

	replyCtx, refs := runReplyPipeline([]api.Message{msg1}, "Updated `config.yaml`.")
	if len(replyCtx.Locations) != 1 || replyCtx.Locations[0].Path != "dir1/config.yaml" {
		t.Fatalf("replyCtx = %+v, want dir1/config.yaml", replyCtx)
	}
	if len(refs) != 1 || refs[0].Status != api.NavigationResolved || refs[0].Path != "dir1/config.yaml" {
		t.Fatalf("refs = %+v, want 1 resolved ref to dir1/config.yaml", refs)
	}

	// 2. Two commands writing same basename in different folders -> bare name ambiguous; distinguishing path resolves.
	out2 := &tools.ToolInvocationOut{}
	tc2 := tc1
	tc2.Effects = tools.InvocationEffects{Out: out2}
	fileB := filepath.Join(appDir, "dir2", "config.yaml")
	tc2.RecordSourcePath(fileB, api.NavigationEntryKindFile)
	tc2.RecordChangedFile(fileB)
	run2 := &programRun{tc: tc2, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-2"}}}
	outcome2, err := applyChangedFiles(run2, ProgramOutcome{ProgramID: "prog-2", State: "completed", Status: 0, CompletedEffects: 1})
	testutil.FailErr(t, "applyChangedFiles 2", err)
	msg2 := makeToolMsg("msg-2", "call-2", "prog-2", 0, "completed", outcome2, out2.SourceContext)

	_, ambigRefs := runReplyPipeline([]api.Message{msg1, msg2}, "Updated `config.yaml` and `dir2/config.yaml`.")
	if len(ambigRefs) != 2 {
		t.Fatalf("expected 2 refs (1 ambiguous, 1 resolved), got %+v", ambigRefs)
	}
	if ambigRefs[0].Status != api.NavigationAmbiguous || len(ambigRefs[0].Candidates) != 2 {
		t.Fatalf("bare name ref = %+v, want ambiguous with 2 candidates", ambigRefs[0])
	}
	if ambigRefs[1].Status != api.NavigationResolved || ambigRefs[1].Path != "dir2/config.yaml" {
		t.Fatalf("distinguishing path ref = %+v, want resolved dir2/config.yaml", ambigRefs[1])
	}

	// 3. Trimmed control: tool result trimmed out of fitted request -> reply keeps no location.
	trimmedCtx, trimmedRefs := runReplyPipeline([]api.Message{
		{ID: "msg-user", Role: api.MessageRoleUser, Content: "Summarize what changed."},
	}, "Updated `config.yaml`.")
	if len(trimmedCtx.Locations) != 0 || len(trimmedRefs) != 0 {
		t.Fatalf("trimmed request retained locations=%+v refs=%+v", trimmedCtx, trimmedRefs)
	}

	// 4. Command failing after a completed write still lists the completed write.
	parentOut := &tools.ToolInvocationOut{}
	stageOut := &tools.ToolInvocationOut{}
	stageOut.RecordChangedFile(filepath.Join(appDir, "partial.txt"))
	parentOut.MergeChild(stageOut, tools.MergeStageFailed)
	tcFail := tc1
	tcFail.Effects = tools.InvocationEffects{Out: parentOut}
	runFail := &programRun{tc: tcFail, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-fail"}}}
	outcomeFail, err := applyChangedFiles(runFail, ProgramOutcome{ProgramID: "prog-fail", State: "failed", Status: 1, CompletedEffects: 1})
	testutil.FailErr(t, "applyChangedFiles failed", err)
	if !slices.Equal(outcomeFail.ChangedFiles, []string{"partial.txt"}) {
		t.Fatalf("failed command after completed write ChangedFiles = %v, want [partial.txt]", outcomeFail.ChangedFiles)
	}

	// 5. Command with uncertain effect (not committed) does not list it as changed.
	uncertainOut := &tools.ToolInvocationOut{}
	tcUncertain := tc1
	tcUncertain.Effects = tools.InvocationEffects{Out: uncertainOut}
	runUncertain := &programRun{tc: tcUncertain, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-uncertain"}}}
	outcomeUncertain, err := applyChangedFiles(runUncertain, ProgramOutcome{ProgramID: "prog-uncertain", State: "failed", Status: 1, UncertainEffects: 1})
	testutil.FailErr(t, "applyChangedFiles uncertain", err)
	if len(outcomeUncertain.ChangedFiles) != 0 || outcomeUncertain.OmittedChangedFiles != 0 || outcomeUncertain.ChangedFilesTruncated {
		t.Fatalf("uncertain effect listed changed files: %+v", outcomeUncertain)
	}
}

func TestApplyChangedFilesNeverAdvertisesIncompleteOverflowPage(t *testing.T) {
	appDir := resolvedTempDir(t)
	outputDir := resolvedTempDir(t)

	t.Run("sticky_spool_error_omits_path", func(t *testing.T) {
		out := &tools.ToolInvocationOut{ChangedFilesIncomplete: true}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
			Host:     tools.InvocationHost{ModelContextWindow: 16384, SessionOutputDir: outputDir},
			Effects:  tools.InvocationEffects{Out: out},
		}
		for i := range 20 {
			p := filepath.Join(appDir, fmt.Sprintf("f-%02d.go", i))
			tc.RecordSourcePath(p, api.NavigationEntryKindFile)
			tc.RecordChangedFile(p)
		}
		out.ChangedFilesOmitted = 5

		run := &programRun{tc: tc, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-incomplete"}}}
		fitted, err := applyChangedFiles(run, ProgramOutcome{ProgramID: "prog-incomplete", State: "completed", Status: 0, CompletedEffects: 25})
		testutil.FailErr(t, "applyChangedFiles incomplete", err)

		if fitted.ChangedFilesPath != "" {
			t.Fatalf("advertised incomplete overflow page: %q", fitted.ChangedFilesPath)
		}
		if !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles != 5 || len(fitted.ChangedFiles) != 20 {
			t.Fatalf("incomplete outcome = %+v, want truncated with 20 retained and 5 omitted", fitted)
		}
		if out.SourceContext == nil || !out.SourceContext.Truncated {
			t.Fatalf("expected SourceContext.Truncated=true, got %+v", out.SourceContext)
		}
		if _, err := os.Stat(filepath.Join(outputDir, "prog-incomplete.effects")); !os.IsNotExist(err) {
			t.Fatalf("unexpected effects file created for incomplete spool: err=%v", err)
		}
	})

	t.Run("publish_failure_omits_path_and_preserves_effects", func(t *testing.T) {
		badOutputFile := filepath.Join(t.TempDir(), "not-a-dir")
		testutil.FailErr(t, "create blocking file", os.WriteFile(badOutputFile, []byte("x"), 0o600))

		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
			Host:     tools.InvocationHost{ModelContextWindow: 16384, SessionOutputDir: badOutputFile},
			Effects:  tools.InvocationEffects{Out: out},
		}
		for i := range 400 {
			p := filepath.Join(appDir, fmt.Sprintf("dir-%03d/long-component-filename-%03d.go", i, i))
			tc.RecordSourcePath(p, api.NavigationEntryKindFile)
			tc.RecordChangedFile(p)
		}
		run := &programRun{tc: tc, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-pub-fail"}}}
		fitted, err := applyChangedFiles(run, ProgramOutcome{ProgramID: "prog-pub-fail", State: "completed", Status: 0, CompletedEffects: 400})
		testutil.FailErr(t, "applyChangedFiles publish failure must preserve committed outcome", err)

		if fitted.ChangedFilesPath != "" {
			t.Fatalf("advertised failed overflow page: %q", fitted.ChangedFilesPath)
		}
		if !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles == 0 || len(fitted.ChangedFiles) == 0 {
			t.Fatalf("publish failure lost committed effects or truncation: %+v", fitted)
		}
		if out.SourceContext == nil || !out.SourceContext.Truncated {
			t.Fatalf("expected SourceContext.Truncated=true, got %+v", out.SourceContext)
		}
	})
}

func TestProductionSmallContextBudgetAlwaysPreservesOverflowPointer(t *testing.T) {
	appDir := resolvedTempDir(t)
	outputDir := resolvedTempDir(t)
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
		Host:     tools.InvocationHost{ModelContextWindow: 16384, SessionOutputDir: outputDir}, // 12 KiB smallest budget
		Effects:  tools.InvocationEffects{Out: out},
	}
	for i := range 200 {
		p := filepath.Join(appDir, fmt.Sprintf("pkg-%03d/file-%03d.go", i, i))
		tc.RecordChangedFile(p)
	}

	// Simulate production stream budget reservation from screenProgramOutputs:
	// CommandOutputBudget(16384) - minChangedFilesReceiptReserve = 10 KiB split across stdout/stderr.
	totalBudget := CommandOutputBudget(tc.Host.ModelContextWindow)
	stdoutBudget, stderrBudget := splitStreamBudgets(totalBudget-minChangedFilesReceiptReserve, 8<<10, 8<<10)
	base := ProgramOutcome{
		ProgramID:        "00000000-0000-0000-0000-000000000001",
		DetailRef:        "output:program-source:00000000-0000-0000-0000-000000000001",
		State:            "completed",
		Status:           0,
		Stdout:           strings.Repeat("a", stdoutBudget),
		Stderr:           strings.Repeat("b", stderrBudget),
		ExecutedChildren: 1,
		CompletedEffects: 200,
	}
	run := &programRun{tc: tc, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: base.ProgramID}}}
	fitted, err := applyChangedFiles(run, base)
	testutil.FailErr(t, "applyChangedFiles under full small-context stdout+stderr", err)

	wantPath := "$output/" + base.ProgramID + ".effects"
	if fitted.ChangedFilesPath != wantPath || !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles == 0 {
		t.Fatalf("small-context full-stream outcome lost overflow pointer: %+v", fitted)
	}
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal small-context outcome", err)
	if len(encoded) > totalBudget {
		t.Fatalf("serialized outcome %d bytes exceeds small context budget %d", len(encoded), totalBudget)
	}
}

func TestHeavilyEscapedStreamsReWindowToPreserveOverflowPointerOn12KiBBudget(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	folders := scratch.New(cfg)
	own, err := folders.Ensure("sess-escaped")
	testutil.FailErr(t, "ensure session folders", err)

	appDir := resolvedTempDir(t)
	database := testdbfixture.Open(t, "escaped-budget.db")
	testdbseed.InsertWorkflowRun(t, database, "run-escaped", "sess-escaped", testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(database)
	blobs := blobstore.Store{Root: t.TempDir()}
	rt := &ProgramRuntime{
		Recorder:  recorder,
		Blobs:     blobs,
		Projector: captureprojection.New(&secretmatch.Matcher{}, nil),
	}
	ctx := t.Context()

	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, SessionID: "sess-escaped"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
		Host:     tools.InvocationHost{ModelContextWindow: 16384, SessionScratchDir: own.Scratch, SessionOutputDir: own.Output},
		Effects:  tools.InvocationEffects{Out: out},
	}
	for i := range 200 {
		tc.RecordChangedFile(filepath.Join(appDir, fmt.Sprintf("pkg-%03d/file-%03d.go", i, i)))
	}

	// 10 KiB of heavily escaped JSON characters (`"`, `\`, `\n`) encodes to ~20 KiB
	// in JSON, far exceeding the 12 KiB budget if only raw stream bytes are bounded.
	line := strings.Repeat(`\"`, 31) + "\n" // 63 bytes -> 126 JSON bytes per line
	rawStdout := strings.Repeat(line, 165)   // ~10.4 KiB raw -> ~20.8 KiB JSON-encoded
	stdoutStream := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
	defer func() { _ = stdoutStream.Close() }()
	_, err = stdoutStream.Write([]byte(rawStdout))
	testutil.FailErr(t, "write escaped stdout", err)
	stderrStream := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
	defer func() { _ = stderrStream.Close() }()

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "NewProgramMemory", err)
	programID := "00000000-0000-0000-0000-000000000002"
	contract, _ := toolcontract.Lookup("command")
	parentReceipt, err := recorder.Begin(ctx, invocation.Start{
		ProjectID:  testdbseed.DefaultProjectID,
		SessionID:  "sess-escaped",
		ToolCallID: "call-escaped",
		ToolName:   "command",
		Args:       map[string]any{"command": "echo escaped"},
		Contract:   contract,
	})
	testutil.FailErr(t, "recorder.Begin", err)
	sourceDigest := strings.Repeat("a", 64)
	testutil.FailErr(t, "recorder.BeginProgram", recorder.BeginProgram(ctx, toolcontract.ProgramStart{
		Version: toolcontract.ProgramVersion{
			ProgramID:       programID,
			ParentReceiptID: parentReceipt.ID,
			RootExecutionID: "00000000-0000-0000-0000-000000000003",
			LanguageVersion: toolcontract.LanguageVersion,
			CatalogDigest:   toolcontract.LanguageCatalogDigest(),
			SourceUnitID:    "submitted",
			SourceDigest:    sourceDigest,
			SourceReference: "output:program-source:" + programID,
		},
		PlanReference:   "output:validated-plan",
		SourceExact:     true,
		SyntaxValidated: true,
		Sources: []toolcontract.ProgramSource{{
			UnitID: "submitted",
			Pin: toolcontract.SourcePin{
				SourceID:       "submitted-program",
				Revision:       sourceDigest,
				Representation: toolcontract.UTF8SourceBytes,
				SHA256:         sourceDigest,
				EndByte:        12,
			},
			DetailReference: "output:program-source:" + programID,
		}},
		Nodes: []toolcontract.ProgramNode{{
			ID:           "node-1",
			SourceUnitID: "submitted",
			Span:         toolcontract.SourceSpan{StartByte: 0, EndByte: 12, Line: 1, Column: 1},
		}},
	}))
	outputs, err := invocation.NewProgramOutputRetention(ctx, recorder, blobs, "sess-escaped", rt.sessionResources("sess-escaped"))
	testutil.FailErr(t, "NewProgramOutputRetention", err)
	testutil.FailErr(t, "outputs.Restore", outputs.Restore(ctx))
	defer func() { _ = outputs.Close(ctx) }()

	run := &programRun{
		tc:     tc,
		root:   toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: programID}},
		memory: memory,
	}
	scope := captureprojection.Scope{SessionID: "sess-escaped"}
	staged, err := rt.screenProgramOutputs(ctx, run, stdoutStream, stderrStream, scope)
	testutil.FailErr(t, "screenProgramOutputs", err)
	defer staged.close()
	for i := range staged {
		testutil.FailErr(t, "attachProgramStream", rt.attachProgramStream(ctx, run, outputs, &staged[i]))
	}

	outcome := ProgramOutcome{
		ProgramID:        programID,
		DetailRef:        "output:program-source:" + programID,
		State:            "completed",
		Status:           0,
		ExecutedChildren: 1,
		CompletedEffects: 200,
	}
	populateOutcomeStreams(&outcome, staged)
	initialEncoded, err := literaljson.Marshal(outcome)
	testutil.FailErr(t, "marshal initial escaped-stream outcome", err)
	totalBudget := CommandOutputBudget(tc.Host.ModelContextWindow)
	if len(initialEncoded) <= totalBudget {
		t.Fatalf("expected initial escaped-stream outcome (%d bytes) to exceed budget (%d bytes)", len(initialEncoded), totalBudget)
	}
	testutil.FailErr(t, "fitStagedStreamsToReceiptBudget", rt.fitStagedStreamsToReceiptBudget(ctx, run, staged, &outcome))
	for _, stream := range staged {
		testutil.FailErr(t, "AttachDeliveryWindow once after fitting", outputs.AttachDeliveryWindow(ctx, programID, stream.window))
	}
	fitted, err := applyChangedFiles(run, outcome)
	testutil.FailErr(t, "applyChangedFiles", err)

	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal fitted escaped-stream outcome", err)
	if len(encoded) > totalBudget {
		t.Fatalf("serialized escaped-stream outcome %d bytes exceeds budget %d", len(encoded), totalBudget)
	}
	wantPath := "$output/" + programID + ".effects"
	if fitted.ChangedFilesPath != wantPath || !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles == 0 {
		t.Fatalf("escaped-stream outcome lost overflow pointer: path=%q truncated=%v omitted=%d", fitted.ChangedFilesPath, fitted.ChangedFilesTruncated, fitted.OmittedChangedFiles)
	}
	if len(fitted.Outputs) != 1 || !fitted.Outputs[0].Truncated || fitted.Outputs[0].TotalBytes != int64(len(rawStdout)) || fitted.Outputs[0].OmittedBytes <= 0 || fitted.Outputs[0].InlineBudgetBytes < 1 {
		t.Fatalf("re-windowed stdout metadata inaccurate: %+v", fitted.Outputs)
	}
	win := fitted.Outputs[0]
	if win.HeadEndByte+win.OmittedBytes != win.TailStartByte {
		t.Fatalf("inconsistent window ranges: head=%d omitted=%d tail=%d", win.HeadEndByte, win.OmittedBytes, win.TailStartByte)
	}

	// Verify the persisted delivery window descriptor in ProgramOutputRetention matches published Outputs.
	projected, err := recorder.ProjectProgram(ctx, "sess-escaped", programID, 4)
	testutil.FailErr(t, "ProjectProgram", err)
	if len(projected.Program.Outputs) != 1 || projected.Program.Outputs[0] != win {
		t.Fatalf("persisted delivery window = %+v, want %+v", projected.Program.Outputs, win)
	}

	// Verify $output/<programID>.effects is reachable through projectpaths.ReadSession.
	reads := projectpaths.NewReadSession(nil, tc)
	defer reads.Close()
	resolved, err := reads.Resolve(ctx, "@output/"+programID+".effects")
	testutil.FailErr(t, "resolve published effects file", err)
	f, err := reads.Open(ctx, resolved)
	testutil.FailErr(t, "open published effects file", err)
	_ = f.Close()
}

func TestExternalMergeSortDedupLargeSkewedMultiChunk(t *testing.T) {
	const (
		totalInputs = 20000
		chunkCap    = 128 // ~157 initial runs
		fanIn       = 4   // forces 3+ merge levels (157 -> 40 -> 10 -> 3)
	)
	inputs := make([]string, 0, totalInputs)
	want := make([]string, 0, 7000)
	seen := make(map[string]struct{}, 7000)
	prefixSeen := map[string]struct{}{
		"prefix/already-in-memory.go": {},
	}

	for i := range totalInputs {
		var p string
		switch {
		case i%17 == 0:
			p = "prefix/already-in-memory.go"
		case i%3 == 0:
			// Heavy skew: 50 hot paths repeated hundreds of times.
			p = fmt.Sprintf("hot/skew-%02d.go", i%50)
		default:
			p = fmt.Sprintf("pkg/mod-%04d/file-%04d.go", i%6000, i%6000)
		}
		inputs = append(inputs, "/abs/"+p)
		if _, inPrefix := prefixSeen[p]; inPrefix {
			continue
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			want = append(want, p)
		}
	}

	liveSpools := 0
	maxLiveSpools := 0
	openPacked := func() (*packedRuns, error) {
		spool, err := scratch.NewByteSpool()
		if err != nil {
			return nil, err
		}
		liveSpools++
		if liveSpools > maxLiveSpools {
			maxLiveSpools = liveSpools
		}
		return &packedRuns{
			spool:   spool,
			onClose: func() { liveSpools-- },
		}, nil
	}

	displayCalls := 0
	var got []string
	uniqueCount, err := dedupSpilledChangedFiles(
		func(fn func(string) error) error {
			for _, in := range inputs {
				if err := fn(in); err != nil {
					return err
				}
			}
			return nil
		},
		func(abs string) string {
			displayCalls++
			return strings.TrimPrefix(abs, "/abs/")
		},
		prefixSeen,
		chunkCap,
		fanIn,
		openPacked,
		func(display string) error {
			got = append(got, display)
			return nil
		},
	)
	testutil.FailErr(t, "dedupSpilledChangedFiles", err)

	if displayCalls != len(inputs) {
		t.Fatalf("displayFn called %d times, want exact single canonicalization pass (%d)", displayCalls, len(inputs))
	}
	if uniqueCount != len(want) || !slices.Equal(got, want) {
		t.Fatalf("dedup mismatch: uniqueCount=%d got=%d want=%d", uniqueCount, len(got), len(want))
	}
	if maxLiveSpools > 2 {
		t.Fatalf("max live packed spools = %d, want <= 2", maxLiveSpools)
	}
	if liveSpools != 0 {
		t.Fatalf("leaked %d open packed spools after return", liveSpools)
	}
}
