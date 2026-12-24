package adapter_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Costs here: an entry weighs 1000 bytes and the budget is 100000, so 3 entries cost 6000 and 60
// entries cost 120000; a 60000-byte file costs 120000 when it cannot be cloned and nothing when it can.
var ruleBudget = adapter.BudgetFact{Limit: 100_000, EntryCost: 1000, Provisional: true}

func ruleBudgetFor(class adapter.BudgetClass) adapter.BudgetFact {
	fact := ruleBudget
	fact.Class = class
	return fact
}

func writeSizedTree(t *testing.T, entries int, bytes int) string {
	t.Helper()
	root := t.TempDir()
	for i := range entries {
		size := 1
		if i == 0 {
			size = bytes
		}
		testutil.FailErr(t, "write tree", os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d", i)), make([]byte, size), 0o644))
	}
	return root
}

type mountOutcome struct {
	name    string
	reason  adapter.ReasonCode
	refused bool
	absent  bool
}

func ruleMount(outcome mountOutcome, calls *atomic.Int32) adapter.Adapter {
	if outcome.absent {
		return nil
	}
	return adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux, TargetOS: "linux",
		MountProbeFn: func(context.Context, string, string) (adapter.ReasonCode, string, error) {
			calls.Add(1)
			if outcome.reason == adapter.ReasonNone {
				return adapter.ReasonNone, "", nil
			}
			if outcome.refused {
				return outcome.reason, "fixture", adapter.ErrRefused
			}
			return outcome.reason, "fixture", errors.New("fixture")
		},
	})
}

func TestSelectionTableEveryCombination(t *testing.T) {
	mounts := []mountOutcome{
		{name: "mount-works"},
		{name: "mount-refused", reason: adapter.ReasonMountDenied, refused: true},
		{name: "mount-failed", reason: adapter.ReasonMountDenied},
		{name: "mount-confinement-unavailable", reason: adapter.ReasonConfinementUnavailable},
		{name: "mount-transient", reason: adapter.ReasonTransientStartupFailure},
		{name: "no-mount-here", absent: true},
	}
	for _, entries := range []int{3, 60} {
		for _, fileBytes := range []int{10, 60_000} {
			for _, clonable := range []bool{true, false} {
				for _, mount := range mounts {
					name := fmt.Sprintf("entries=%d/bytes=%d/clone=%v/%s", entries, fileBytes, clonable, mount.name)
					t.Run(name, func(t *testing.T) {
						assertSelectionRow(t, entries, fileBytes, clonable, mount)
					})
				}
			}
		}
	}
}

