package settings

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newTestReviewStore(t *testing.T, globalRules, projectRules []ContentReviewRule) (*ReviewStore, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewReviewStoreAt(filepath.Join(dir, "global-review.yaml"))
	if err != nil {
		t.Fatalf("NewReviewStoreAt: %v", err)
	}
	if len(globalRules) > 0 {
		if err := store.PutGlobal(ReviewConfig{ReviewPaths: globalRules}); err != nil {
			t.Fatalf("PutGlobal: %v", err)
		}
	}
	projectDir := filepath.Join(dir, "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	if len(projectRules) > 0 {
		if err := store.PutProject(projectDir, ReviewConfig{ReviewPaths: projectRules}); err != nil {
			t.Fatalf("PutProject: %v", err)
		}
	}
	return store, projectDir
}

func TestReviewStoreSkipPathDayAndAlwaysPreserveSiblings(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	store, proj := newTestReviewStore(t, nil, []ContentReviewRule{
		{Tool: "write", Path: "src/a.ts"},
		{Tool: "write", Path: "src/b.ts"},
		{Tool: "edit", Path: "lib/**"},
	})
	if err := store.SkipPath(llm.SettingsScopeProject, proj, "write", "src/a.ts", ReviewPathSkipModeDay, now); err != nil {
		t.Fatalf("SkipPath day: %v", err)
	}
	got := store.Get(llm.SettingsScopeProject, proj).ReviewPaths
	if len(got) != 3 {
		t.Fatalf("rules len = %d, want 3: %+v", len(got), got)
	}
	if got[0].DisabledUntil == nil || !got[0].DisabledUntil.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("src/a.ts disabled_until = %v, want %v", got[0].DisabledUntil, now.Add(24*time.Hour))
	}
	if got[1].Path != "src/b.ts" || got[1].DisabledUntil != nil {
		t.Fatalf("sibling src/b.ts altered: %+v", got[1])
	}
	if got[2].Tool != "edit" || got[2].Path != "lib/**" || got[2].DisabledUntil != nil {
		t.Fatalf("unrelated tool rule altered: %+v", got[2])
	}

	if err := store.SkipPath(llm.SettingsScopeProject, proj, "write", "src/a.ts", ReviewPathSkipModeAlways, now); err != nil {
		t.Fatalf("SkipPath always: %v", err)
	}
	after := store.Get(llm.SettingsScopeProject, proj).ReviewPaths
	if len(after) != 2 || after[0].Path != "src/b.ts" || after[1].Tool != "edit" {
		t.Fatalf("after always = %+v, want [src/b.ts, edit:lib/**]", after)
	}
}

// A saved rule for a retired editing operation holds the same change made by
// another tool, and skipping that tool's change pauses it.
func TestReviewRuleForARetiredEditorCoversEveryContentChange(t *testing.T) {
	now := time.Now().UTC()
	store, proj := newTestReviewStore(t, nil, []ContentReviewRule{
		{Tool: "code_rewrite", Path: "src/a.ts"},
		{Tool: "restore_version", Path: "src/b.ts"},
	})
	rules := store.Get(llm.SettingsScopeProject, proj)
	if !rules.MatchesReviewPath("write", "src/a.ts") {
		t.Fatal("a write passed the rule saved for a retired editor")
	}
	if rules.MatchesReviewPath("write", "src/b.ts") {
		t.Fatal("a rule for a current tool held another tool")
	}
	testutil.FailErr(t, "skip", store.SkipPath(llm.SettingsScopeProject, proj, "write", "src/a.ts", ReviewPathSkipModeDay, now))
	if store.Get(llm.SettingsScopeProject, proj).MatchesReviewPath("write", "src/a.ts") {
		t.Fatal("the skipped rule still holds")
	}
}

