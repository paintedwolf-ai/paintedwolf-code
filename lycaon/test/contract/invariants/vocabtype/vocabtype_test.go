package vocabtype_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabtype"
)

var baseVocabTree = map[string]string{
	"lycaon/pkg/api/message_kind_ids.generated.go": `package api

type MessageKind string

const (
	MessageKindDraft MessageKind = "draft"
	MessageKindNote  MessageKind = "agent_note"
)
`,
	"lycaon/pkg/api/worker_status_ids.generated.go": `package api

type WorkerStatus string

const (
	WorkerStatusPending  WorkerStatus = "pending"
	WorkerStatusRunning  WorkerStatus = "running"
	WorkerStatusComplete WorkerStatus = "complete"
)
`,
	"lycaon/pkg/api/workflow_run_status_ids.generated.go": `package api

type WorkflowRunStatus string

const (
	WorkflowRunStatusActive   WorkflowRunStatus = "active"
	WorkflowRunStatusComplete WorkflowRunStatus = "complete"
)
`,
	"lycaon/pkg/api/single_const.generated.go": `package api

type SingleConst string

const SingleConstOnly SingleConst = "only"
`,
	"lycaon/pkg/api/helper.go": `package api

// Defining package may reference raw values without triggering external-caller literal rules.
func IsDraftLocal(k MessageKind) bool {
	return k == "draft"
}
`,
	"lycaon/internal/consumer/clean.go": `package consumer

import (
	"errors"

	"github.com/lycaon/lycaon/pkg/api"
)

func CleanSwitch(s api.WorkerStatus) string {
	switch s {
	case api.WorkerStatusPending:
		return "p"
	case api.WorkerStatusRunning:
		return "r"
	case api.WorkerStatusComplete:
		return "c"
	}
	return ""
}

func CleanFailClosedError(s api.WorkerStatus) (string, error) {
	switch s {
	case api.WorkerStatusPending:
		return "p", nil
	default:
		return "", errors.New("unknown worker status")
	}
}

func CleanFailClosedPanic(s api.WorkerStatus) string {
	switch s {
	case api.WorkerStatusPending:
		return "p"
	default:
		panic("unexpected worker status")
	}
}

func assertNever(_ any) { panic("unreachable") }

func CleanFailClosedAssertNever(s api.WorkerStatus) string {
	switch s {
	case api.WorkerStatusPending:
		return "p"
	default:
		assertNever(s)
		return ""
	}
}

func CleanEmptyCheck(s api.WorkerStatus) error {
	if s == "" {
		return errors.New("missing status")
	}
	return nil
}

func CleanComparisons(k api.MessageKind) bool {
	if k == "" {
		return false
	}
	return k == api.MessageKindDraft
}
`,
}

func TestVocabLiteralsRule(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, vocabtype.Family, "vocab-values-use-declared-constants")

	for name, tc := range map[string]struct {
		overrides map[string]string
		want      invariantstest.Outcome
		wantCount int
		wantSub   string
	}{
		"clean callers pass": {
			want: invariantstest.Passes,
		},
		"direct equality comparison with literal": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(k api.MessageKind) bool { return k == "draft" }
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `MessageKindDraft`,
		},
		"string cast equality comparison with literal": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(k api.MessageKind) bool { return "agent_note" != string(k) }
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `MessageKindNote`,
		},
		"switch case with string literal": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(k api.MessageKind) bool {
	switch k {
	case "draft":
		return true
	default:
		return false
	}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `switched on for MessageKind`,
		},
		"map key and index literal": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad() bool {
	m := map[api.MessageKind]bool{"draft": true}
	return m["agent_note"]
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 2,
			wantSub:   `used as map key for MessageKind`,
		},
		"slice list and explicit conversion literal": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad() []api.WorkerStatus {
	return []api.WorkerStatus{"pending", api.WorkerStatus("unknown_literal")}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 2,
			wantSub:   `listed beside WorkerStatus`,
		},
		"contextual assignment and struct field literal": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

type holder struct{ kind api.MessageKind }

