package rules_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/pkg/api"
)

type readOutcome int

const (
	readFound readOutcome = iota
	readAbsent
	readFailed
)

var errReadFailed = errors.New("injected read failure")

// scriptedReads answers every host read a condition can make. Each evaluation
// follows one script of outcomes, and advance moves to the next script until
// every outcome of every read the condition reaches has been tried.
type scriptedReads struct {
	script, options []int
	next            int
	seen            vocabulary.Reads
	failed          bool
}

func (r *scriptedReads) begin() { r.next, r.seen, r.failed = 0, 0, false }

func (r *scriptedReads) choose(source vocabulary.Reads, options int) readOutcome {
	r.seen |= source
	if r.next == len(r.script) {
		r.script, r.options = append(r.script, 0), append(r.options, options)
	}
	outcome := readOutcome(r.script[r.next])
	r.next++
	r.failed = r.failed || outcome == readFailed
	return outcome
}

func (r *scriptedReads) advance() bool {
	for i := r.next - 1; i >= 0; i-- {
		if r.script[i]+1 < r.options[i] {
			r.script[i]++
			r.script, r.options = r.script[:i+1], r.options[:i+1]
			return true
		}
	}
	r.script, r.options = nil, nil
	return false
}

func readValue[T any](r *scriptedReads, source vocabulary.Reads, found T) (T, error) {
	var none T
	switch r.choose(source, int(readFailed)+1) {
	case readFound:
		return found, nil
	case readAbsent:
		return none, nil
	default:
		return none, errReadFailed
	}
}

func (r *scriptedReads) LatestEvidence(context.Context, string, string, string, evidence.GateType, inspector.EvidenceScope) (*evidence.Record, error) {
	return readValue(r, vocabulary.ReadsEvidence, &evidence.Record{})
}

func (r *scriptedReads) scan() (*api.CodeScan, error) {
	return readValue(r, vocabulary.ReadsScans, &api.CodeScan{ID: "scan", Status: api.CodeScanStatusComplete})
}

func (r *scriptedReads) FindInFlightForSessionSnapshot(context.Context, string, string, []api.ScanCategory, []string) (*api.CodeScan, error) {
	return r.scan()
}

func (r *scriptedReads) LatestCompleteForSessionSnapshot(context.Context, string, string, []api.ScanCategory) (*api.CodeScan, error) {
	return r.scan()
}

func (r *scriptedReads) LatestRequiredScanForSession(context.Context, string) (*api.CodeScan, error) {
	return r.scan()
}

func (r *scriptedReads) SourceSnapshotID(context.Context, string) (string, error) {
	id, err := readValue(r, vocabulary.ReadsSourceSnapshot, "snapshot")
	if err == nil && id == "" {
		// The scan conditions refuse a source without an identity.
		r.failed = true
		return "", errReadFailed
	}
	return id, err
}

func (r *scriptedReads) Status(context.Context, string, string) (api.WorkflowRunObligation, error) {
	return readValue(r, vocabulary.ReadsObligation, api.WorkflowRunObligation{Status: api.ObligationStatusComplete})
}

const readObligationKind = "scan"

