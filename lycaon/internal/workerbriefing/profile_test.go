package workerbriefing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type workers map[string]*wire.WorkerTask

func (w workers) LookupByResult(_ context.Context, handle string) (*wire.WorkerTask, bool) {
	task, ok := w[handle]
	return task, ok
}

// finals answers final-output reads keyed by session and job.
type finals map[[2]string]briefing.WorkerFinalRead

func (f finals) ReadWorkerFinal(_ context.Context, sessionID, workerJobID string) (briefing.WorkerFinalRead, error) {
	return f[[2]string{sessionID, workerJobID}], nil
}

const (
	resultHandle1 = "01900000-0000-7000-8000-000000000001"
	resultHandle2 = "01900000-0000-7000-8000-000000000002"
	runningHandle = "01900000-0000-7000-8000-000000000003"
	otherHandle   = "01900000-0000-7000-8000-000000000004"
	missingHandle = "01900000-0000-7000-8000-000000000005"
)

var finished = time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)

func job() *wire.WorkerTask {
	return &wire.WorkerTask{
		ID: "job", WorkerName: "fixer", Round: 2, ResultHandle: resultHandle1,
		ResultDisposition: wire.WorkerResultOpen,
		ProjectID:         "p", Status: "complete", Brief: "SUPPLIED_BRIEF", CompletedAt: &finished,
		Result: &wire.WorkerResult{Summary: "SUPPLIED_CLAIM",
			ChangeReport: &wire.WorkerChangeReport{ChangedPaths: []string{"auth/token.go"}, DiffStat: []wire.WorkerDiffStat{{Path: "auth/token.go", Insertions: 4}}}},
	}
}

func target(handle string) briefing.Target {
	raw, _ := json.Marshal(wire.WorkerResultBriefingTarget{ResultHandle: handle})
	return briefing.Target{ProjectID: "p", Ref: raw}
}

func TestWorkerSummaryIsOneCallKeepingClaimsApartFromReceipts(t *testing.T) {
	second := job()
	second.Round = 3
	second.ResultHandle = resultHandle2
	store := workers{resultHandle1: job(), resultHandle2: second}
	request, err := New(store, finals{}).Resolve(t.Context(), target(resultHandle1))
	testutil.FailErr(t, "resolve", err)
	if request.TargetKey != resultHandle1 || request.ScopeFingerprint != resultHandle1 {
		t.Fatalf("target key = %q fingerprint = %q, want %q", request.TargetKey, request.ScopeFingerprint, resultHandle1)
	}
	later, err := New(store, finals{}).Resolve(t.Context(), target(resultHandle2))
	testutil.FailErr(t, "resolve later round", err)
	if later.TargetKey == request.TargetKey {
		t.Fatalf("distinct result handles shared target key %q", later.TargetKey)
	}
	if len(request.Sections) != 1 || request.Sections[0].Mode != briefing.Generated || len(request.Sections[0].Manifest.Contract.Labels) != 3 {
		t.Fatalf("sections %+v", request.Sections)
	}
	items := displayedSummary(t, request.Sections[0], store[resultHandle1].ParentSessionID)
	report, receipts := items["worker_report"], items["worker_receipts"]
	if report.Role != string(briefing.RoleContext) || report.TextForm != wire.BriefingTextFormProse || report.Text != store[resultHandle1].Result.Summary {
		t.Fatalf("worker claim: %+v", report)
	}
	if receipts.Role != string(briefing.RoleVerification) || receipts.TextForm != wire.BriefingTextFormReceipts ||
		!strings.Contains(receipts.Text, "auth/token.go") || strings.Contains(receipts.Text, report.Text) {
		t.Fatalf("host receipts: %+v", receipts)
	}
	if items["assignment"].Text != store[resultHandle1].Brief || report.Ref != "worker_result:"+resultHandle1 || receipts.Ref != report.Ref {
		t.Fatalf("round evidence: %+v", items)
	}
}

func displayedSummary(t *testing.T, section briefing.SectionPlan, audience string) map[string]wire.BriefingRecordItem {
	t.Helper()
	_, err := section.Manifest.Hash()
	testutil.FailErr(t, "hash worker evidence", err)
	raw, err := section.Manifest.Display()
	testutil.FailErr(t, "render worker evidence", err)
	var record struct {
		Items []struct {
			wire.BriefingRecordItem
			Audience string `json:"audience"`
		} `json:"items"`
	}
	testutil.FailErr(t, "read worker evidence", json.Unmarshal(raw, &record))
	items := make(map[string]wire.BriefingRecordItem)
	for _, item := range record.Items {
		if item.Audience != audience {
			t.Fatalf("item %q audience %q, want %q", item.Key, item.Audience, audience)
		}
		if _, exists := items[item.SourceKind]; exists {
			t.Fatalf("duplicate evidence for %q", item.SourceKind)
		}
		items[item.SourceKind] = item.BriefingRecordItem
	}
	if len(items) == 0 || len(items) != len(section.Manifest.Items) {
		t.Fatalf("projected %d of %d items", len(items), len(section.Manifest.Items))
	}
	return items
}

