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
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

var errUnread = errors.New("fact cannot be read")

// factReads counts the reads of one evaluation and fails the chosen one.
type factReads struct {
	made   []string
	failAt int
	seen   map[string]bool
}

func (r *factReads) read(fact string) error {
	r.made = append(r.made, fact)
	r.seen[fact] = true
	if len(r.made)-1 == r.failAt {
		return errUnread
	}
	return nil
}

type readEvidence struct{ *factReads }

func (r readEvidence) LatestEvidence(context.Context, string, string, string, evidence.GateType, inspector.EvidenceScope) (*evidence.Record, error) {
	return nil, r.read("Evidence")
}

type readSnapshots struct{ *factReads }

func (r readSnapshots) SourceSnapshotID(context.Context, string) (string, error) {
	return "snapshot", r.read("SourceSnapshots")
}

type readScans struct{ *factReads }

func (r readScans) scan() (*api.CodeScan, error) {
	if err := r.read("ScanLedger"); err != nil {
		return nil, err
	}
	return &api.CodeScan{ID: "scan", Status: api.CodeScanStatusComplete}, nil
}

func (r readScans) FindInFlightForSessionSnapshot(context.Context, string, string, []api.ScanCategory, []string) (*api.CodeScan, error) {
	return nil, r.read("ScanLedger")
}

func (r readScans) LatestCompleteForSessionSnapshot(context.Context, string, string, []api.ScanCategory) (*api.CodeScan, error) {
	return r.scan()
}

func (r readScans) LatestRequiredScanForSession(context.Context, string) (*api.CodeScan, error) {
	return r.scan()
}

type readObligation struct{ *factReads }

func (r readObligation) Status(context.Context, string, string) (api.WorkflowRunObligation, error) {
	return api.WorkflowRunObligation{Status: api.ObligationStatusComplete}, r.read("ObligationResolvers")
}

// recordedFacts supplies every fact a condition can ask for. A reader that has
// no way to say that its read failed is refused.
func recordedFacts(t *testing.T, reads *factReads) (deps conditions.RegistryDeps, readers []string) {
	t.Helper()
	deps = conditions.RegistryDeps{
		Evidence: readEvidence{reads}, SourceSnapshots: readSnapshots{reads}, ScanLedger: readScans{reads},
		ObligationResolvers: map[string]conditions.ObligationStatusReader{"kind": readObligation{reads}},
	}
	texts := map[string]string{"BlueprintContent": conditionstest.PlanWithTasks, "ChildRunStatus": string(api.WorkflowRunStatusComplete)}
	failure := reflect.TypeFor[error]()
	value := reflect.ValueOf(&deps).Elem()
	for i := range value.NumField() {
		name, field := value.Type().Field(i).Name, value.Field(i)
		switch field.Kind() {
		case reflect.Interface, reflect.Map:
			if field.IsNil() {
				t.Fatalf("no recorded reader for %s", name)
			}
			readers = append(readers, name)
		case reflect.Func:
			kind := field.Type()
			if kind.NumIn() == 0 {
				continue // a setting in memory, not a read
			}
			if kind.Out(kind.NumOut()-1) != failure {
				t.Errorf("%s cannot say that its read failed", name)
				continue
			}
			readers = append(readers, name)
			field.Set(reflect.MakeFunc(kind, func([]reflect.Value) []reflect.Value {
				out := make([]reflect.Value, kind.NumOut())
				for n := range out {
					out[n] = reflect.New(kind.Out(n)).Elem()
					switch out[n].Kind() {
					case reflect.Bool:
						out[n].SetBool(true)
					case reflect.String:
						out[n].SetString(texts[name])
					case reflect.Slice:
						out[n].Set(reflect.ValueOf([]string{"work"}))
					}
				}
				if err := reads.read(name); err != nil {
					for n := range out {
						out[n].SetZero()
					}
					out[len(out)-1].Set(reflect.ValueOf(err))
				}
				return out
			}))
		}
	}
	return deps, readers
}

// A condition that could not read a fact it asked for says so: it answers
// neither yes nor no. This holds for each condition of workflows and rules and
// for each of its reads.
func TestNoConditionAnswersFromAFactItCouldNotRead(t *testing.T) {
	reads := &factReads{seen: map[string]bool{}}
	deps, readers := recordedFacts(t, reads)
	reg, err := conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "build conditions", err)
	testutil.FailErr(t, "add rule conditions", rules.RegisterRuleConditions(reg))

	names := reg.ExactNames()
	for _, prefix := range reg.ParameterizedPrefixes() {
		for _, subject := range []string{"closeout", "kind", string(evidence.GateTypeSecurity), string(evidence.GateTypeVerify), string(evidence.GateTypeReview)} {
			names = append(names, prefix+subject)
		}
	}
	approval := map[string]any{"active": true, "issued": true, "ready": true, "blueprint_path": "plan.md", "blueprint_hash": "hash"}
	finishing := map[string]any{"evaluating": true, "summary_status": string(api.WorkerSummaryStatusComplete)}
	for _, vars := range []map[string]any{
		{"human_approval": approval, "worker_cycle": finishing},
		{"human_approval": approval, "gates": map[string]any{"human_approval": true}},
	} {
		for _, work := range []string{"", "work"} {
			ec := conditions.EvalContext{
				SessionID: "chat", ProjectID: "project", ProjectDir: "/project", WorkflowRunID: "run", Phase: "phase",
				BlueprintPath: "plan.md", EvidenceLegID: work, ToolName: toolcontract.ToolTask, Vars: vars,
			}
			for _, name := range names {
				reads.made, reads.failAt = nil, -1
				if _, err := reg.Evaluate(name, ec); err != nil {
					t.Errorf("%s with readable facts: %v", name, err)
					continue
				}
				for at, fact := range reads.made {
					reads.made, reads.failAt = nil, at
					if met, err := reg.Evaluate(name, ec); met || !errors.Is(err, errUnread) {
						t.Errorf("%s with %s unread = %v, %v", name, fact, met, err)
					}
				}
			}
		}
	}
	for _, reader := range readers {
		if !reads.seen[reader] {
			t.Errorf("no condition asked for %s", reader)
		}
	}
}
