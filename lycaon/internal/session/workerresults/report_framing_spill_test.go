package workerresults_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

type memoryCardStore struct {
	messages []api.Message
}

func (s *memoryCardStore) GetMessages(_ context.Context, _ string) ([]api.Message, error) {
	return append([]api.Message(nil), s.messages...), nil
}

func (s *memoryCardStore) Append(_ context.Context, _ string, msgs ...api.Message) error {
	s.messages = append(s.messages, msgs...)
	return nil
}

func TestOversizedWorkerReportSpillsAndReadsBackThroughProjectPaths(t *testing.T) {
	ctx := t.Context()
	hostDataDir := t.TempDir()
	projectDir := t.TempDir()

	var findings []workercompletion.WorkerFinding
	for i := range 25 {
		marker := fmt.Sprintf("MIDDLE_MARKER_%02d", i)
		if i == 0 {
			marker = "START_MARKER"
		} else if i == 24 {
			marker = "END_MARKER"
		}
		findings = append(findings, workercompletion.WorkerFinding{
			Note: marker + " " + strings.Repeat("detailed observation text ", 10),
			Cite: "[fetch#1]",
		})
	}
	env := workercompletion.WorkerCompletionEnvelope{
		Worker:    "web-1",
		AgentType: "web-researcher",
		State:     string(api.WorkerSummaryStatusComplete),
		Summary:   "Large research report",
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Large research report",
			Findings:  findings,
		},
	}
	rawEnvelope := workercompletion.FormatWorkerCompletionEnvelope(env)
	store := &memoryCardStore{}
	cards := workerresults.NewCards(store, store, nil, nil)
	ws := &api.WorkerSummaryMeta{
		WorkerID:       "job-1",
		ChildSessionID: "child-1",
		AgentType:      "web-researcher",
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       rawEnvelope,
	}

	const maxChars = 600
	testutil.FailErr(t, "project oversized report", cards.ProjectOccurrence(
		ctx, "parent-1", "job-1", "", ws,
		workerresults.WithReportBudget(maxChars, hostDataDir),
	))

	var completion api.Message
	for _, m := range store.messages {
		if m.WorkerSummary != nil {
			completion = m
		}
	}
	if completion.TrustTier != api.ContentTrustTierUntrusted {
		t.Fatalf("trust tier = %q, want untrusted", completion.TrustTier)
	}
	if len(completion.ContentParts) != 2 {
		t.Fatalf("content parts = %d, want 2", len(completion.ContentParts))
	}
	hostPart, workerPart := completion.ContentParts[0], completion.ContentParts[1]
	if hostPart.Origin != api.MessageOriginHost || workerPart.Origin != api.MessageOriginPeerAgent || workerPart.TrustTier != api.ContentTrustTierUntrusted {
		t.Fatalf("unexpected provenance: host=%+v worker=%+v", hostPart, workerPart)
	}

	spillPaths := tooloutput.SpillPaths(hostPart.Content)
	if len(spillPaths) != 1 {
		t.Fatalf("expected 1 spill path in host notice, got %v:\n%s", spillPaths, hostPart.Content)
	}
	if !strings.Contains(hostPart.Content, "@output/"+spillPaths[0]) {
		t.Fatalf("host notice should advertise @output/%s:\n%s", spillPaths[0], hostPart.Content)
	}
	excerpt, ok := datamark.Unwrap(workerPart.Content)
	if !ok {
		t.Fatalf("worker part is not datamark-framed: %s", workerPart.Content)
	}
	if !strings.Contains(excerpt, "START_MARKER") || strings.Contains(excerpt, "END_MARKER") {
		t.Fatalf("excerpt should carry start and omit tail:\n%s", excerpt)
	}

	// Read the advertised @output/... path through the real path resolver and decompressor.
	tctx := tools.ToolContext{
		Host:   tools.InvocationHost{HostDataDir: hostDataDir},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}}, ActiveRootID: "r1"},
	}
	resolved, err := projectpaths.ResolveRead(ctx, nil, tctx, "@output/"+spillPaths[0])
	testutil.FailErr(t, "resolve spilled report path", err)
	if !resolved.Compressed || !resolved.ToolOutput {
		t.Fatalf("expected compressed tool output, got %+v", resolved)
	}
	if filepath.Clean(resolved.Abs) != filepath.Clean(tooloutput.DiskPath(hostDataDir, spillPaths[0])) {
		t.Fatalf("resolved path = %q, want %q", resolved.Abs, tooloutput.DiskPath(hostDataDir, spillPaths[0]))
	}
	f, err := os.Open(resolved.Abs)
	testutil.FailErr(t, "open spilled report", err)
	defer func() { _ = f.Close() }()
	fullBytes, err := zstdcodec.ReadBounded(f, 1<<20)
	testutil.FailErr(t, "decompress spilled report", err)
	full := string(fullBytes)
	for _, want := range []string{"START_MARKER", "MIDDLE_MARKER", "END_MARKER"} {
		if !strings.Contains(full, want) {
			t.Fatalf("spilled report missing %q", want)
		}
	}
}

// A report over the limit that no file can hold stays whole, and the host's
// part says so.
func TestReportThatCannotBeKeptIsShownWholeWithANotice(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	blocked := filepath.Join(t.TempDir(), "a-file")
	testutil.FailErr(t, "block the folder", os.WriteFile(blocked, nil, 0o600))
	report := strings.Repeat("observation ", 100) + "END_MARKER"
	project := func(maxChars int) []api.MessageContentPart {
		store := &memoryCardStore{}
		ws := &api.WorkerSummaryMeta{WorkerID: "job-1", ChildSessionID: "child-1", AgentType: "web-researcher", Status: api.WorkerSummaryStatusComplete,
			Envelope: workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
				Worker: "web-1", AgentType: "web-researcher", State: string(api.WorkerSummaryStatusComplete), Summary: report,
			})}
		testutil.FailErr(t, "project report", workerresults.NewCards(store, store, nil, nil).ProjectOccurrence(
			t.Context(), "parent-1", "job-1", "", ws, workerresults.WithReportBudget(maxChars, blocked)))
		parts := store.messages[len(store.messages)-1].ContentParts
		if !strings.Contains(parts[len(parts)-1].Content, "END_MARKER") {
			t.Fatalf("the report is not whole: %+v", parts)
		}
		return parts
	}
	if within, over := project(10_000), project(600); len(over) != len(within)+1 || over[1].Origin != api.MessageOriginHost || strings.TrimSpace(over[1].Content) == "" {
		t.Fatalf("the host says nothing of a report that was not kept: %+v", over)
	}
}
