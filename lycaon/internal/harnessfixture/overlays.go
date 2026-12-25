// Package harnessfixture prepares deterministic work through application services.
package harnessfixture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

const fixtureAgentType = "implementer"

type PreparedOverlay struct {
	ResultStatus   string                  `json:"result_status"`
	Verification   *tools.SourceRunCapture `json:"verification,omitempty"`
	ChildSessionID string                  `json:"child_session_id"`
	JobID          string                  `json:"job_id"`
	Label          string                  `json:"label"`
	BaselineSHA256 string                  `json:"baseline_sha256"`
}

type Evidence struct {
	Overlays []PreparedOverlay `json:"overlays"`
}

// Prepare completes deterministic runner jobs without invoking a model. The local
// poller cannot claim these jobs; their ordinary overlay lifecycle remains intact.
type VerifyWorker func(context.Context, *api.Session, *api.WorkerTask, string) (*tools.SourceRunCapture, error)

func Prepare(ctx context.Context, queue worker.WorkerQueue, tasks worker.WorkerTasks, records *workerrecords.Store, branches *worker.BranchService, sessions sessionstore.SessionRepository, parent *api.Session, root project.Root, transcript sessionstore.TranscriptRepository, setup Setup, verify VerifyWorker) (Evidence, error) {
	if err := setup.Validate(); err != nil {
		return Evidence{}, err
	}
	messages, err := transcript.GetMessages(ctx, parent.ID)
	if err != nil {
		return Evidence{}, err
	}
	if hasConversation(messages) {
		return Evidence{}, fmt.Errorf("fixture requires a session before its first prompt")
	}
	jobs, err := tasks.List(ctx, parent.ProjectID)
	if err != nil {
		return Evidence{}, err
	}
	if len(jobs) != 0 {
		return Evidence{}, fmt.Errorf("fixture requires a fresh project without worker jobs")
	}
	evidence := Evidence{Overlays: []PreparedOverlay{}}
	for _, overlay := range setup.Overlays {
		prepared, err := prepareOverlay(ctx, queue, tasks, records, branches, sessions, parent, root, overlay, verify)
		if err != nil {
			return evidence, err
		}
		evidence.Overlays = append(evidence.Overlays, prepared)
	}
	for i := 1; i < len(evidence.Overlays); i++ {
		if evidence.Overlays[i].BaselineSHA256 != evidence.Overlays[0].BaselineSHA256 {
			return evidence, fmt.Errorf("prepared overlays do not share an identical baseline")
		}
	}
	return evidence, replaceFiles(root.Path, setup.IntegrationFiles)
}

func prepareOverlay(ctx context.Context, queue worker.WorkerQueue, tasks worker.WorkerTasks, records *workerrecords.Store, branches *worker.BranchService, sessions sessionstore.SessionRepository, parent *api.Session, root project.Root, overlay Overlay, verify VerifyWorker) (PreparedOverlay, error) {
	status, err := overlay.completionStatus()
	if err != nil {
		return PreparedOverlay{}, err
	}
	id := uuid.NewString()
	paths := sortedPaths(overlay.Files)
	if err := sendFixtureWorker(ctx, queue, records, parent, root, overlay, id, paths); err != nil {
		return PreparedOverlay{}, err
	}
	claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: parent.ProjectID, ClaimedBy: "local", ExecutionTarget: api.ExecutionTargetRunner})
	if err != nil {
		return PreparedOverlay{}, err
	}
	if claimed.ID != id {
		return PreparedOverlay{}, fmt.Errorf("fixture claimed an unexpected worker")
	}
	child, err := bindFixtureChild(ctx, queue, sessions, parent, overlay, id, paths)
	if err != nil {
		return PreparedOverlay{}, err
	}
	branch, err := branches.ClaimWorkerBranch(ctx, id)
	if err != nil {
		return PreparedOverlay{}, err
	}
	if err := replaceFiles(branch.WorkspaceRoot, overlay.Files); err != nil {
		return PreparedOverlay{}, err
	}
	var validation *tools.SourceRunCapture
	if overlay.Verify != "" {
		if verify == nil {
			return PreparedOverlay{}, fmt.Errorf("fixture worker verification is not configured")
		}
		validation, err = verify(ctx, child, branch, overlay.Verify)
		if err != nil {
			return PreparedOverlay{}, err
		}
		if validation == nil || validation.Verdict != overlay.VerificationVerdict {
			return PreparedOverlay{}, fmt.Errorf("prepared worker did not reach its declared validation outcome")
		}
	}
	// Fixture results arrive with the initial prompt. Acknowledge their delivery
	// before settlement so the live poller cannot wake an unprompted coordinator.
	if err := queue.MarkOutcomeDelivered(ctx, id); err != nil {
		return PreparedOverlay{}, err
	}
	branch.ClaimToken = claimed.ClaimToken
	completed, err := queue.Complete(ctx, branch, api.WorkerResult{
		Status: string(status), Summary: overlay.Label,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: status, FilesModified: paths,
			RemainingRisk: []string{"Changes have not been integrated."}},
	})
	if err != nil {
		return PreparedOverlay{}, err
	}
	if !completed {
		return PreparedOverlay{}, fmt.Errorf("fixture lost its worker claim")
	}
	settled, ok := tasks.Get(id)
	if !ok || settled.Status != api.WorkerStatusComplete || settled.MergeStatus != api.WorkerMergeStatusPending || settled.Result == nil || settled.Result.Status != string(status) || settled.Result.CompletionReport == nil || settled.Result.CompletionReport.LegStatus != status {
		return PreparedOverlay{}, fmt.Errorf("prepared worker did not retain its declared terminal result and pending overlay")
	}

	base, err := baseDigest(ctx, branch)
	if err != nil {
		return PreparedOverlay{}, err
	}
	return PreparedOverlay{JobID: id, ChildSessionID: child.ID, Label: overlay.Label, BaselineSHA256: base, Verification: validation, ResultStatus: string(status)}, nil
}

