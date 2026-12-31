package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

var forcedGCTree = map[string]string{
	"lycaon/pkg/testcorpus/corpus.go":            "package testcorpus\n\nfunc Load() {}\n",
	"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport \"testing\"\n\nfunc TestClean(t *testing.T) {}\n",
}

// Explicit runtime.GC and runtime/debug.FreeOSMemory are banned in ordinary
// contract suites and their shared analysis helpers, including aliased and dot
// imports, while shadowed locals, unrelated same-named methods, and genuine
// collector-behavior tests outside contract suites remain allowed.
func TestContractSuitesAvoidForcedGC(t *testing.T) {
	t.Parallel()
	gcRule := invariantstest.Rule(t, forbiddencalls.Family, "contract-suites-avoid-forced-gc")
	for name, tc := range map[string]struct {
		overrides map[string]string
		want      invariantstest.Outcome
		wantFile  string
		wantLine  int
		wantKey   string
	}{
		"clean contract suite": {want: invariantstest.Passes},
		"seeded runtime.GC in contract test": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport (\n\t\"runtime\"\n\t\"testing\"\n)\n\nfunc TestSeeded(t *testing.T) {\n\truntime.GC()\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/sample/sample_test.go",
			wantLine: 9,
			wantKey:  "TestSeeded",
		},
		"aliased runtime import in shared helper": {
			overrides: map[string]string{
				"lycaon/pkg/testcorpus/corpus.go": "package testcorpus\n\nimport rt \"runtime\"\n\nfunc Load() { rt.GC() }\n",
			},
			want:     invariantstest.Violates,
			wantFile: "pkg/testcorpus/corpus.go",
			wantLine: 5,
			wantKey:  "Load",
		},
		"debug.FreeOSMemory in contract helper": {
			overrides: map[string]string{
				"lycaon/test/contract/internal/helper/helper.go": "package helper\n\nimport \"runtime/debug\"\n\nfunc Scavenge() { debug.FreeOSMemory() }\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/internal/helper/helper.go",
			wantLine: 5,
			wantKey:  "Scavenge",
		},
		"aliased debug.FreeOSMemory in contract test": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport dbg \"runtime/debug\"\n\nfunc helper() { dbg.FreeOSMemory() }\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/sample/sample_test.go",
			wantLine: 5,
			wantKey:  "helper",
		},
		"dot-imported runtime.GC": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport . \"runtime\"\n\nfunc helper() { GC() }\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/sample/sample_test.go",
			wantLine: 5,
			wantKey:  "helper",
		},
		"local GC function shadowing dot-imported runtime": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport . \"runtime\"\n\nfunc helper() {\n\t_ = GOOS\n\tGC := func() {}\n\tGC()\n}\n",
			},
			want: invariantstest.Passes,
		},
		"dot-imported runtime.GC outside inner shadow block": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport . \"runtime\"\n\nfunc helper() {\n\t{\n\t\tGC := func() {}\n\t\tGC()\n\t}\n\tGC()\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/sample/sample_test.go",
			wantLine: 10,
			wantKey:  "helper",
		},
		"if-initializer shadows runtime import only inside if and genuine call after is caught": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport \"runtime\"\n\ntype localGC struct{}\n\nfunc (localGC) GC() {}\n\nfunc helper() {\n\tif runtime := (localGC{}); true {\n\t\truntime.GC()\n\t}\n\truntime.GC()\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/sample/sample_test.go",
			wantLine: 13,
			wantKey:  "helper",
		},
		"if-initializer shadows dot-imported GC only inside if and genuine call after is caught": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport . \"runtime\"\n\nfunc helper() {\n\tif GC := func() {}; true {\n\t\tGC()\n\t}\n\tGC()\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/sample/sample_test.go",
			wantLine: 9,
			wantKey:  "helper",
		},
		"shadowed runtime and debug identifiers": {
			overrides: map[string]string{
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport (\n\t\"runtime\"\n\t\"runtime/debug\"\n)\n\ntype localGC struct{}\n\nfunc (localGC) GC()           {}\nfunc (localGC) FreeOSMemory() {}\n\nfunc realUse() string {\n\t_, _ = runtime.GOOS, debug.SetMemoryLimit\n\treturn runtime.GOOS\n}\n\nfunc shadowed(runtime localGC) {\n\tdebug := localGC{}\n\truntime.GC()\n\tdebug.FreeOSMemory()\n}\n",
			},
			want: invariantstest.Passes,
		},
		"unrelated same-named methods and packages": {
			overrides: map[string]string{
				"lycaon/internal/other/other.go":             "package other\n\nfunc GC() {}\nfunc FreeOSMemory() {}\n",
				"lycaon/test/contract/sample/sample_test.go": "package sample\n\nimport \"github.com/lycaon/lycaon/internal/other\"\n\ntype local struct{}\n\nfunc (local) GC() {}\nfunc (local) FreeOSMemory() {}\n\nfunc helper(x local) {\n\tx.GC()\n\tx.FreeOSMemory()\n\tother.GC()\n\tother.FreeOSMemory()\n}\n",
			},
			want: invariantstest.Passes,
		},
		"permitted collector-behavior and profiling tests outside contract suites": {
			overrides: map[string]string{
				"lycaon/test/wiring/host_release_test.go":           "package wiring\n\nimport \"runtime\"\n\nfunc release() { runtime.GC() }\n",
				"lycaon/test/scanstress/leak_test.go":               "package scanstress\n\nimport \"runtime\"\n\nfunc checkLeak() { runtime.GC() }\n",
				"lycaon/internal/testutil/resourceguard/guard.go":   "package resourceguard\n\nimport \"runtime/debug\"\n\nfunc Check() { debug.FreeOSMemory() }\n",
				"lycaon/internal/sourcecatalog/index_bench_test.go": "package sourcecatalog\n\nimport \"runtime\"\n\nfunc bench() { runtime.GC() }\n",
			},
			want: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(forcedGCTree, tc.overrides)), gcRule)
			invariantstest.Expect(t, res, tc.want, 1)
			if tc.wantFile != "" {
				col := res.Violations[0].Column
				if col <= 0 {
					t.Fatalf("expected non-zero column for %s:%d", tc.wantFile, tc.wantLine)
				}
				invariantstest.ExpectSite(t, res.Violations, "lycaon/"+tc.wantFile, tc.wantLine, col, invariants.ID{Call: "check", Finding: "violation", Key: tc.wantFile + ":" + tc.wantKey})
			}
		})
	}
}

