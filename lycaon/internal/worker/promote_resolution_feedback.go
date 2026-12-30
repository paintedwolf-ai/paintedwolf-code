package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// A version the host cannot read is not a replacement it can recommend.
func (choice readyChoice) actions() []api.WorkerPromoteResolutionAction {
	switch choice {
	case readyChoiceOpaque, readyChoiceLarge, readyChoiceUnread:
		out := []api.WorkerPromoteResolutionAction{api.WorkerPromoteResolutionActionKeepOurs, api.WorkerPromoteResolutionActionDrop}
		if choice != readyChoiceUnread {
			out = append(out, api.WorkerPromoteResolutionActionKeepTheirs)
		}
		return out
	}
	return nil
}

func (choice readyChoice) actionList() string {
	var values []string
	for _, action := range choice.actions() {
		values = append(values, string(action))
	}
	return strings.Join(values, ", ")
}

// A caller can attempt a resolution without a preview. Use the same assessment
// as a new preview, including current file sizes and unreadable inputs.
func (s *MergeService) rejectResolution(ctx context.Context, work promoteWork, paths []string, byPath map[string]api.WorkerPromoteResolution, cause error) error {
	data := map[string]any{"job_id": work.overlayID, "reason": cause.Error()}
	assessment, err := s.assessMerge(ctx, work.sessionID, work.task, paths, work.checkpointID, nil)
	if err == nil {
		addResolutionChoices(data, assessment.Conflicts, byPath)
	}
	return s.reject(ctx, policycode.OverlayPromoteResolutionsRequired, data)
}

func addResolutionChoices(data map[string]any, conflicts []PromoteConflict, byPath map[string]api.WorkerPromoteResolution) {
	groups := make(map[readyChoice][]string)
	count := 0
	for _, c := range conflicts {
		res, asked := byPath[c.Path]
		if !asked || c.omitted == "" || c.Reason == api.WorkerPromoteReasonSharedTarget {
			continue
		}
		if res.Action != "" && res.Action != api.WorkerPromoteResolutionActionKeepBoth {
			continue
		}
		groups[c.omitted] = append(groups[c.omitted], fmt.Sprintf("%q (%s)", c.Path, c.omitted.actionList()))
		count++
	}
	if count == 0 {
		return
	}
	data["whole_file_count"] = count
	data["large_file_choices"], _ = BoundRejectPathList(groups[readyChoiceLarge])
	data["opaque_file_choices"], _ = BoundRejectPathList(groups[readyChoiceOpaque])
	data["unread_file_choices"], _ = BoundRejectPathList(groups[readyChoiceUnread])
}
