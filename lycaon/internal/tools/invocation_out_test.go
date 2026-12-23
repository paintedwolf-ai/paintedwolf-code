package tools_test

import (
	"fmt"
	"go/types"
	"reflect"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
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
)

// Every exported field of ToolInvocationOut has exactly one merge rule.
var invocationOutRules = map[string]mergeRule{
	"SourceContext":         committedEffect,
	"ChangedFiles":          committedEffect,
	"FileEdits":             committedEffect,
	"FileEditsOmitted":      committedEffect,
	"SourceReads":           committedEffect,
	"SourceDeliveries":      committedEffect,
	"Listener":              committedEffect,
	"ExternalAccess":        committedEffect,
	"Facts":                 advisoryFact,
	"DisplaySubject":        outerEnvelope,
	"OwnerInvoked":          outerEnvelope,
	"OwnerRef":              outerEnvelope,
	"Dispatch":              outerEnvelope,
	"WorkerReport":          outerEnvelope,
	"Instruction":           outerEnvelope,
	"Completion":            outerEnvelope,
	"OverlayPromotion":      outerEnvelope,
	"Visual":                outerEnvelope,
	"Skill":                 outerEnvelope,
	"Process":               outerEnvelope,
	"Verdict":               outerEnvelope,
	"CommandProgram":        outerEnvelope,
	"PythonReceiptID":       outerEnvelope,
	"ProgramRefusal":        outerEnvelope,
	"CommandStarted":        wholeProgramFact,
	"CommandDeliveryReject": wholeProgramFact,
	"SourceRun":             outerEnvelope,
	"RetrievedFrom":         outerEnvelope,
	"KeptResult":            outerEnvelope,
	"CardFacts":             outerEnvelope,
}

func sourceTarget(path string) api.NavigationTarget {
	return api.NavigationTarget{ProjectID: "project", RootID: "root", Path: path, EntryKind: api.NavigationEntryKindFile}
}

// filledOut sets every exported field to a value a merge can observe.
func filledOut(t *testing.T) *tools.ToolInvocationOut {
	t.Helper()
	out := &tools.ToolInvocationOut{}
	value := reflect.ValueOf(out).Elem()
	for _, info := range reflect.VisibleFields(value.Type()) {
		if !info.IsExported() || info.Anonymous {
			continue
		}
		field := value.FieldByIndex(info.Index)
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
	out.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{sourceTarget("a.go")}}
	out.ChangedFiles = tools.ChangedFilesState{Paths: []string{"/workspace/a.go"}, Omitted: 1, Incomplete: true}
	out.SourceDeliveries = []tools.SourceDeliveryTag{{Handle: "delivery-1"}}
	out.Facts = guidance.ToolResultFacts{ProviderErrorCode: "provider"}.WithFeedback(policycode.ToolOutputTruncated, nil, nil)
	out.Facts.Confine.Applied = true
	out.Facts.SourceNav.Reads = []guidance.SourceNavReadWindow{{RootID: "r1", ViewID: "primary", Path: "pkg/a.go", FirstLine: 1, LastLine: 2}}
	out.Facts.SourceNav.AreaReads = []guidance.SourceNavAreaRead{{RootID: "r1", ViewID: "primary", Dir: "pkg"}}
	out.RecordSourceWrite("inv-filled", guidance.SourceNavCommittedWrite{
		RootID: "r1", ViewID: "primary", Path: "pkg/a.go",
		BeforeRevision: "rev1", AfterRevision: "rev2",
		BeforeBytes: []byte("package pkg\n"), AfterBytes: []byte("package pkg\nfunc A() {}\n"),
	})
	return out
}

