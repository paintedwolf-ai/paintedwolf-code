package briefingstore

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/db"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Target is a target's stored state.
type Target struct {
	ProfileID        string
	TargetKey        string
	TargetKind       briefing.TargetKind
	TargetJSON       string
	ScopeFingerprint string
	Sections         []TargetSection
	RecordID         string
	Epoch            int64
	Revision         int64
	Attempt          AttemptView
	Facts            TargetFacts
	UpdatedAt        time.Time
}

// TargetFacts are host facts attached to a target beside its resolution.
type TargetFacts struct {
	// Intent is a linked approval's persisted action; provenance only.
	Intent  *Intent
	Outcome Outcome
}

// Outcome is the structured result of the action a target explains.
type Outcome struct {
	State     string `json:"state"`
	ReceiptID string `json:"receipt_id,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
}

// TargetSection is one section of a target's current resolution.
type TargetSection struct {
	briefing.SectionHash
	Resolved bool
}

// AttemptView is a target's latest attempt.
type AttemptView struct {
	ID              string
	Trigger         string
	Class           string
	Status          AttemptStatus
	StartedAt       time.Time
	ErrorCode       string
	Error           string
	SectionFailures []wire.BriefingSectionFailure
	Regenerate      briefing.RegenerateOutcome
}

func (s *Targets) GetTarget(ctx context.Context, projectID, profileID, targetKey string) (Target, error) {
	row, err := s.queries.GetBriefingTarget(ctx, db.GetBriefingTargetParams{ProjectID: projectID, ProfileID: profileID, TargetKey: targetKey})
	if err != nil {
		return Target{}, err
	}
	return targetFromRow(row)
}

// ListTargets returns the stored targets among keys; absent keys are omitted.
func (s *Targets) ListTargets(ctx context.Context, projectID, profileID string, keys []string) ([]Target, error) {
	var out []Target
	for start := 0; start < len(keys); start += lookupChunk {
		rows, err := s.queries.ListBriefingTargets(ctx, db.ListBriefingTargetsParams{ProjectID: projectID, ProfileID: profileID, TargetKeys: keys[start:min(start+lookupChunk, len(keys))]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			target, err := targetFromRow(row)
			if err != nil {
				return nil, err
			}
			out = append(out, target)
		}
	}
	return out, nil
}

func targetFromRow(row db.BriefingTargets) (Target, error) {
	target := Target{
		ProfileID: row.ProfileID, TargetKey: row.TargetKey, TargetKind: briefing.TargetKind(row.TargetKind), TargetJSON: row.TargetJson,
		ScopeFingerprint: row.ScopeFingerprint, RecordID: row.RecordID.String, Epoch: row.CacheEpoch, Revision: row.Revision,
		Attempt: AttemptView{ID: row.AttemptID, Trigger: row.AttemptTrigger, Class: row.InvocationClass, Status: AttemptStatus(row.AttemptStatus),
			ErrorCode: row.ErrorCode, Error: row.ErrorMessage, Regenerate: briefing.RegenerateOutcome(row.RegenerateOutcome)},
	}
	var sections []targetSection
	if err := json.Unmarshal([]byte(row.SectionsJson), &sections); err != nil {
		return Target{}, err
	}
	for _, section := range sections {
		if AttemptStatus(row.AttemptStatus) == AttemptFailed && section.Failure != nil {
			target.Attempt.SectionFailures = append(target.Attempt.SectionFailures, *section.Failure)
		}
		target.Sections = append(target.Sections, TargetSection{SectionHash: briefing.SectionHash{SectionID: section.SectionID, ManifestHash: section.ManifestHash}, Resolved: section.Resolved})
	}
	if err := json.Unmarshal([]byte(row.OutcomeJson), &target.Facts.Outcome); err != nil {
		return Target{}, err
	}
	if row.IntentText.Valid {
		target.Facts.Intent = &Intent{Text: row.IntentText.String, CheckpointID: row.IntentCheckpointID.String, ActionID: row.IntentActionID.String, Scope: row.IntentScope.String}
	}
	var err error
	if row.AttemptStartedAt.Valid {
		if target.Attempt.StartedAt, err = db.ParseTime(row.AttemptStartedAt.String); err != nil {
			return Target{}, err
		}
	}
	target.UpdatedAt, err = db.ParseTime(row.UpdatedAt)
	return target, err
}