var onceMemoTree = map[string]string{
	"lycaon/test/contract/invariants/corpus.go": "package invariants\n\nimport \"sync\"\n\ntype onceValue[T any] struct {\n\tonce  sync.Once\n\tvalue T\n\terr   error\n}\n\nfunc (o *onceValue[T]) get(load func() (T, error)) (T, error) {\n\to.once.Do(func() { o.value, o.err = load() })\n\treturn o.value, o.err\n}\n\ntype Corpus struct {\n\ttyped onceValue[*Program]\n}\n\ntype Program struct{}\n",
	"lycaon/pkg/testcorpus/corpus.go":           "package testcorpus\n\nimport \"sync\"\n\ntype cacheEntry struct {\n\tonce   sync.Once\n\tcorpus *Corpus\n\terr    error\n}\n\ntype Corpus struct{}\n",
	"lycaon/pkg/testcorpus/go.go":               "package testcorpus\n\nimport \"sync\"\n\ntype goCacheEntry struct {\n\tonce   sync.Once\n\tcorpus *GoCorpus\n\terr    error\n}\n\ntype GoCorpus struct{}\n",
}

// Pure once-initialized analysis memos must not be overwritten outside once.Do,
// even if a function attempts an unguarded sync.Once reassignment; renamed
// fields, distinct result types, caller-local releases, mutex-coordinated
// resettable caches, and unrelated sync.Once uses are all handled accurately.
func TestSharedOnceMemoOwnership(t *testing.T) {
	t.Parallel()
	memoRule := invariantstest.Rule(t, forbiddencalls.Family, "shared-once-memo-results-stay-immutable")
	for name, tc := range map[string]struct {
		overrides map[string]string
		want      invariantstest.Outcome
		wantFile  string
		wantLine  int
		wantKey   string
	}{
		"clean memos": {want: invariantstest.Passes},
		"seeded write to nested onceValue field outside once.Do": {
			overrides: map[string]string{
				"lycaon/test/contract/invariants/release.go": "package invariants\n\nfunc (c *Corpus) Release() {\n\tc.typed.value = nil\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/invariants/release.go",
			wantLine: 4,
			wantKey:  "(*Corpus).Release",
		},
		"seeded write to direct onceValue field in clear method": {
			overrides: map[string]string{
				"lycaon/test/contract/invariants/clear.go": "package invariants\n\nfunc (o *onceValue[T]) Clear() {\n\tvar zero T\n\to.value = zero\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/invariants/clear.go",
			wantLine: 5,
			wantKey:  "(*onceValue).Clear",
		},
		"unguarded sync.Once reset in branch does not exempt write": {
			overrides: map[string]string{
				"lycaon/test/contract/invariants/unsafe_reset.go": "package invariants\n\nimport \"sync\"\n\nfunc (o *onceValue[T]) UnsafeReset(cond bool) {\n\tif cond {\n\t\to.once = sync.Once{}\n\t}\n\tvar zero T\n\to.value = zero\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/invariants/unsafe_reset.go",
			wantLine: 10,
			wantKey:  "(*onceValue).UnsafeReset",
		},
		"renamed fields and distinct result type with aliased sync import": {
			overrides: map[string]string{
				"lycaon/test/contract/internal/cache/memo.go": "package cache\n\nimport s \"sync\"\n\ntype Index struct{}\n\ntype indexMemo struct {\n\tinitOnce s.Once\n\tsnapshot *Index\n}\n\nfunc (m *indexMemo) Get() *Index {\n\tm.initOnce.Do(func() { m.snapshot = &Index{} })\n\treturn m.snapshot\n}\n\nfunc (m *indexMemo) Drop() {\n\tm.snapshot = nil\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/internal/cache/memo.go",
			wantLine: 18,
			wantKey:  "(*indexMemo).Drop",
		},
		"distinct receiver written inside another instance once.Do": {
			overrides: map[string]string{
				"lycaon/test/contract/internal/cache/distinct.go": "package cache\n\nimport \"sync\"\n\ntype Index struct{}\n\ntype indexMemo struct {\n\tinitOnce sync.Once\n\tsnapshot *Index\n}\n\nfunc (first *indexMemo) Corrupt(second *indexMemo) {\n\tfirst.initOnce.Do(func() {\n\t\tfirst.snapshot = &Index{}\n\t\tsecond.snapshot = nil\n\t})\n}\n",
			},
			want:     invariantstest.Violates,
			wantFile: "test/contract/internal/cache/distinct.go",
			wantLine: 15,
			wantKey:  "(*indexMemo).Corrupt",
		},
		"legitimate caller-local release": {
			overrides: map[string]string{
				"lycaon/test/contract/internal/cache/local.go": "package cache\n\nimport \"sync\"\n\ntype Index struct{}\n\ntype indexMemo struct {\n\tinitOnce sync.Once\n\tsnapshot *Index\n}\n\nfunc (m *indexMemo) Get() *Index {\n\tm.initOnce.Do(func() { m.snapshot = &Index{} })\n\treturn m.snapshot\n}\n\nfunc consume(m *indexMemo) {\n\tsnap := m.Get()\n\t_ = snap\n\tsnap = nil\n}\n",
			},
			want: invariantstest.Passes,
		},
		"independently resettable cache coordinated by mutex": {
			overrides: map[string]string{
				"lycaon/test/contract/internal/cache/resettable.go": "package cache\n\nimport \"sync\"\n\ntype Index struct{}\n\ntype resettableMemo struct {\n\tmu       sync.Mutex\n\tready    bool\n\tsnapshot *Index\n}\n\nfunc (m *resettableMemo) Get() *Index {\n\tm.mu.Lock()\n\tdefer m.mu.Unlock()\n\tif !m.ready {\n\t\tm.snapshot = &Index{}\n\t\tm.ready = true\n\t}\n\treturn m.snapshot\n}\n\nfunc (m *resettableMemo) Reset() {\n\tm.mu.Lock()\n\tdefer m.mu.Unlock()\n\tm.ready = false\n\tm.snapshot = nil\n}\n",
			},
			want: invariantstest.Passes,
		},
		"unrelated sync.Once synchronization": {
			overrides: map[string]string{
				"lycaon/test/contract/internal/cache/notify.go": "package cache\n\nimport \"sync\"\n\ntype notifier struct {\n\tonce  sync.Once\n\tch    chan struct{}\n\tcount int\n}\n\nfunc (n *notifier) Notify() { n.once.Do(func() { close(n.ch) }) }\nfunc (n *notifier) Bump()   { n.count++ }\n",
			},
			want: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(onceMemoTree, tc.overrides)), memoRule)
			invariantstest.Expect(t, res, tc.want, 1)
			if tc.wantFile != "" {
				col := res.Violations[0].Column
				if col <= 0 {
					t.Fatalf("expected non-zero column for %s:%d", tc.wantFile, tc.wantLine)
				}
				invariantstest.ExpectSite(t, res.Violations, "lycaon/"+tc.wantFile, tc.wantLine, col, invariants.ID{Call: "check", Finding: "violation", Key: tc.wantFile + ":" + tc.wantKey})
			}
		})
	}
}
