package tools_test

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type mergeRule int

const (
	// committedEffect crosses every seam, whether or not the child failed.
	committedEffect mergeRule = iota
	// advisoryFact crosses by scope.
	advisoryFact
	// wholeProgramFact crosses only when the parent receives the whole program.
	wholeProgramFact
	// outerEnvelope describes the child's own call and never crosses.
	outerEnvelope
	// shownByResult crosses no merge and stays when a program leaves its call:
	// whoever returns the result that shows it takes it.
	shownByResult
)

// Every exported field of ToolInvocationOut has exactly one merge rule.
var invocationOutRules = map[string]mergeRule{
	"SourceContext":    committedEffect,
	"ChangedFiles":     committedEffect,
	"FileEdits":        committedEffect,
	"OmittedEdits":     committedEffect,
	"SourceReads":      committedEffect,
	"SourceDeliveries": committedEffect,
	"RecordDeliveries": committedEffect,
	"ShownEnds":        shownByResult,
	"Listener":         committedEffect,
	"ExternalAccess":   committedEffect,
	"TurnEffect":       committedEffect,
	"Facts":            advisoryFact,
	"DisplaySubject":   outerEnvelope,
	"OwnerInvoked":     outerEnvelope,
	"OwnerRef":         outerEnvelope,
	"WorkerReport":     committedEffect,
	"Completion":       outerEnvelope,
	"OverlayPromotion": committedEffect,
	"Visual":           outerEnvelope,
	"Skill":            outerEnvelope,
	"Process":          outerEnvelope,
	"Verdict":          outerEnvelope,
	"CommandProgram":   outerEnvelope,
	"PythonReceiptID":  outerEnvelope,
	"ProgramRefusal":   outerEnvelope,
	"Command":          wholeProgramFact,
	"ShownFires":       wholeProgramFact,
	"SourceRun":        outerEnvelope,
	"Retrieval":        outerEnvelope,
	"CardFacts":        outerEnvelope,
}

func sourceTarget(path string) api.NavigationTarget {
	return api.NavigationTarget{ProjectID: "project", RootID: "root", Path: path, EntryKind: api.NavigationEntryKindFile}
}

// filledOut sets every exported field to a value a merge can observe.
func filledOut(t *testing.T) *tools.ToolInvocationOut {
	t.Helper()
	out := &tools.ToolInvocationOut{}
	value := reflect.ValueOf(out).Elem()
	for i := range value.NumField() {
		field, info := value.Field(i), value.Type().Field(i)
		if !info.IsExported() {
			continue
		}
		switch field.Kind() {
		case reflect.Pointer:
			field.Set(reflect.New(field.Type().Elem()))
		case reflect.String:
			field.SetString("set")
		case reflect.Bool:
			field.SetBool(true)
		case reflect.Int:
			field.SetInt(1)
		case reflect.Slice:
			field.Set(reflect.MakeSlice(field.Type(), 1, 1))
		case reflect.Struct:
		default:
			t.Fatalf("field %s has kind %s; teach filledOut to set it", info.Name, field.Kind())
		}
	}
	out.Retrieval = tools.Retrieval{Source: "fixture", MCP: &evidence.MCPContent{StructuredBytes: 7}}
	out.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{sourceTarget("a.go")}}
	out.ChangedFiles = tools.ChangedFilesState{Paths: []string{"/workspace/a.go"}, Omitted: 1, Incomplete: true}
	out.Command = tools.CommandOutcome{Started: true, ChangedNothing: true}
	out.OmittedEdits = tools.OmittedFileEdits{Count: 1}
	out.SourceDeliveries = []tools.SourceDeliveryTag{{Handle: "delivery-1"}}
	out.Facts = guidance.ToolResultFacts{ProviderErrorCode: "provider"}.WithFeedback(policycode.ToolOutputTruncated, nil, nil)
	out.ShownEnds = []api.ShownEnd{{Kind: "scan", SourceID: "scan-1"}}
	out.RecordDeliveries = tools.RecordDeliveries{
		Uncredited: []tools.UncreditedRecordRead{{Relation: "messages", EvidenceKind: "recall", Reason: "cut"}},
		Emitted:    []tools.EmittedRecordPin{{SourceID: "record:messages/m1", Relation: "messages", EvidenceKind: "recall", RecordID: "m1"}},
		Ends:       []tools.EmittedEnd{{End: api.ShownEnd{Kind: "scan", SourceID: "scan-1"}, Sink: tools.RecordSinkStdout}},
	}
	if missing := emptyFields(out.RecordDeliveries); len(missing) != 0 {
		t.Fatalf("teach filledOut to set RecordDeliveries %v", missing)
	}
	out.Facts.Confine.Applied = true
	return out
}