func TestReviewStoreSkipPathRejectsUnsafeAndInvalidWithoutWrites(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		global  []ContentReviewRule
		project []ContentReviewRule
		tool    string
		path    string
		mode    ReviewPathSkipMode
		wantErr error
	}{
		{
			name:    "different literal file",
			project: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}},
			tool:    "write", path: "src/a.ts ", mode: ReviewPathSkipModeAlways, wantErr: ErrReviewPathSkipUnsafe,
		},
		{
			name:    "overlapping broad glob",
			project: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}, {Tool: "write", Path: "src/**"}},
			tool:    "write", path: "src/a.ts", mode: ReviewPathSkipModeDay, wantErr: ErrReviewPathSkipUnsafe,
		},
		{
			name:    "directory prefix rule",
			project: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}, {Tool: "write", Path: "src"}},
			tool:    "write", path: "src/a.ts", mode: ReviewPathSkipModeAlways, wantErr: ErrReviewPathSkipUnsafe,
		},
		{
			name:    "tool-agnostic rule blocks tool-scoped skip",
			project: []ContentReviewRule{{Tool: "", Path: "src/a.ts"}},
			tool:    "write", path: "src/a.ts", mode: ReviewPathSkipModeDay, wantErr: ErrReviewPathSkipUnsafe,
		},
		{
			name:    "inherited global rule blocks project skip",
			global:  []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}},
			project: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}},
			tool:    "write", path: "src/a.ts", mode: ReviewPathSkipModeAlways, wantErr: ErrReviewPathSkipUnsafe,
		},
		{
			name:    "literal bracket metacharacter path",
			project: []ContentReviewRule{{Tool: "write", Path: "src/a[1].ts"}},
			tool:    "write", path: "src/a[1].ts", mode: ReviewPathSkipModeDay, wantErr: ErrReviewPathSkipInvalid,
		},
		{
			name:    "literal backslash path",
			project: []ContentReviewRule{{Tool: "write", Path: `src\a.ts`}},
			tool:    "write", path: `src\a.ts`, mode: ReviewPathSkipModeDay, wantErr: ErrReviewPathSkipInvalid,
		},
		{
			name:    "parent traversal path",
			project: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}},
			tool:    "write", path: "../outside.ts", mode: ReviewPathSkipModeDay, wantErr: ErrReviewPathSkipInvalid,
		},
		{
			name:    "unsupported mode",
			project: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}},
			tool:    "write", path: "src/a.ts", mode: ReviewPathSkipMode("forever"), wantErr: ErrReviewPathSkipInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, proj := newTestReviewStore(t, tc.global, tc.project)
			reviewFile := projectReviewPath(proj)
			before, err := os.ReadFile(reviewFile)
			if err != nil {
				t.Fatalf("read before: %v", err)
			}
			err = store.SkipPath(llm.SettingsScopeProject, proj, tc.tool, tc.path, tc.mode, now)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("SkipPath err = %v, want %v", err, tc.wantErr)
			}
			after, err := os.ReadFile(reviewFile)
			if err != nil {
				t.Fatalf("read after: %v", err)
			}
			if string(after) != string(before) {
				t.Fatalf("rejected SkipPath mutated review.yaml:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

func TestReviewStoreSkipPathSimultaneousPreservesBothOutcomes(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	store, proj := newTestReviewStore(t, nil, []ContentReviewRule{
		{Tool: "write", Path: "src/a.ts"},
		{Tool: "write", Path: "src/b.ts"},
		{Tool: "write", Path: "src/café.ts"},
	})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = store.SkipPath(llm.SettingsScopeProject, proj, "write", "src/a.ts", ReviewPathSkipModeDay, now)
	}()
	go func() {
		defer wg.Done()
		errs[1] = store.SkipPath(llm.SettingsScopeProject, proj, "write", "src/b.ts", ReviewPathSkipModeAlways, now)
	}()
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent SkipPath[%d]: %v", i, err)
		}
	}
	got := store.Get(llm.SettingsScopeProject, proj).ReviewPaths
	if len(got) != 2 {
		t.Fatalf("rules after simultaneous skips = %+v, want 2 (src/a.ts paused, src/café.ts active)", got)
	}
	if got[0].Path != "src/a.ts" || got[0].DisabledUntil == nil {
		t.Fatalf("src/a.ts = %+v, want paused", got[0])
	}
	if got[1].Path != "src/café.ts" || got[1].DisabledUntil != nil {
		t.Fatalf("src/café.ts = %+v, want active sibling preserved", got[1])
	}
}