// baseDigest names the base a worker was prepared over: its workspace baseline or, for a branch its
// checkpoints capture, the pristine tree beside it.
func baseDigest(ctx context.Context, branch *api.WorkerTask) (string, error) {
	digest := sha256.New()
	if branch.WorkspaceBaselinePath == "" {
		root, err := os.OpenRoot(enginepaths.PristineTreeForBranchRoot(branch.WorkspaceRoot))
		if err != nil {
			return "", err
		}
		defer func() { _ = root.Close() }()
		tree := root.FS()
		err = fs.WalkDir(tree, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			body, err := fs.ReadFile(tree, path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(body)
			_, err = fmt.Fprintf(digest, "%q %d %x\n", path, len(body), sum)
			return err
		})
		return hex.EncodeToString(digest.Sum(nil)), err
	}
	baseline, err := workspacebaseline.Open(ctx, branch.WorkspaceBaselinePath, workspacebaseline.ContentStore(branch.WorkspaceBaselinePath))
	if err != nil {
		return "", err
	}
	defer func() { _ = baseline.Close() }()
	err = baseline.Each(ctx, func(path string, file workspacebaseline.File) error {
		_, err := fmt.Fprintf(digest, "%q %d %q %t\n", path, file.Size, file.SHA256, file.Opaque)
		return err
	})
	return hex.EncodeToString(digest.Sum(nil)), err
}

func sortedPaths(files map[string]string) []string {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func replaceFiles(root string, files map[string]string) error {
	for _, name := range sortedPaths(files) {
		_, err := fseffect.Replace(fseffect.ReplaceRequest{Location: fseffect.Location{Root: root, Rel: name}, Source: strings.NewReader(files[name]), Mode: 0o600})
		if err != nil {
			return err
		}
	}
	return nil
}

// sendFixtureWorker starts a worker as a dispatch does. The job targets the
// runner, so the local poller never claims it, and it names no tool call.
func sendFixtureWorker(ctx context.Context, queue worker.WorkerQueue, records *workerrecords.Store, parent *api.Session, root project.Root, overlay Overlay, id string, paths []string) error {
	actor := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}
	created, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "fixture:" + id + ":worker"}, workerrecords.WorkerSpec{
		AgentType: fixtureAgentType, ScopeMode: workerrecords.ScopeWrite, Charter: api.WorkerTaskCharter{Goal: overlay.Label},
	})
	if err != nil {
		return err
	}
	task := api.WorkerTask{
		ID: id, ParentSessionID: parent.ID, AgentType: fixtureAgentType,
		ExecutionTarget: api.ExecutionTargetRunner, RunnerID: "local", Prompt: fixturePrompt(overlay),
		Brief: overlay.Label, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: paths}, SpawnReason: api.SpawnReasonHumanRequest,
	}
	scope := project.ProjectScope{ProjectID: parent.ProjectID, WorkspaceRootID: root.ID, WorkspacePath: root.Path, HasRoots: true}
	if err := worker.ApplyEnqueueDefaults(&task, scope, worker.DefaultWorkersConfig()); err != nil {
		return err
	}
	_, err = worker.SendRound(ctx, queue, records, task, worker.RoundAdmission{
		Actor: actor, Op: workerrecords.Op{ID: "fixture:" + id + ":round"}, WorkerID: created.WorkerID,
		Spec: workerrecords.RoundSpec{ExecutionTarget: string(api.ExecutionTargetRunner)},
	}, nil)
	return err
}

func fixturePrompt(overlay Overlay) string { return "Implement " + overlay.Label }

func bindFixtureChild(ctx context.Context, queue worker.WorkerQueue, sessions sessionstore.SessionRepository, parent *api.Session, overlay Overlay, id string, paths []string) (*api.Session, error) {
	child, err := sessions.CreateChild(ctx, parent, api.SpawnChildRequest{
		AgentType: fixtureAgentType, Prompt: fixturePrompt(overlay), Files: paths, WorkerJobID: id,
	})
	if err != nil {
		return nil, err
	}
	return child, queue.SetChildSessionID(ctx, id, child.ID)
}