// emptyFields names the fields of a struct that hold nothing.
func emptyFields(of any) (names []string) {
	value := reflect.ValueOf(of)
	for i := range value.NumField() {
		if value.Field(i).IsZero() {
			names = append(names, value.Type().Field(i).Name)
		}
	}
	return names
}

func TestToolInvocationOutFieldsEachHaveOneMergeRule(t *testing.T) {
	outType := reflect.TypeFor[tools.ToolInvocationOut]()
	exported := map[string]bool{}
	for i := range outType.NumField() {
		field := outType.Field(i)
		if !field.IsExported() {
			continue
		}
		exported[field.Name] = true
		if _, ok := invocationOutRules[field.Name]; !ok {
			t.Errorf("field %s has no merge rule: classify it and make MergeChild and TakeCommitted honor the rule", field.Name)
		}
	}
	for name := range invocationOutRules {
		if !exported[name] {
			t.Errorf("merge rule names %s, which is not a field", name)
		}
	}
}

func TestMergeChildAppliesEachFieldRule(t *testing.T) {
	for _, scope := range []tools.MergeScope{tools.MergeStageOK, tools.MergeStageFailed, tools.MergeProgram} {
		t.Run(fmt.Sprint(scope), func(t *testing.T) {
			parent := &tools.ToolInvocationOut{}
			parent.MergeChild(t.Context(), filledOut(t), scope)
			value := reflect.ValueOf(parent).Elem()
			for name, rule := range invocationOutRules {
				merged := !value.FieldByName(name).IsZero()
				switch rule {
				case committedEffect:
					if !merged {
						t.Errorf("effect %s did not cross", name)
					}
				case outerEnvelope, shownByResult:
					if merged {
						t.Errorf("own field %s crossed", name)
					}
				case wholeProgramFact:
					if merged != (scope == tools.MergeProgram) {
						t.Errorf("program fact %s crossed = %v at scope %v", name, merged, scope)
					}
				case advisoryFact:
				}
			}
			if scope == tools.MergeProgram && (!parent.Command.Started || !parent.Command.ChangedNothing) {
				t.Errorf("command outcome %+v lost fields across MergeProgram", parent.Command)
			}
			if lost := emptyFields(parent.RecordDeliveries); len(lost) != 0 {
				t.Errorf("record deliveries %v did not cross", lost)
			}
			facts := parent.Facts
			wantFeedback := scope != tools.MergeStageFailed
			if got := len(facts.Feedback) == 1 && facts.Confine.Applied; got != wantFeedback {
				t.Errorf("feedback and confinement crossed = %v, want %v: %+v", got, wantFeedback, facts)
			}
			if got := facts.ProviderErrorCode != ""; got != (scope == tools.MergeProgram) {
				t.Errorf("whole facts crossed = %v at scope %v", got, scope)
			}
		})
	}
}

