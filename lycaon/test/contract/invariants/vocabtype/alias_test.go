package vocabtype_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabtype"
)

const aliasFixtureVocab = `package api

type MessageKind string
type WorkerStatus string
type WorkflowRunStatus string

type CheckpointStatus string

const (
	CheckpointStatusPending  CheckpointStatus = "pending"
	CheckpointStatusApproved CheckpointStatus = "approved"
	CheckpointStatusRejected CheckpointStatus = "rejected"
	CheckpointStatusExpired  CheckpointStatus = "expired"
	CheckpointStatusCanceled CheckpointStatus = "canceled"
)
`

const aliasFixtureDecl = `package hitl

import "github.com/lycaon/lycaon/pkg/api"

type DecisionStatus = api.CheckpointStatus

const (
	DecisionStatusPending  = api.CheckpointStatusPending
	DecisionStatusApproved = api.CheckpointStatusApproved
	DecisionStatusRejected = api.CheckpointStatusRejected
	DecisionStatusExpired  = api.CheckpointStatusExpired
	DecisionStatusCanceled = api.CheckpointStatusCanceled
)
`

func TestVocabExhaustivenessSeesTypeAlias(t *testing.T) {
	rule := invariantstest.Bare(invariantstest.Rule(t, vocabtype.Family, "vocab-switches-and-defaults-are-exhaustive"))

	t.Run("incomplete switch over alias violates", func(t *testing.T) {
		corpus := invariantstest.Fixture(t, map[string]string{
			"lycaon/pkg/api/checkpoint_status_ids.generated.go": aliasFixtureVocab,
			"lycaon/internal/hitl/manager.go":                   aliasFixtureDecl,
			"lycaon/internal/hitl/switch.go": `package hitl

func classify(status DecisionStatus) string {
	switch status {
	case DecisionStatusApproved:
		return "ok"
	default:
		return "denied"
	}
}
`,
		})
		res := invariants.Evaluate(corpus, rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		if !strings.Contains(res.String(), "omits 4 member(s)") {
			t.Fatalf("expected missing-member violation, got:\n%s", res.String())
		}
	})

	t.Run("exhaustive switch over alias passes", func(t *testing.T) {
		corpus := invariantstest.Fixture(t, map[string]string{
			"lycaon/pkg/api/checkpoint_status_ids.generated.go": aliasFixtureVocab,
			"lycaon/internal/hitl/manager.go":                   aliasFixtureDecl,
			"lycaon/internal/hitl/switch.go": `package hitl

func classify(status DecisionStatus) string {
	switch status {
	case DecisionStatusApproved:
		return "ok"
	case DecisionStatusExpired:
		return "expired"
	case DecisionStatusCanceled:
		return "canceled"
	case DecisionStatusPending, DecisionStatusRejected:
		return "denied"
	default:
		return "denied"
	}
}
`,
		})
		invariantstest.Expect(t, invariants.Evaluate(corpus, rule), invariantstest.Passes, 0)
	})
}