func TestWorkerSummaryRefusals(t *testing.T) {
	running := job()
	running.CompletedAt = nil
	other := job()
	other.ProjectID = "elsewhere"
	profile := New(workers{resultHandle1: job(), runningHandle: running, otherHandle: other}, finals{})
	cases := map[string]struct {
		target briefing.Target
		want   error
	}{
		"unfinished":      {target(runningHandle), briefing.ErrTargetUnavailable},
		"another project": {target(otherHandle), briefing.ErrTargetUnavailable},
		"unknown result":  {target(missingHandle), briefing.ErrTargetUnavailable},
		"empty":           {target(""), briefing.ErrInvalidTarget},
		"malformed":       {target("not-a-uuid"), briefing.ErrInvalidTarget},
	}
	for name, c := range cases {
		if _, err := profile.Resolve(t.Context(), c.target); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// Only a round that failed or was canceled reads its last reasoning, from its
// own session and job.
func TestStoppedRoundsCarryTheirLastReasoning(t *testing.T) {
	thinking := briefing.ReasoningRead{Present: true, TextChars: 26, Tail: "SUPPLIED_REASONING_IN_HAND"}
	reads := finals{
		{"child", "job"}:   {Found: true, OutputID: "final", Reasoning: thinking},
		{"parent", "job"}:  {Found: true, OutputID: "parent-row", Reasoning: briefing.ReasoningRead{Present: true, TextChars: 5, Tail: "WRONG"}},
		{"child", "other"}: {Found: true, OutputID: "other-row", Reasoning: briefing.ReasoningRead{Present: true, TextChars: 5, Tail: "WRONG"}},
	}
	var withReasoning, withoutReasoning bool
	for _, status := range wire.WorkerStatusTerminalValues() {
		task := job()
		task.Status, task.ChildSessionID, task.ParentSessionID = status, "child", "parent"
		request, err := New(workers{resultHandle1: task}, reads).Resolve(t.Context(), target(resultHandle1))
		testutil.FailErr(t, "resolve "+string(status), err)
		section := request.Sections[0]
		reasoning, present := displayedSummary(t, section, task.ParentSessionID)[briefing.SourceReasoning]
		stopped := status == wire.WorkerStatusFailed || status == wire.WorkerStatusCanceled
		if present != stopped {
			t.Fatalf("%s: reasoning item %+v", status, reasoning)
		}
		if !stopped {
			withoutReasoning = true
			if len(section.Quality) != 0 {
				t.Fatalf("%s: unexpected reasoning quality %v", status, section.Quality)
			}
			continue
		}
		withReasoning = true
		if reasoning.Text != thinking.Tail || reasoning.Ref != "message:final" || reasoning.TextForm != wire.BriefingTextFormProse {
			t.Fatalf("%s: item %+v", status, reasoning)
		}
		if len(section.Quality) != 1 || section.Quality[0] != briefing.QualityReasoningIncluded {
			t.Fatalf("%s: reasoning quality %v", status, section.Quality)
		}
		restricted := section.Manifest
		restricted.Template.AdmitsReasoning = false
		if _, err := restricted.Hash(); err == nil {
			t.Fatalf("%s: a template without reasoning admission hashed a reasoning item", status)
		}
	}
	if !withReasoning || !withoutReasoning {
		t.Fatal("terminal statuses must exercise both admission paths")
	}

	failed := job()
	failed.Status, failed.ChildSessionID, failed.ParentSessionID = wire.WorkerStatusFailed, "silent", "parent"
	request, err := New(workers{resultHandle1: failed}, reads).Resolve(t.Context(), target(resultHandle1))
	testutil.FailErr(t, "resolve a round without output", err)
	section := request.Sections[0]
	item := displayedSummary(t, section, failed.ParentSessionID)[briefing.SourceReasoning]
	if item.Inclusion != string(briefing.Unavailable) || item.Text != "" || len(section.Quality) != 0 {
		t.Fatalf("a round with no output: %+v quality %v", item, section.Quality)
	}
}