func TestMergeStageFailedPreservesPublishedPythonPlaces(t *testing.T) {
	child := filledOut(t)
	place := guidance.PythonReferencePlaces{ExecutionID: "child-stage", Places: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}}}
	outside := &guidance.PythonOutsidePaths{
		Summary: &pythonruntime.OutsidePathSummary{
			Attempts: 2,
			Samples:  []pythonruntime.OutsidePathSample{{Path: "/etc/passwd"}},
		},
		FolderVars: []string{"repo"},
	}
	lost := &guidance.LostVersion{Path: "a.go", VersionPath: "@output/versions/v1/app/a.go"}
	child.Facts = child.Facts.WithPythonReferencePlaces(place).WithPythonOutsidePaths(outside).WithLostVersion(lost)
	for _, scope := range []tools.MergeScope{tools.MergeStageOK, tools.MergeStageFailed, tools.MergeProgram} {
		var parent tools.ToolInvocationOut
		parent.MergeChild(t.Context(), child, scope)
		if parent.Facts.PythonOutsidePaths.Empty() || parent.Facts.PythonOutsidePaths.Summary.Attempts != 2 {
			t.Fatalf("scope %v lost PythonOutsidePaths: %+v", scope, parent.Facts.PythonOutsidePaths)
		}
		if !reflect.DeepEqual(parent.Facts.LostVersion, lost) {
			t.Fatalf("scope %v: lost version = %+v, want %+v", scope, parent.Facts.LostVersion, lost)
		}
	}
	var parent tools.ToolInvocationOut
	parent.MergeChild(t.Context(), child, tools.MergeStageFailed)
	if !reflect.DeepEqual(parent.Facts.PythonUnresolvedPlaces, []guidance.PythonReferencePlaces{place}) {
		t.Fatal("failed stage lost its published Python place or count")
	}
	if len(parent.Facts.Feedback) != 0 || parent.Facts.Confine.Applied || parent.Facts.ProviderErrorCode != "" {
		t.Fatal("failed stage propagated successful-stage or whole-program facts")
	}
}

func TestMergeChildKeepsSourceContextAndDeliveriesBounded(t *testing.T) {
	parent := &tools.ToolInvocationOut{}
	for range 2 {
		child := filledOut(t)
		child.ChangedFiles.Omitted = 0
		child.ChangedFiles.Incomplete = false
		parent.MergeChild(t.Context(), child, tools.MergeStageOK)
	}
	if got := len(parent.SourceContext.Locations); got != 1 {
		t.Fatalf("a repeated location was recorded %d times", got)
	}
	if got := len(parent.SourceDeliveries); got != 1 {
		t.Fatalf("a repeated delivery handle was recorded %d times", got)
	}
	wide := &tools.ToolInvocationOut{SourceContext: &api.SourceContext{}}
	for i := range api.MaxSourceContextLocations + 1 {
		wide.SourceContext.Locations = append(wide.SourceContext.Locations, sourceTarget(fmt.Sprintf("wide/%d.go", i)))
	}
	for i := range tools.MaxSourceDeliveryTags + 1 {
		wide.SourceDeliveries = append(wide.SourceDeliveries, tools.SourceDeliveryTag{Handle: fmt.Sprintf("wide-%d", i)})
	}
	parent.MergeChild(t.Context(), wide, tools.MergeStageOK)
	if got := len(parent.SourceContext.Locations); got != api.MaxSourceContextLocations || !parent.SourceContext.Truncated {
		t.Fatalf("locations = %d truncated = %v, want the cap and the truncation mark", got, parent.SourceContext.Truncated)
	}
	if got := len(parent.SourceDeliveries); got != tools.MaxSourceDeliveryTags {
		t.Fatalf("delivery tags = %d, want the cap %d", got, tools.MaxSourceDeliveryTags)
	}
}