func (r *scriptedReads) deps() conditions.RegistryDeps {
	session := func(source vocabulary.Reads) func(context.Context, string) (bool, error) {
		return func(context.Context, string) (bool, error) { return readValue(r, source, true) }
	}
	return conditions.RegistryDeps{
		SessionWorkIDs: func(context.Context, string) ([]string, error) {
			return readValue(r, vocabulary.ReadsPlanProgress, []string{"step"})
		},
		Evidence:           r,
		GroundingBlocked:   session(vocabulary.ReadsGrounding),
		DoomLoopExceeded:   session(vocabulary.ReadsRepeatedCalls),
		PlanCloseout:       session(vocabulary.ReadsPlanProgress),
		SourceVerifyPassed: session(vocabulary.ReadsSourceCheck),
		DeliveryReported: func(context.Context, string, string, string) (bool, error) {
			return readValue(r, vocabulary.ReadsDeliveryReport, true)
		},
		ScanLedger:              r,
		SourceSnapshots:         r,
		ScanProactiveCategories: api.AllScanCategoryValues(),
		SecurityScannersEnabled: func() bool {
			return r.choose(vocabulary.ReadsScannerSettings, int(readAbsent)+1) == readFound
		},
		ObligationResolvers: map[string]conditions.ObligationStatusReader{readObligationKind: r},
		ApprovalDenied:      session(vocabulary.ReadsApprovals),
		WorkerCycleIdle: func(string, string, string) (bool, error) {
			return readValue(r, vocabulary.ReadsWorkers, true)
		},
		ChildRunStatus: func(context.Context, string) (string, error) {
			return readValue(r, vocabulary.ReadsChildRun, string(api.WorkflowRunStatusComplete))
		},
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return readValue(r, vocabulary.ReadsBlueprint, "plan")
		},
		// The app binds only the file reader above.
		BlueprintGet: func(context.Context, string) (*api.Blueprint, error) {
			r.seen |= vocabulary.ReadsBlueprint
			return nil, nil
		},
	}
}

// conditionIDs lists every registered condition, and each family once per
// argument that can select a different source.
func conditionIDs(reg *conditions.ConditionRegistry) map[string][]string {
	arguments := []string{"closeout", readObligationKind, "review"}
	for _, gate := range evidence.AllGateTypes() {
		arguments = append(arguments, string(gate))
	}
	ids := map[string][]string{}
	for _, name := range reg.ExactNames() {
		ids[name] = []string{name}
	}
	for _, prefix := range reg.ParameterizedPrefixes() {
		for _, argument := range arguments {
			ids[prefix+"*"] = append(ids[prefix+"*"], prefix+argument)
		}
	}
	return ids
}

// Every condition declares exactly the sources it reads, and reports a read
// that failed. An undeclared source leaves a wait asleep after it changes; a
// swallowed failure shows a gate as open or unfinished when nobody knows.
func TestConditionsDeclareTheirReads(t *testing.T) {
	reads := &scriptedReads{}
	deps := reads.deps()
	for i := range reflect.TypeFor[conditions.RegistryDeps]().NumField() {
		if reflect.ValueOf(deps).Field(i).IsZero() {
			t.Errorf("no scripted source for %s", reflect.TypeFor[conditions.RegistryDeps]().Field(i).Name)
		}
	}
	reg, err := conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "build conditions", err)
	testutil.FailErr(t, "add rule conditions", rules.RegisterRuleConditions(reg))

	variables := []map[string]any{
		{},
		{
			"gates":          map[string]any{"human_approval": true},
			"worker_cycle":   map[string]any{"evaluating": true, "summary_status": string(api.WorkerSummaryStatusComplete)},
			"human_approval": map[string]any{"issued": true, "ready": true, "blueprint_path": "plan.md", "blueprint_hash": "hash"},
		},
	}
	var covered vocabulary.Reads
	for declaration, ids := range conditionIDs(reg) {
		var read vocabulary.Reads
		for _, id := range ids {
			for _, vars := range variables {
				for more := true; more; more = reads.advance() {
					reads.begin()
					held, err := reg.Evaluate(id, conditions.EvalContext{
						Ctx: t.Context(), SessionID: "session", ProjectID: "project", ProjectDir: t.TempDir(),
						BlueprintPath: "plan.md", WorkflowRunID: "run", Phase: "work", Vars: vars,
					})
					read |= reads.seen
					if reads.failed && (held || err == nil) {
						t.Errorf("%s = %v, %v after a read failed (%s)", id, held, err, reads.seen)
					}
				}
			}
		}
		if declared := vocabulary.PropertiesOf(declaration).Reads; declared != read {
			t.Errorf("%s declares reads [%s] and reads [%s]", declaration, declared, read)
		}
		covered |= read
	}
	if covered != vocabulary.AllReads {
		t.Errorf("no condition reads [%s]", vocabulary.AllReads&^covered)
	}
}