func bad() holder {
	var k api.MessageKind
	k = "draft"
	return holder{kind: k}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `used as MessageKind`,
		},
		"single-constant generated type is ignored": {
			overrides: map[string]string{
				"lycaon/internal/consumer/single.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func ok(s api.SingleConst) bool { return s == "only" }
`,
			},
			want: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, invariantstest.With(baseVocabTree, tc.overrides))
			res := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, res, tc.want, tc.wantCount)
			if tc.wantSub != "" && !strings.Contains(res.String(), tc.wantSub) {
				t.Fatalf("result missing %q:\n%s", tc.wantSub, res)
			}
		})
	}
}

func TestVocabExhaustivenessRule(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, vocabtype.Family, "vocab-switches-and-defaults-are-exhaustive")

	for name, tc := range map[string]struct {
		overrides map[string]string
		want      invariantstest.Outcome
		wantCount int
		wantSub   string
	}{
		"clean exhaustive and fail-closed switches pass": {
			want: invariantstest.Passes,
		},
		"incomplete switch without default": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus) bool {
	switch s {
	case api.WorkerStatusPending:
		return true
	}
	return false
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `omits 2 member(s)`,
		},
		"incomplete switch with silent non-error default": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus) string {
	switch s {
	case api.WorkerStatusPending:
		return "p"
	default:
		return "fallback"
	}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `does not reject on every reachable path`,
		},
		"partial if branch panicking with fallthrough violates": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus, debug bool) string {
	switch s {
	case api.WorkerStatusPending:
		return "p"
	default:
		if debug {
			panic("unexpected")
		}
		return "fallback"
	}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `does not reject on every reachable path`,
		},
		"shadowed non-panicking assertNever helper violates": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus) string {
	assertNever := func(_ any) {}
	switch s {
	case api.WorkerStatusPending:
		return "p"
	default:
		assertNever(s)
		return ""
	}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `does not reject on every reachable path`,
		},
		"possibly nil error variable return violates": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus, maybeErr error) (string, error) {
	switch s {
	case api.WorkerStatusPending:
		return "p", nil
	default:
		return "", maybeErr
	}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `does not reject on every reachable path`,
		},
		"legitimate multi-path rejection and sentinel error pass": {
			overrides: map[string]string{
				"lycaon/internal/consumer/good.go": `package consumer

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

var errUnknownStatus = errors.New("unknown status")

func goodMultiPath(s api.WorkerStatus, strict bool) (string, error) {
	switch s {
	case api.WorkerStatusPending:
		return "p", nil
	default:
		if strict {
			return "", fmt.Errorf("unexpected status %q", s)
		} else {
			return "", errUnknownStatus
		}
	}
}
`,
			},
			want: invariantstest.Passes,
		},
		"switch default returning same vocab member": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus) api.WorkerStatus {
	switch s {
	case api.WorkerStatusPending:
		return api.WorkerStatusPending
	case api.WorkerStatusRunning:
		return api.WorkerStatusRunning
	case api.WorkerStatusComplete:
		return api.WorkerStatusComplete
	default:
		return api.WorkerStatusPending
	}
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `silently defaults to vocab member "pending"`,
		},
		"switch default assigning same vocab member": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s api.WorkerStatus) api.WorkerStatus {
	var out api.WorkerStatus
	switch s {
	case api.WorkerStatusPending:
		out = api.WorkerStatusPending
	default:
		out = api.WorkerStatusRunning
	}
	return out
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `silently defaults to vocab member "running"`,
		},
		"empty check silently assigning vocab member on variable and struct field": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

type rec struct{ status api.WorkerStatus }

func bad(s api.WorkerStatus, r *rec) (api.WorkerStatus, *rec) {
	if s == "" {
		s = api.WorkerStatusPending
	}
	if "" == r.status {
		r.status = api.WorkerStatusRunning
	}
	return s, r
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 2,
			wantSub:   `empty check on WorkerStatus silently defaults to vocab member`,
		},
		"pointer vocab type is unwrapped": {
			overrides: map[string]string{
				"lycaon/internal/consumer/bad.go": `package consumer

import "github.com/lycaon/lycaon/pkg/api"

func bad(s *api.WorkerStatus) bool {
	if s == nil {
		return false
	}
	switch *s {
	case api.WorkerStatusPending:
		return true
	}
	return false
}
`,
			},
			want:      invariantstest.Violates,
			wantCount: 1,
			wantSub:   `omits 2 member(s)`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, invariantstest.With(baseVocabTree, tc.overrides))
			res := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, res, tc.want, tc.wantCount)
			if tc.wantSub != "" && !strings.Contains(res.String(), tc.wantSub) {
				t.Fatalf("result missing %q:\n%s", tc.wantSub, res)
			}
		})
	}
}

func TestVocabDiscoverySharesRegistryAndFailsClosedOnMissingAnchor(t *testing.T) {
	t.Parallel()
	litRule := invariantstest.Rule(t, vocabtype.Family, "vocab-values-use-declared-constants")
	exhRule := invariantstest.Rule(t, vocabtype.Family, "vocab-switches-and-defaults-are-exhaustive")

	corpus := invariantstest.Fixture(t, baseVocabTree)
	invariantstest.Expect(t, invariants.Evaluate(corpus, litRule), invariantstest.Passes, 0)
	invariantstest.Expect(t, invariants.Evaluate(corpus, exhRule), invariantstest.Passes, 0)
	if stats := corpus.Stats(); stats.TypeChecks != 1 {
		t.Fatalf("TypeChecks = %d, want 1 shared type-check across both rules", stats.TypeChecks)
	}

	missingAnchorTree := invariantstest.With(baseVocabTree, map[string]string{
		"lycaon/pkg/api/worker_status_ids.generated.go": "",
		"lycaon/internal/consumer/clean.go":             "package consumer\n",
	})
	missingCorpus := invariantstest.Fixture(t, missingAnchorTree)
	invariantstest.Expect(t, invariants.Evaluate(missingCorpus, litRule), invariantstest.MissesAnchor, 0)
}