func assertSelectionRow(t *testing.T, entries, fileBytes int, clonable bool, mount mountOutcome) {
	t.Helper()
	var calls atomic.Int32
	sel := adapter.NewSelector("linux", ruleMount(mount, &calls), nil, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = ruleBudgetFor
	source := writeSizedTree(t, entries, fileBytes)
	choice, err := sel.Choose(t.Context(), adapter.ChooseRequest{
		Probe:          adapter.ProbeConfig{RuntimeDir: t.TempDir()},
		Grants:         []adapter.RootGrant{{RootID: "r", SourcePath: source, IsPrimary: true}},
		CloneAvailable: func(context.Context, adapter.RootGrant) (bool, error) { return clonable, nil },
	})

	overBudget := entries == 60 || (fileBytes == 60_000 && !clonable)
	switch {
	case !overBudget:
		testutil.FailErr(t, "Choose", err)
		if choice.Adapter.ID() != adapter.AdapterEagerCopy || choice.Facts.Reason != adapter.SelectionUnderBudget || choice.CopyBudget == nil {
			t.Fatalf("under budget must materialize with the budget enforced: %+v", choice)
		}
		if calls.Load() != 0 {
			t.Fatalf("under budget probed the mount %d times", calls.Load())
		}
	case mount.reason == adapter.ReasonNone && !mount.absent:
		testutil.FailErr(t, "Choose", err)
		if choice.Adapter.ID() != adapter.AdapterFUSELinux || choice.Facts.Reason != adapter.SelectionOverBudgetMounted || choice.CopyBudget != nil {
			t.Fatalf("over budget with a working mount must mount: %+v", choice)
		}
	default:
		wantReason := mount.reason
		if mount.absent {
			wantReason = adapter.ReasonUnsupportedPlatform
		}
		var aErr *adapter.AdapterError
		if !errors.As(err, &aErr) || aErr.ReasonCode != wantReason || choice.Adapter != nil {
			t.Fatalf("an unavailable mount must start no over-limit work: choice=%+v err=%v", choice, err)
		}
		if refused := errors.Is(err, adapter.ErrRefused); refused != (mount.refused || mount.absent) {
			t.Fatalf("refused=%v for %+v: %v", refused, mount, err)
		}
		if want := map[bool]int32{true: 2, false: 1}[mount.reason == adapter.ReasonTransientStartupFailure]; !mount.absent && calls.Load() != want {
			t.Fatalf("only a transient failure is tried again: %d probes, want %d", calls.Load(), want)
		}
		if !choice.Facts.DeclaredCost.Partial {
			t.Fatalf("bounded survey must not be replaced by a full fallback scan: %+v", choice.Facts.DeclaredCost)
		}
	}
}

func TestSelectionFromIndexFactsSurveysNothing(t *testing.T) {
	var calls atomic.Int32
	sel := adapter.NewSelector("linux", ruleMount(mountOutcome{}, &calls), nil, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = ruleBudgetFor
	missing := filepath.Join(t.TempDir(), "never-walked")
	choice, err := sel.Choose(t.Context(), adapter.ChooseRequest{
		Probe:          adapter.ProbeConfig{RuntimeDir: t.TempDir()},
		Grants:         []adapter.RootGrant{{RootID: "r", SourcePath: missing, IsPrimary: true, Estimate: &adapter.SourceIndexEstimate{EstimatedEntries: 100}}},
		CloneAvailable: func(context.Context, adapter.RootGrant) (bool, error) { return true, nil },
	})
	testutil.FailErr(t, "Choose", err)
	if choice.Facts.DeclaredCost.Source != adapter.CostFromIndex || choice.Adapter.ID() != adapter.AdapterFUSELinux {
		t.Fatalf("index facts must decide without a survey: %+v", choice.Facts)
	}
}

func TestSurveyStopsAtTheBudget(t *testing.T) {
	var calls atomic.Int32
	sel := adapter.NewSelector("linux", ruleMount(mountOutcome{}, &calls), nil, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = ruleBudgetFor
	source := writeSizedTree(t, 200, 1)
	choice, err := sel.Choose(t.Context(), adapter.ChooseRequest{
		Probe:          adapter.ProbeConfig{RuntimeDir: t.TempDir()},
		Grants:         []adapter.RootGrant{{RootID: "r", SourcePath: source, IsPrimary: true}},
		CloneAvailable: func(context.Context, adapter.RootGrant) (bool, error) { return true, nil },
	})
	testutil.FailErr(t, "Choose", err)
	// 51 entries cost 102000, the first count past 100000.
	if got := choice.Facts.DeclaredCost; !got.Partial || got.Entries != 51 {
		t.Fatalf("survey should stop at the budget: %+v", got)
	}
}

func TestDiskThatCannotHoldTheResultRefusesWithTheNumber(t *testing.T) {
	var calls atomic.Int32
	sel := adapter.NewSelector("linux", ruleMount(mountOutcome{reason: adapter.ReasonMountDenied}, &calls), nil, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = ruleBudgetFor
	source := writeSizedTree(t, 3, 100)
	testutil.FailErr(t, "subdir", os.Mkdir(filepath.Join(source, "sub"), 0o755))
	_, err := sel.Choose(t.Context(), adapter.ChooseRequest{
		Probe:  adapter.ProbeConfig{RuntimeDir: t.TempDir()},
		Grants: []adapter.RootGrant{{RootID: "r", SourcePath: source, IsPrimary: true}},
		Disk: func() (adapter.DiskSpace, error) {
			return adapter.DiskSpace{Path: "/data", Available: 1000, Known: true}, nil
		},
	})
	var capErr *adapter.WorkspaceCapacityError
	if !errors.As(err, &capErr) || capErr.Available != 1000 || capErr.Required <= capErr.Available {
		t.Fatalf("expected a refusal naming both numbers, got %+v (%v)", capErr, err)
	}
	if len(capErr.SuggestedSubroots) != 1 || capErr.SuggestedSubroots[0] != "r:sub" {
		t.Fatalf("expected a concrete smaller workspace, got %v", capErr.SuggestedSubroots)
	}
}

func TestAStaleEstimateOverrunsAndMovesOnToTheMount(t *testing.T) {
	var calls atomic.Int32
	sel := adapter.NewSelector("linux", ruleMount(mountOutcome{}, &calls), nil, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = ruleBudgetFor
	source := writeSizedTree(t, 60, 1)
	grants := []adapter.RootGrant{{RootID: "r", SourcePath: source, IsPrimary: true, Estimate: &adapter.SourceIndexEstimate{EstimatedEntries: 1}}}
	first, err := sel.Choose(t.Context(), adapter.ChooseRequest{Probe: adapter.ProbeConfig{RuntimeDir: t.TempDir()}, Grants: grants})
	testutil.FailErr(t, "first Choose", err)
	if first.Adapter.ID() != adapter.AdapterEagerCopy {
		t.Fatalf("the estimate says under budget: %+v", first.Facts)
	}

	runtimeDir, target := t.TempDir(), filepath.Join(t.TempDir(), "target")
	sibling := adapter.NewEagerCopyAdapter()
	kept, err := sibling.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: "kept-view", RuntimeDir: runtimeDir, Grants: []adapter.RootGrant{{RootID: "s", SourcePath: writeSizedTree(t, 1, 1), IsPrimary: true}},
	})
	testutil.FailErr(t, "sibling Prepare", err)
	_, err = first.Adapter.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: "overrun-view", RuntimeDir: runtimeDir, Grants: grants, CopyBudget: first.CopyBudget,
		TargetRootDirs: map[string]string{"r": target}, CloneFile: func(src, dst string) (bool, error) {
			raw, err := os.ReadFile(src)
			if err != nil {
				return false, err
			}
			return true, os.WriteFile(dst, raw, 0o600)
		},
	})
	var overrun *adapter.BudgetOverrunError
	if !errors.As(err, &overrun) || overrun.Entries != 51 {
		t.Fatalf("expected the copy to stop at the budget, got %+v (%v)", overrun, err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("the overrun tree remains: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(kept.PrimaryWorkPath, "f000")); statErr != nil {
		t.Fatalf("an overrun touched another view: %v", statErr)
	}

	second, err := sel.Choose(t.Context(), adapter.ChooseRequest{Probe: adapter.ProbeConfig{RuntimeDir: t.TempDir()}, Grants: grants, Overrun: overrun})
	testutil.FailErr(t, "second Choose", err)
	if second.Adapter.ID() != adapter.AdapterFUSELinux || !second.Facts.CopyPassedBudget {
		t.Fatalf("selection must move on to the mount: %+v", second.Facts)
	}
}

// Every class has one fact. Only measured classes drop the provisional mark: APFS clones so far.
func TestRecordedBudgetsAreOneFactPerClass(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "elsewhere"} {
		for _, fs := range []adapter.FilesystemClass{adapter.FilesystemClonable, adapter.FilesystemCopyOnly} {
			fact := adapter.RecordedBudget(adapter.BudgetClass{Platform: platform, Filesystem: fs})
			measured := platform == "darwin" && fs == adapter.FilesystemClonable
			if fact.Limit <= 0 || fact.EntryCost <= 0 || fact.Provisional == measured {
				t.Fatalf("%s/%s: %+v", platform, fs, fact)
			}
		}
	}
}

// A worker created mounted keeps its mount when it is rebuilt, even under the preparation limit, and
// follows the rule when the mount is unavailable.
func TestRebuildKeepsAMountedWorkerMounted(t *testing.T) {
	for _, mount := range []mountOutcome{{reason: adapter.ReasonNone}, {reason: adapter.ReasonFUSEDeviceUnavailable}} {
		var calls atomic.Int32
		sel := adapter.NewSelector("linux", ruleMount(mount, &calls), nil, adapter.NewEagerCopyAdapter())
		sel.BudgetFor = ruleBudgetFor
		choice, err := sel.Choose(t.Context(), adapter.ChooseRequest{
			Probe:          adapter.ProbeConfig{RuntimeDir: t.TempDir()},
			Grants:         []adapter.RootGrant{{RootID: "r", SourcePath: writeSizedTree(t, 2, 10), IsPrimary: true}},
			CloneAvailable: func(context.Context, adapter.RootGrant) (bool, error) { return true, nil },
			KeepMounted:    true,
		})
		testutil.FailErr(t, "Choose", err)
		want, reason := adapter.AdapterFUSELinux, adapter.SelectionKeptMounted
		if mount.reason != adapter.ReasonNone {
			want, reason = adapter.AdapterEagerCopy, adapter.SelectionUnderBudget
		}
		if choice.Adapter.ID() != want || choice.Facts.Reason != reason {
			t.Fatalf("mount %q: chose %s for %s", mount.reason, choice.Adapter.ID(), choice.Facts.Reason)
		}
	}
}

// A step that fails is no refusal, in the enforcer and in the look at a subfolder alike.
func TestOnlyACheckedConditionRefusesASelection(t *testing.T) {
	source := writeSizedTree(t, 60, 10)
	testutil.FailErr(t, "link in a circle", os.Symlink("circle", filepath.Join(source, "circle")))
	works := func() adapter.Adapter { var calls atomic.Int32; return ruleMount(mountOutcome{}, &calls) }
	for name, c := range map[string]struct {
		enforcer adapter.ConfinementEnforcer
		subroot  string
		refused  bool
	}{
		"no enforcer":              {refused: true},
		"enforcer that failed":     {enforcer: failingEnforcer{errors.New("too many open files")}},
		"enforcer that says no":    {enforcer: failingEnforcer{adapter.ErrRefused}, refused: true},
		"subfolder that is gone":   {subroot: "missing", refused: true},
		"subfolder that is a file": {subroot: "f001", refused: true},
		"subfolder not read":       {subroot: "circle/inner"},
	} {
		t.Run(name, func(t *testing.T) {
			sel := adapter.NewSelector("linux", works(), nil, adapter.NewEagerCopyAdapter())
			sel.BudgetFor, sel.RequireConfinement, sel.Confinement = ruleBudgetFor, true, c.enforcer
			grant := adapter.RootGrant{RootID: "r", SourcePath: source, Subroot: c.subroot, IsPrimary: true}
			var err error
			if c.subroot != "" {
				_, err = adapter.ValidateWorkspaceSelection([]adapter.RootGrant{grant}, adapter.WorkspaceSelection{})
			} else {
				_, err = sel.Choose(t.Context(), adapter.ChooseRequest{
					Probe: adapter.ProbeConfig{RuntimeDir: t.TempDir()}, Grants: []adapter.RootGrant{grant},
				})
			}
			if err == nil || errors.Is(err, adapter.ErrRefused) != c.refused {
				t.Fatalf("refused want %v: %v", c.refused, err)
			}
		})
	}
}

type failingEnforcer struct{ err error }

func (e failingEnforcer) Available(context.Context, adapter.ProbeConfig) error    { return e.err }
func (e failingEnforcer) VerifyView(context.Context, *adapter.PreparedView) error { return e.err }