func TestToolInvocationOutFieldsEachHaveOneMergeRule(t *testing.T) {
	outType := reflect.TypeFor[tools.ToolInvocationOut]()
	exported := map[string]bool{}
	for _, field := range reflect.VisibleFields(outType) {
		if !field.IsExported() || field.Anonymous {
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
						t.Errorf("committed effect %s did not cross", name)
					}
				case outerEnvelope:
					if merged {
						t.Errorf("envelope field %s crossed", name)
					}
				case wholeProgramFact:
					if merged != (scope == tools.MergeProgram) {
						t.Errorf("program fact %s crossed = %v at scope %v", name, merged, scope)
					}
				case advisoryFact:
				}
			}
			facts := parent.Facts
			wantStageAdvice := scope != tools.MergeStageFailed
			if got := len(facts.Feedback) == 1 && facts.Confine.Applied; got != wantStageAdvice {
				t.Errorf("feedback and confinement crossed = %v, want %v: %+v", got, wantStageAdvice, facts)
			}
			wantProgramSourceNav := scope == tools.MergeProgram
			if got := len(facts.SourceNav.Reads) == 1 && len(facts.SourceNav.AreaReads) == 1; got != wantProgramSourceNav {
				t.Errorf("non-write source nav crossed = %v at scope %v, want %v", got, scope, wantProgramSourceNav)
			}
			if got := len(facts.SourceNav.Writes); got != 1 {
				t.Errorf("committed source writes crossed = %d at scope %v, want exactly 1", got, scope)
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
	child.Facts = child.Facts.WithPythonReferencePlaces(place).WithPythonOutsidePaths(outside)
	for _, scope := range []tools.MergeScope{tools.MergeStageOK, tools.MergeStageFailed, tools.MergeProgram} {
		var parent tools.ToolInvocationOut
		parent.MergeChild(t.Context(), child, scope)
		if parent.Facts.PythonOutsidePaths.Empty() || parent.Facts.PythonOutsidePaths.Summary.Attempts != 2 {
			t.Fatalf("scope %v lost PythonOutsidePaths: %+v", scope, parent.Facts.PythonOutsidePaths)
		}
	}
	var parent tools.ToolInvocationOut
	parent.MergeChild(t.Context(), child, tools.MergeStageFailed)
	if !reflect.DeepEqual(parent.Facts.PythonUnresolvedPlaces, []guidance.PythonReferencePlaces{place}) {
		t.Fatal("failed stage lost its published Python place or count")
	}
	if len(parent.Facts.SourceNav.Writes) != 1 {
		t.Fatalf("failed stage lost its committed source write: got %d", len(parent.Facts.SourceNav.Writes))
	}
	if len(parent.Facts.Feedback) != 0 || parent.Facts.Confine.Applied || len(parent.Facts.SourceNav.Reads) != 0 || len(parent.Facts.SourceNav.AreaReads) != 0 || parent.Facts.ProviderErrorCode != "" {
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
	// ChangedFiles moves exactly once: second take is empty and previously seen paths record anew.
	if !reflect.DeepEqual(taken.ChangedFiles.Paths, []string{"/workspace/a.go"}) || taken.ChangedFiles.Omitted != 1 || !taken.ChangedFiles.Incomplete {
		t.Fatalf("taken ChangedFiles = %+v, want full committed state", taken.ChangedFiles)
	}
	second := out.TakeCommitted()
	if len(second.ChangedFiles.Paths) != 0 || second.ChangedFiles.Omitted != 0 || second.ChangedFiles.Incomplete {
		t.Fatalf("second TakeCommitted unexpectedly carried ChangedFiles: %+v", second.ChangedFiles)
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

func TestCommittedStageWriteScopeAndDetachment(t *testing.T) {
	parent := &tools.ToolInvocationOut{}
	parent.Facts.SourceNav.InvocationID = "program"
	child := &tools.ToolInvocationOut{}
	child.Facts.SourceNav.Reads = []guidance.SourceNavReadWindow{{Path: "private.go"}}
	child.Facts.SourceNav.AreaReads = []guidance.SourceNavAreaRead{{Dir: "private"}}
	parent.MergeChild(t.Context(), child, tools.MergeStageFailed)
	if !parent.Facts.SourceNav.Empty() {
		t.Fatal("a rejected stage exported private observations")
	}
	data := []byte("after")
	child.RecordSourceWrite("stage", guidance.SourceNavCommittedWrite{Path: "landed.go", BeforeBytes: []byte{}, AfterBytes: data})
	data[0] = 'x'
	parent.MergeChild(t.Context(), child, tools.MergeStageFailed)
	nav := parent.Facts.SourceNav
	if nav.InvocationID != "program" || len(nav.Writes) != 1 || nav.Writes[0].BeforeBytes == nil || string(nav.Writes[0].AfterBytes) != "after" || len(nav.Reads)+len(nav.AreaReads) != 0 {
		t.Fatalf("stage failure lost a landed write or leaked a private observation: %+v", nav)
	}
	parent.RecordFileEdit(api.FileEditSnapshot{Path: "landed.go", After: "after"})
	taken := parent.TakeCommitted()
	if len(taken.FileEdits) != 1 || !taken.Facts.SourceNav.Empty() || !parent.Facts.SourceNav.Empty() {
		t.Fatal("partial program exposed intermediate advice or dropped a durable edit")
	}
	parent.MergeChild(t.Context(), child, tools.MergeStageOK)
	if !parent.Facts.SourceNav.Empty() || !parent.TakeCommitted().Facts.SourceNav.Empty() {
		t.Fatal("continued program revived incomplete advice")
	}
}

func TestSourceWriteBoundsDiscardTheWholeChain(t *testing.T) {
	for _, size := range []int{1, 128 << 10} {
		for _, scope := range []tools.MergeScope{-1, tools.MergeStageOK, tools.MergeStageFailed, tools.MergeProgram} {
			out := &tools.ToolInvocationOut{}
			capacity := min(api.MaxFileEdits, api.MaxFileEditBytes/size)
			for i := 0; i < capacity+2; i++ {
				target := out
				if scope >= 0 {
					target = &tools.ToolInvocationOut{}
				}
				target.RecordSourceWrite("id", guidance.SourceNavCommittedWrite{Path: "x", AfterBytes: make([]byte, size)})
				if scope >= 0 {
					out.MergeChild(t.Context(), target, scope)
				}
				want := i + 1
				if want > capacity {
					want = 0
				}
				if got := len(out.Facts.SourceNav.Writes); got != want {
					t.Fatalf("size %d scope %v step %d: retained %d want %d", size, scope, i, got, want)
				}
			}
		}
	}
}

func TestMergeScopeEnumClosureAndWriteChainInvariants(t *testing.T) {
	// Enum closure: every MergeScope constant declared in the tools package must be
	// explicitly covered so a future merge seam cannot bypass write ownership rules.
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedTypes}, ".")
	if err != nil {
		t.Fatalf("load tools types: %v", err)
	}
	if len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
		t.Fatalf("load tools package: count=%d errs=%v", len(pkgs), pkgs[0].Errors)
	}
	scope := pkgs[0].Types.Scope()
	named, ok := scope.Lookup("MergeScope").(*types.TypeName)
	if !ok {
		t.Fatal("MergeScope type not found in tools package scope")
	}
	declared := map[string]bool{}
	for _, name := range scope.Names() {
		if c, ok := scope.Lookup(name).(*types.Const); ok && types.Identical(c.Type(), named.Type()) {
			declared[name] = true
		}
	}
	covered := map[string]tools.MergeScope{
		"MergeStageOK":     tools.MergeStageOK,
		"MergeStageFailed": tools.MergeStageFailed,
		"MergeProgram":     tools.MergeProgram,
	}
	for name := range declared {
		if _, ok := covered[name]; !ok {
			t.Fatalf("MergeScope constant %s is not covered by write-ownership invariants", name)
		}
	}
	if len(declared) != len(covered) {
		t.Fatalf("MergeScope enum count = %d, covered = %d", len(declared), len(covered))
	}

	// Order, multiplicity, and repeated transitions (A->B->A->B) across all scopes
	// with same InvocationID and concurrent non-write observations.
	for name, scope := range covered {
		t.Run(name+"/order_and_multiplicity", func(t *testing.T) {
			parent := &tools.ToolInvocationOut{}
			transitions := []struct{ before, after string }{
				{"A", "B"},
				{"B", "A"},
				{"A", "B"},
			}
			for i, tr := range transitions {
				child := &tools.ToolInvocationOut{}
				child.Facts.SourceNav.InvocationID = "inv-same"
				child.Facts.SourceNav.Reads = []guidance.SourceNavReadWindow{{Path: fmt.Sprintf("r%d.go", i), FirstLine: 1, LastLine: 1}}
				child.RecordSourceWrite("inv-same", guidance.SourceNavCommittedWrite{
					RootID: "r1", ViewID: "primary", Path: "pkg/a.go",
					BeforeRevision: tr.before, AfterRevision: tr.after,
					BeforeBytes: []byte(tr.before), AfterBytes: []byte(tr.after),
				})
				parent.MergeChild(t.Context(), child, scope)
			}
			got := parent.Facts.SourceNav.Writes
			if len(got) != len(transitions) {
				t.Fatalf("scope %s: got %d writes, want %d (no double-append or dedup loss)", name, len(got), len(transitions))
			}
			for i, tr := range transitions {
				if string(got[i].BeforeBytes) != tr.before || string(got[i].AfterBytes) != tr.after {
					t.Fatalf("scope %s step %d: got %s->%s, want %s->%s", name, i, got[i].BeforeBytes, got[i].AfterBytes, tr.before, tr.after)
				}
			}
			wantReads := 0
			if scope == tools.MergeProgram {
				wantReads = len(transitions)
			}
			if len(parent.Facts.SourceNav.Reads) != wantReads {
				t.Fatalf("scope %s: got %d reads, want %d", name, len(parent.Facts.SourceNav.Reads), wantReads)
			}
		})

		t.Run(name+"/incomplete_chain_suppression", func(t *testing.T) {
			parent := &tools.ToolInvocationOut{}
			parent.RecordSourceWrite("inv-p", guidance.SourceNavCommittedWrite{
				RootID: "r1", ViewID: "primary", Path: "pkg/a.go",
				BeforeBytes: []byte("a"), AfterBytes: []byte("b"),
			})
			rejected := &tools.ToolInvocationOut{}
			rejected.DiscardSourceWrites()
			parent.MergeChild(t.Context(), rejected, scope)
			if len(parent.Facts.SourceNav.Writes) != 0 {
				t.Fatalf("scope %s: incomplete child failed to discard parent writes", name)
			}
			later := &tools.ToolInvocationOut{}
			later.RecordSourceWrite("inv-later", guidance.SourceNavCommittedWrite{
				RootID: "r1", ViewID: "primary", Path: "pkg/a.go",
				BeforeBytes: []byte("b"), AfterBytes: []byte("c"),
			})
			parent.MergeChild(t.Context(), later, scope)
			if len(parent.Facts.SourceNav.Writes) != 0 {
				t.Fatalf("scope %s: later write revived an incomplete chain", name)
			}
		})
	}

	// Stage 1 succeeds with committed write, stage 2 fails after committing its own write,
	// stage 3 fails before committing (rejected/unpublished): stages 1 and 2 survive, stage 3 adds nothing.
	t.Run("later_failed_stage_committed_vs_unpublished", func(t *testing.T) {
		program := &tools.ToolInvocationOut{}
		s1 := &tools.ToolInvocationOut{}
		s1.RecordSourceWrite("s1", guidance.SourceNavCommittedWrite{Path: "a.go", BeforeBytes: []byte("0"), AfterBytes: []byte("1")})
		program.MergeChild(t.Context(), s1, tools.MergeStageOK)

		s2 := &tools.ToolInvocationOut{}
		s2.RecordSourceWrite("s2", guidance.SourceNavCommittedWrite{Path: "a.go", BeforeBytes: []byte("1"), AfterBytes: []byte("2")})
		program.MergeChild(t.Context(), s2, tools.MergeStageFailed)

		s3Rejected := &tools.ToolInvocationOut{}
		program.MergeChild(t.Context(), s3Rejected, tools.MergeStageFailed)

		if len(program.Facts.SourceNav.Writes) != 2 {
			t.Fatalf("got %d committed writes, want 2: %+v", len(program.Facts.SourceNav.Writes), program.Facts.SourceNav.Writes)
		}
		if string(program.Facts.SourceNav.Writes[0].AfterBytes) != "1" || string(program.Facts.SourceNav.Writes[1].AfterBytes) != "2" {
			t.Fatalf("unexpected committed write sequence: %+v", program.Facts.SourceNav.Writes)
		}
	})
}