func TestMergeChildBoundsChangedFilesAndPreservesOrder(t *testing.T) {
	ctx := t.Context()
	parent := &tools.ToolInvocationOut{}
	parent.RecordChangedFile(ctx, "/ws/first.go")
	parent.RecordChangedFile(ctx, "/ws/second.go")
	parent.RecordChangedFile(ctx, "/ws/first.go") // duplicate must preserve first order

	failedChild := &tools.ToolInvocationOut{}
	failedChild.RecordChangedFile(ctx, "/ws/second.go")
	failedChild.RecordChangedFile(ctx, "/ws/third.go")
	parent.MergeChild(ctx, failedChild, tools.MergeStageFailed)

	want := []string{"/ws/first.go", "/ws/second.go", "/ws/third.go"}
	if !reflect.DeepEqual(parent.ChangedFiles.Paths, want) {
		t.Fatalf("ChangedFiles.Paths = %v, want %v", parent.ChangedFiles.Paths, want)
	}
	if parent.ChangedFiles.Omitted != 0 {
		t.Fatalf("ChangedFiles.Omitted = %d, want 0", parent.ChangedFiles.Omitted)
	}

	wide := &tools.ToolInvocationOut{}
	defer func() { _ = wide.CloseChangedFilesSpool() }()
	defer func() { _ = parent.CloseChangedFilesSpool() }()
	for i := range tools.MaxChangedFiles + 5 {
		wide.RecordChangedFile(ctx, fmt.Sprintf("/ws/wide/%d.go", i))
	}
	if got := len(wide.ChangedFiles.Paths); got != tools.MaxChangedFiles {
		t.Fatalf("wide ChangedFiles.Paths = %d, want cap %d", got, tools.MaxChangedFiles)
	}
	if wide.ChangedFiles.Omitted != 5 {
		t.Fatalf("wide ChangedFiles.Omitted = %d, want 5", wide.ChangedFiles.Omitted)
	}
	if wide.SourceContext == nil || !wide.SourceContext.Truncated {
		t.Fatalf("wide overflow did not truncate SourceContext: %+v", wide.SourceContext)
	}

	parent.MergeChild(t.Context(), wide, tools.MergeStageOK)
	if got := len(parent.ChangedFiles.Paths); got != tools.MaxChangedFiles {
		t.Fatalf("merged ChangedFiles.Paths = %d, want cap %d", got, tools.MaxChangedFiles)
	}
	if parent.ChangedFiles.Omitted != 8 {
		t.Fatalf("merged ChangedFiles.Omitted = %d, want 8 (3 displaced + 5 child omitted)", parent.ChangedFiles.Omitted)
	}
	if parent.SourceContext == nil || !parent.SourceContext.Truncated {
		t.Fatalf("merged overflow did not truncate SourceContext: %+v", parent.SourceContext)
	}

	// Verify prefix + WalkSpilledChangedFiles yields all 4096 + 8 = 4104 entries in exact effect order without loss.
	walked := append([]string(nil), parent.ChangedFiles.Paths...)
	if err := parent.WalkSpilledChangedFiles(func(absPath string) error {
		walked = append(walked, absPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkSpilledChangedFiles: %v", err)
	}
	if len(walked) != tools.MaxChangedFiles+8 {
		t.Fatalf("prefix + spilled yielded %d entries, want %d", len(walked), tools.MaxChangedFiles+8)
	}
	if walked[0] != "/ws/first.go" || walked[2] != "/ws/third.go" || walked[len(walked)-1] != fmt.Sprintf("/ws/wide/%d.go", tools.MaxChangedFiles+4) {
		t.Fatalf("changed files order mismatch: first=%q third=%q last=%q", walked[0], walked[2], walked[len(walked)-1])
	}
}

func TestTakeCommittedDrainsOnlyCommittedEffects(t *testing.T) {
	out := filledOut(t)
	taken := out.TakeCommitted()
	left, moved := reflect.ValueOf(out).Elem(), reflect.ValueOf(taken).Elem()
	for name, rule := range invocationOutRules {
		stayed, went := !left.FieldByName(name).IsZero(), !moved.FieldByName(name).IsZero()
		if want := rule == committedEffect; went != want || stayed == want {
			t.Errorf("%s: taken = %v, left behind = %v, committed = %v", name, went, stayed, want)
		}
	}
	// A location taken earlier is new to the drained value.
	out.MergeChild(t.Context(), &tools.ToolInvocationOut{SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{sourceTarget("a.go")}}}, tools.MergeStageOK)
	if out.SourceContext == nil || len(out.SourceContext.Locations) != 1 {
		t.Fatalf("a drained value refused a location it no longer holds: %+v", out.SourceContext)
	}
	// Both RecordDeliveries lists move individually and are cleared on the source.
	wantUncredited := []tools.UncreditedRecordRead{{Relation: "messages", EvidenceKind: "recall", Reason: "cut"}}
	wantEmitted := []tools.EmittedRecordPin{{SourceID: "record:messages/m1", Relation: "messages", EvidenceKind: "recall", RecordID: "m1"}}
	if !reflect.DeepEqual(taken.RecordDeliveries.Uncredited, wantUncredited) {
		t.Fatalf("taken RecordDeliveries.Uncredited = %+v, want %+v", taken.RecordDeliveries.Uncredited, wantUncredited)
	}
	if !reflect.DeepEqual(taken.RecordDeliveries.Emitted, wantEmitted) {
		t.Fatalf("taken RecordDeliveries.Emitted = %+v, want %+v", taken.RecordDeliveries.Emitted, wantEmitted)
	}
	if len(out.RecordDeliveries.Uncredited) != 0 || len(out.RecordDeliveries.Emitted) != 0 {
		t.Fatalf("drained out retained RecordDeliveries: %+v", out.RecordDeliveries)
	}
	// ChangedFiles moves exactly once: second take is empty and previously seen paths record anew.
	if !reflect.DeepEqual(taken.ChangedFiles.Paths, []string{"/workspace/a.go"}) || taken.ChangedFiles.Omitted != 1 || !taken.ChangedFiles.Incomplete {
		t.Fatalf("taken ChangedFiles = %+v, want full committed state", taken.ChangedFiles)
	}
	second := out.TakeCommitted()
	if len(second.ChangedFiles.Paths) != 0 || second.ChangedFiles.Omitted != 0 || second.ChangedFiles.Incomplete {
		t.Fatalf("second TakeCommitted unexpectedly carried ChangedFiles: %+v", second.ChangedFiles)
	}
	if len(second.RecordDeliveries.Uncredited) != 0 || len(second.RecordDeliveries.Emitted) != 0 {
		t.Fatalf("second TakeCommitted unexpectedly carried RecordDeliveries: %+v", second.RecordDeliveries)
	}
	out.RecordChangedFile(t.Context(), "/workspace/a.go")
	if !reflect.DeepEqual(out.ChangedFiles.Paths, []string{"/workspace/a.go"}) {
		t.Fatalf("drained value refused re-recorded changed file: %+v", out.ChangedFiles.Paths)
	}
}

// Stage merges, shared writers and a detaching call's take all reach one
// program-level value; every read is recorded exactly once.
func TestConcurrentMergeWriteAndTakeLoseNothing(t *testing.T) {
	const stages = 64
	program := &tools.ToolInvocationOut{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := range stages {
		wg.Add(3)
		go func() {
			defer wg.Done()
			child := &tools.ToolInvocationOut{SourceReads: []agentpresence.Read{{}}}
			program.MergeChild(t.Context(), child, tools.MergeStageOK)
		}()
		go func() {
			defer wg.Done()
			program.WithLock(func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithFeedback(policycode.ToolOutputTruncated, map[string]any{"stage": i}, nil)
			})
			program.AddSourceDelivery(tools.SourceDeliveryTag{Handle: fmt.Sprintf("delivery-%d", i)})
		}()
		go func() {
			defer wg.Done()
			got := len(program.TakeCommitted().SourceReads)
			mu.Lock()
			taken += got
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total := taken + len(program.SourceReads); total != stages {
		t.Fatalf("recorded %d reads across takes and the remainder, want %d", total, stages)
	}
	if got := len(program.Facts.Feedback); got != stages {
		t.Fatalf("recorded %d feedback items, want %d", got, stages)
	}
}

func TestNilOutIgnoresMergesTakesAndWrites(t *testing.T) {
	var out *tools.ToolInvocationOut
	out.MergeChild(t.Context(), filledOut(t), tools.MergeProgram)
	out.WithLock(func(*tools.ToolInvocationOut) { t.Fatal("a nil value ran a write") })
	out.AddSourceDelivery(tools.SourceDeliveryTag{Handle: "delivery"})
	if taken := out.TakeCommitted(); taken == nil || taken.SourceContext != nil {
		t.Fatalf("a nil value yielded %+v", taken)
	}
}

func TestToolInvocationOutAdvancesWork(t *testing.T) {
	yes, no := true, false

	t.Run("nil out advances", func(t *testing.T) {
		var out *tools.ToolInvocationOut
		if !out.AdvancesWork() {
			t.Fatal("nil ToolInvocationOut should advance")
		}
	})

	t.Run("empty out advances", func(t *testing.T) {
		out := &tools.ToolInvocationOut{}
		if !out.AdvancesWork() {
			t.Fatal("empty ToolInvocationOut should advance")
		}
	})

	t.Run("explicit false without other effects does not advance", func(t *testing.T) {
		out := &tools.ToolInvocationOut{Facts: guidance.ToolResultFacts{WorkflowAdvanced: &no}}
		if out.AdvancesWork() {
			t.Fatal("explicit false without other effects should not advance")
		}
	})

	t.Run("explicit true advances", func(t *testing.T) {
		out := &tools.ToolInvocationOut{Facts: guidance.ToolResultFacts{WorkflowAdvanced: &yes}}
		if !out.AdvancesWork() {
			t.Fatal("explicit true should advance")
		}
	})

	t.Run("plan-only row writes with nil WorkflowAdvanced do not advance", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			writes []guidance.RowWrites
			rels   []string
		}{
			{"plan added", []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Changed: 1}}, []string{"plan"}},
			{"plan unchanged", []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Same: 1}}, nil},
			{"plan unmatched", []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op", Unmatched: recordrelations.WriteFormUpdate}}, nil},
			{"plan_checks added", []guidance.RowWrites{{Relation: recordrelations.PlanChecks, Write: "op/0/commit", Changed: 1}}, []string{"plan_checks"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out := &tools.ToolInvocationOut{Facts: guidance.ToolResultFacts{RowWrites: tc.writes}}
				for _, rel := range tc.rels {
					out.RecordWritten(rel)
				}
				if out.AdvancesWork() {
					t.Fatalf("%s: AdvancesWork() = true, want false", tc.name)
				}
			})
		}
	})

	t.Run("plan bookkeeping plus real work effect advances", func(t *testing.T) {
		cases := []struct {
			name  string
			apply func(out *tools.ToolInvocationOut)
		}{
			{"project file changed", func(out *tools.ToolInvocationOut) { out.NoteFilesChanged() }},
			{"overlay promotion", func(out *tools.ToolInvocationOut) { out.AddOverlayPromotion(&api.OverlayPromotion{}) }},
			{"user database changed", func(out *tools.ToolInvocationOut) { out.RecordChangedDatabase("app.db") }},
			{"other relation written", func(out *tools.ToolInvocationOut) { out.RecordWritten(string(recordrelations.SharedFindings)) }},
			{"other relation row write", func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithRowWrites(guidance.RowWrites{Relation: recordrelations.Workers, Write: "op/1/commit", Changed: 1})
			}},
			{"worker started", func(out *tools.ToolInvocationOut) { out.RecordWorkerStart(api.WorkerDispatch{WorkerID: "w1"}) }},
			{"pending landing", func(out *tools.ToolInvocationOut) { out.MarkPendingLanding() }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out := &tools.ToolInvocationOut{
					Facts: guidance.ToolResultFacts{
						WorkflowAdvanced: &no,
						RowWrites:        []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Changed: 1}},
					},
				}
				out.RecordWritten(string(recordrelations.Plan))
				tc.apply(out)
				if !out.AdvancesWork() {
					t.Fatalf("%s: AdvancesWork() = false, want true", tc.name)
				}
			})
		}
	})

	t.Run("plan bookkeeping plus scratch-only file edit does not advance", func(t *testing.T) {
		out := &tools.ToolInvocationOut{
			Facts: guidance.ToolResultFacts{
				WorkflowAdvanced: &no,
				RowWrites:        []guidance.RowWrites{{Relation: recordrelations.Plan, Write: "op/0/commit", Changed: 1}},
			},
		}
		out.RecordWritten(string(recordrelations.Plan))
		// Scratch edits record FileEdits without NoteFilesChanged.
		out.RecordFileEdit(api.FileEditSnapshot{Path: "$scratch/notes.txt"})
		if out.AdvancesWork() {
			t.Fatal("scratch-only edit beside plan bookkeeping should not advance")
		}
	})
}
