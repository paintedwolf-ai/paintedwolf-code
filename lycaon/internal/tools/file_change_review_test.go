package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFileChangeTargetDistinguishesOperationAndMoveEndpoints(t *testing.T) {
	writeChange := FileChange{
		Path: "/repo/a.txt",
		Preview: api.ApprovalFileChange{
			Operation:   string(api.SourceChangeOpWrite),
			AfterSHA256: "sha-a",
		},
	}
	writeTarget := writeChange.Target("/repo/a.txt")
	if writeTarget.Change != hitl.FileContent || !writeTarget.Write {
		t.Fatalf("write target = %+v, want FileContent write", writeTarget)
	}

	stageChange := FileChange{
		Path: "/repo/a.txt",
		Preview: api.ApprovalFileChange{
			Target:      FileChangeTargetIndex,
			Operation:   string(api.SourceChangeOpWrite),
			AfterSHA256: "sha-a",
		},
	}
	stageTarget := stageChange.Target("/repo/a.txt")
	if stageTarget.Change != hitl.FileStaging {
		t.Fatalf("stage target = %+v, want FileStaging", stageTarget)
	}

	moveChange := FileChange{
		FromPath:     "/repo/old.txt",
		Path:         "/repo/new.txt",
		RecoveryLoss: true,
		Preview: api.ApprovalFileChange{
			Operation:   "rename",
			PreviewNote: "overwrite",
		},
	}
	moveTarget := moveChange.Target("/repo/new.txt")
	if !moveTarget.RecoveryLoss || !strings.Contains(moveTarget.Result, "/repo/old.txt:/repo/new.txt") {
		t.Fatalf("move target = %+v, want RecoveryLoss and endpoints in Result", moveTarget)
	}
}

func TestReviewFileChangesEnforcesReviewerAndUnavailablePolicies(t *testing.T) {
	t.Run("delegates_to_reviewer", func(t *testing.T) {
		var seen []FileChange
		tc := ToolContext{}
		tc.Files.FileChangeReview = func(_ context.Context, changes []FileChange) error {
			seen = append(seen, changes...)
			return nil
		}
		change := FileChange{Path: "/repo/a.txt", Preview: api.ApprovalFileChange{Operation: string(api.SourceChangeOpWrite)}}
		if err := tc.ReviewFileChanges(t.Context(), change); err != nil {
			t.Fatalf("ReviewFileChanges() = %v, want nil", err)
		}
		if len(seen) != 1 || seen[0].Path != change.Path {
			t.Fatalf("reviewer saw %+v, want %+v", seen, change)
		}
	})

	t.Run("refuses_recovery_loss_without_reviewer", func(t *testing.T) {
		tc := ToolContext{}
		err := tc.ReviewFileChanges(t.Context(), FileChange{Path: "/repo/big", RecoveryLoss: true})
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.SourceRecoveryApprovalUnavailable {
			t.Fatalf("err = %v, want %s", err, policycode.SourceRecoveryApprovalUnavailable)
		}
	})

	t.Run("refuses_policy_path_without_reviewer", func(t *testing.T) {
		root := t.TempDir()
		policyPath := filepath.Join(root, "AGENTS.md")
		tc := ToolContext{}
		tc.Source.WorkerBranchRoot = root
		err := tc.ReviewFileChanges(t.Context(), FileChange{Path: policyPath})
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.FileChangeApprovalUnavailable {
			t.Fatalf("err = %v, want %s", err, policycode.FileChangeApprovalUnavailable)
		}
	})

	t.Run("allows_index_staging_and_ordinary_write_without_reviewer", func(t *testing.T) {
		root := t.TempDir()
		tc := ToolContext{}
		tc.Source.WorkerBranchRoot = root
		err := tc.ReviewFileChanges(t.Context(),
			FileChange{Path: filepath.Join(root, "AGENTS.md"), Preview: api.ApprovalFileChange{Target: FileChangeTargetIndex}},
			FileChange{Path: filepath.Join(root, "plain.txt")},
		)
		if err != nil {
			t.Fatalf("ReviewFileChanges() = %v, want nil", err)
		}
	})
}

func TestContentApprovalCoversOnlyExactBytesOnce(t *testing.T) {
	tc := ToolContext{
		Files: InvocationFiles{contentReviews: &contentReviews{}},
	}
	tc.RecordContentApproval("/project/AGENTS.md", "old", "proposed", "approved")
	change := FileChange{Path: "/project/AGENTS.md", Preview: api.ApprovalFileChange{Operation: "write", Before: "old", After: "different"}}
	if tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("review authorized different bytes")
	}
	change.Preview.After = "proposed"
	if tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("review authorized the proposal rather than the approved bytes")
	}
	change.Preview.After = "approved"
	change.Path = "/project/nested/AGENTS.md"
	if tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("review authorized another path")
	}
	change.Path = "/project/AGENTS.md"
	if tc.ConsumeContentApproval([]FileChange{{Path: change.Path, FromPath: "/project/src.md", Preview: change.Preview}}) {
		t.Fatal("review authorized a move preview as a plain content approval")
	}
	if !tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("exact review was not accepted")
	}
	if tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("review was reusable")
	}
}

