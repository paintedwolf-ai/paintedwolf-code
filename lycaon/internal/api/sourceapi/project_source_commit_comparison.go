package sourceapi

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type commitWorkingState struct {
	Side sourceledger.ComparisonSide
	OIDs sourceblob.GitOIDs
}

func readWorkingCommit(p *project.Project, rootID, rootAbs, path string) commitWorkingState {
	state := commitWorkingState{}
	side := sourceledger.ComparisonSide{RootID: rootID, Path: path, State: wire.SourceVersionStateUnresolved, Availability: wire.SourceContentAvailabilityUnavailable}
	if !filepath.IsLocal(path) || path == "." {
		side.Reason = "path_unavailable"
		state.Side = side
		return state
	}
	abs, rel, ok := evidence.ResolveCitationAbs(rootAbs, path)
	if !ok || rel != path {
		side.Reason = "path_unavailable"
		state.Side = side
		return state
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		side.State, side.Availability = wire.SourceVersionStateAbsent, wire.SourceContentAvailabilityAbsent
		state.Side = side
		return state
	}
	if err != nil {
		side.Reason = "content_unavailable"
		state.Side = side
		return state
	}
	if !info.Mode().IsRegular() {
		side.Reason = "non_regular_file"
		state.Side = side
		return state
	}
	observation, err := projectsource.ObserveProjectSource(p, projectsource.SourceReadRequest{RootID: rootID, Path: path})
	if err != nil {
		side.Reason = "content_unavailable"
		state.Side = side
		return state
	}
	if !observation.OverLimit {
		state.OIDs = sourceblob.ContentGitOIDs(observation.Revision.Bytes)
	}
	side.State, side.SHA256, side.SizeBytes = wire.SourceVersionStateContent, observation.Revision.SHA256, observation.SizeBytes
	if observation.OverLimit {
		side.Availability, side.Reason = wire.SourceContentAvailabilityNotCaptured, "content_too_large"
		state.Side = side
		return state
	}
	content, err := observation.Project()
	if err != nil {
		side.Reason = "content_unavailable"
		state.Side = side
		return state
	}
	if content.Binary {
		side.Availability, side.Reason = wire.SourceContentAvailabilityBinary, "binary_content"
		state.Side = side
		return state
	}
	side.Availability, side.Content = wire.SourceContentAvailabilityAvailable, content.Content
	state.Side = side
	return state
}

func (s *Review) writeCommitPathComparison(w http.ResponseWriter, r *http.Request, p *project.Project) {
	q := r.URL.Query()
	rootID, path := q.Get("root_id"), q.Get("path")
	if q.Get("baseline") != "commit" || rootID == "" || !filepath.IsLocal(path) || path == "." {
		s.responses.InvalidQueryParam(w, "baseline", "must be commit, with root_id and a local path")
		return
	}
	worktreeID := ""
	if q.Has("worktree_id") {
		worktreeID = q.Get("worktree_id")
		if worktreeID == "" {
			s.responses.InvalidQueryParam(w, "worktree_id", "must be a valid checkout UUID")
			return
		}
	}
	stage := wire.CommitComparisonStage(q.Get("stage"))
	if stage != "" && !slices.Contains(wire.AllCommitComparisonStageValues(), stage) {
		s.responses.InvalidQueryParam(w, "stage", "must be working, staged, or unstaged")
		return
	}
	var expected *string
	if q.Has("expected_head") {
		value := q.Get("expected_head")
		expected = &value
	}
	diff, err := s.Comparisons.loadCommitComparison(r.Context(), p, wire.CommitComparisonSource{
		RootID:       rootID,
		Path:         path,
		ExpectedHead: expected,
		WorktreeID:   worktreeID,
		Stage:        stage,
	}, nil)
	if err != nil {
		s.Comparisons.writeComparisonError(w, r, err)
		return
	}
	s.Comparisons.writeSourceComparison(w, r, p.ID, diff)
}