// A retry of the same proposal inside one invocation reuses the person's
// decision and re-arms the gate for the approved bytes.
func TestContentDecisionCoversARetriedProposal(t *testing.T) {
	tc := ToolContext{
		Files: InvocationFiles{contentReviews: &contentReviews{}},
	}
	if _, ok := tc.ContentDecision("/project/AGENTS.md", "old", "proposed"); ok {
		t.Fatal("no decision exists yet")
	}
	tc.RecordContentApproval("/project/AGENTS.md", "old", "proposed", "approved")
	change := FileChange{Path: "/project/AGENTS.md", Preview: api.ApprovalFileChange{Operation: "write", Before: "old", After: "approved"}}
	if !tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("first landing was not covered")
	}
	final, ok := tc.ContentDecision("/project/AGENTS.md", "old", "proposed")
	if !ok || final != "approved" {
		t.Fatalf("retried decision = %q, %v", final, ok)
	}
	if !tc.ConsumeContentApproval([]FileChange{change}) {
		t.Fatal("retried landing was not covered again")
	}
	if _, ok := tc.ContentDecision("/project/AGENTS.md", "old", "other"); ok {
		t.Fatal("a different proposal must review again")
	}
}

func TestProgramReadsSerializesAsksAndAdoptsNewPlaces(t *testing.T) {
	reads := newProgramReads()
	done, err := reads.Ask(t.Context())
	if err != nil {
		t.Fatalf("first Ask() = %v, want nil", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reads.Ask(canceled); err == nil {
		t.Fatal("Ask() with canceled context succeeded while held, want error")
	}
	done()

	placeA := hitl.ProgramRead{Place: pathgrant.Path{Path: "/outside/a"}}
	placeB := hitl.ProgramRead{Place: pathgrant.Path{Path: "/outside/b"}}
	reads.Open([]hitl.ProgramRead{placeA})

	tc := ToolContext{}
	tc.Files.ProgramReads = reads
	if !tc.Files.AdoptProgramReads("", toolcontract.ReadUse{}) {
		t.Fatal("first AdoptProgramReads() = false, want true")
	}
	if tc.Files.AdoptProgramReads("", toolcontract.ReadUse{}) {
		t.Fatal("repeated AdoptProgramReads() = true with no new places, want false")
	}

	reads.Open([]hitl.ProgramRead{placeA, placeB})
	if !tc.Files.AdoptProgramReads("", toolcontract.ReadUse{}) {
		t.Fatal("AdoptProgramReads() = false after new place opened, want true")
	}
	if len(tc.Files.ApprovedFileAccess) != 2 {
		t.Fatalf("ApprovedFileAccess = %+v, want 2 unique places", tc.Files.ApprovedFileAccess)
	}
}

func TestContentChangePreservesOmittedBeforeMetadata(t *testing.T) {
	tc := ToolContext{}
	largeSize := int64(sourceblob.MaxRevisionContentBytes) + 4096
	const shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	changeA := ContentChange(tc, "/project/big.bin", FileBefore{
		Exists: true,
		Bytes:  nil,
		Size:   largeSize,
		SHA256: shaA,
	}, []byte("replacement\n"))
	if changeA.Preview.Operation != string(api.SourceChangeOpWrite) {
		t.Fatalf("operation = %q, want write", changeA.Preview.Operation)
	}
	if changeA.Preview.BeforeBytes != largeSize {
		t.Fatalf("BeforeBytes = %d, want %d", changeA.Preview.BeforeBytes, largeSize)
	}
	if changeA.Preview.BeforeSHA256 != shaA {
		t.Fatalf("BeforeSHA256 = %q, want %q", changeA.Preview.BeforeSHA256, shaA)
	}
	if changeA.Preview.Before != "" {
		t.Fatalf("Before = %q, want empty", changeA.Preview.Before)
	}
	if !strings.Contains(changeA.Preview.PreviewNote, "too large") {
		t.Fatalf("PreviewNote = %q, want too-large note", changeA.Preview.PreviewNote)
	}

	omitted := ContentChange(tc, "/project/mid.txt", FileBefore{
		Exists: true,
		Bytes:  nil,
		Size:   128,
		SHA256: shaB,
	}, []byte("replacement\n"))
	if omitted.Preview.BeforeBytes != 128 || omitted.Preview.BeforeSHA256 != shaB {
		t.Fatalf("omitted metadata = (%d, %q), want (128, %q)", omitted.Preview.BeforeBytes, omitted.Preview.BeforeSHA256, shaB)
	}
	if omitted.Preview.PreviewNote != PreviewOmitted {
		t.Fatalf("omitted PreviewNote = %q, want %q", omitted.Preview.PreviewNote, PreviewOmitted)
	}
}
