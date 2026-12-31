package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCompileReadFilterFreezesEffectiveProfile(t *testing.T) {
	root := t.TempDir()
	boundary := testBoundary(t)
	lookups := 0
	boundary.SetProfileSource(func(_ context.Context, sessionID string) []ToolProfile {
		lookups++
		if sessionID != "session-1" {
			return nil
		}
		return []ToolProfile{{
			ID: "implement", Tools: map[string]bool{"read": true}, ReadGlobs: []string{"src/**", `pages/\[id\]/*.tsx`},
		}}
	})
	ctx := WithSessionID(context.Background(), "session-1")
	filter, err := boundary.CompileReadFilter(ctx, root, "implement")
	testutil.FailErr(t, "compile read filter", err)
	testutil.FailErr(t, "remove root", os.RemoveAll(root))
	for range 10_000 {
		if !filter("src/main.go", false) {
			t.Fatal("compiled filter rejected an in-scope path")
		}
		if filter("docs/readme.md", false) {
			t.Fatal("compiled filter allowed an out-of-scope path")
		}
	}
	if !filter("src", true) {
		t.Fatal("compiled filter pruned a directory that contains in-scope descendants")
	}
	if !filter("pages/[id]", true) || !filter("pages/[id]/view.tsx", false) {
		t.Fatal("compiled filter pruned a directory named by an escaped pattern")
	}
	if filter("docs", true) {
		t.Fatal("compiled filter allowed an unrelated directory")
	}
	if filter("../escape.txt", false) {
		t.Fatal("compiled filter allowed a path escape")
	}
	if !filter("src/cache.db", false) {
		t.Fatal("compiled filter rejected an in-scope database")
	}
	if lookups != 1 {
		t.Fatalf("profile source lookups = %d, want one for the full projection", lookups)
	}
}

func TestToolProfileSnapshotPinsEveryPathCheck(t *testing.T) {
	root := t.TempDir()
	boundary := testBoundary(t)
	lookups := 0
	boundary.SetProfileSource(func(_ context.Context, sessionID string) []ToolProfile {
		lookups++
		return []ToolProfile{{ID: "implement", ReadGlobs: []string{"src/**"}}}
	})
	ctx := WithSessionID(context.Background(), "session-1")
	ctx, err := boundary.WithToolProfileSnapshot(ctx, "implement")
	testutil.FailErr(t, "snapshot tool profile", err)
	for range 10_000 {
		testutil.FailErr(t, "check pinned read scope", boundary.AssertReadScope(ctx, root, "src/main.go", "implement"))
	}
	if lookups != 1 {
		t.Fatalf("profile source lookups = %d, want one for the invocation", lookups)
	}
}

func TestCompiledReadScopeKeyTracksEffectivePolicy(t *testing.T) {
	root := t.TempDir()
	boundary := testBoundary(t)
	profile := ToolProfile{ID: "implement", ReadGlobs: []string{"src/**"}}
	boundary.SetProfileSource(func(context.Context, string) []ToolProfile { return []ToolProfile{profile} })
	ctx := WithSessionID(context.Background(), "session-1")
	first, err := boundary.CompileReadScope(ctx, root, "implement")
	testutil.FailErr(t, "compile first scope", err)
	profile.ReadGlobs = []string{"docs/**"}
	second, err := boundary.CompileReadScope(ctx, root, "implement")
	testutil.FailErr(t, "compile second scope", err)
	if first.Key == second.Key {
		t.Fatal("different effective policies shared a read-scope cache key")
	}
}

// Overlay restrictions must agree at the directory, file, descriptor and
// mutation boundaries. An absent declaration is the only unrestricted case.
func TestEffectiveScopeTokensAcrossBoundaries(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"self", "job"} {
		t.Run(name, func(t *testing.T) {
			b := testBoundary(t)
			profile := ToolProfile{ID: "implement"}
			b.SetProfileSource(func(_ context.Context, session string) []ToolProfile {
				if session == "worker" {
					return []ToolProfile{profile}
				}
				return nil
			})
			base, err := b.CompileReadScope(WithSessionID(t.Context(), "host"), root, profile.ID)
			testutil.FailErr(t, "base", err)
			pattern := "work/{" + name + "}/**"
			for _, tc := range []struct {
				name, token string
				rules       []string
				own, public bool
			}{
				{"absent", "", nil, true, true},
				{"valid", "alice", []string{pattern}, true, false},
				{"missing", "", []string{pattern}, false, false},
				{"invalid", "../", []string{pattern}, false, false},
				{"wildcard", "*", []string{pattern}, false, false},
				{"mixed", "..", []string{pattern, "public/**"}, false, true},
				{"combined", "alice", []string{pattern, "public/**"}, true, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					profile.ReadGlobs, profile.WriteGlobs = tc.rules, tc.rules
					tokens := ScopeTokens{Self: tc.token, Job: tc.token}
					ctx := WithScopeTokens(WithSessionID(t.Context(), "worker"), tokens)
					frozen, err := b.WithToolProfileSnapshot(ctx, profile.ID)
					testutil.FailErr(t, "freeze", err)
					for _, call := range []context.Context{ctx, frozen} {
						if b.ReadScopeRestricted(call, profile.ID) != (len(tc.rules) > 0) {
							t.Error("consumer misclassified the active restrictions")
						}
						scope, err := b.CompileReadScope(call, root, profile.ID)
						testutil.FailErr(t, "compile", err)
						if scope.Restricted != (len(tc.rules) > 0) {
							t.Errorf("scope.Restricted = %v, want %v", scope.Restricted, len(tc.rules) > 0)
						}
						if (scope.Key == base.Key) != (len(tc.rules) == 0) {
							t.Error("restriction identity drift")
						}
						for _, entry := range []struct {
							dir     string
							allowed bool
						}{{"work/alice", tc.own}, {"work/bob", len(tc.rules) == 0}, {"public", tc.public}} {
							path := entry.dir + "/file.go"
							if scope.Filter(path, false) != entry.allowed || scope.Filter(entry.dir, true) != entry.allowed {
								t.Errorf("filter for %s, want %v", path, entry.allowed)
							}
							for _, check := range []struct {
								kind ScopeKind
								err  error
							}{
								{ScopeRead, b.AssertReadScope(call, root, path, profile.ID)},
								{ScopeRead, b.AssertReadGlobs(call, path, profile.ID)},
								{ScopeWrite, b.AssertWriteScope(call, root, path, profile.ID)},
							} {
								if entry.allowed {
									testutil.FailErr(t, "permitted "+path, check.err)
									continue
								}
								var denial *ScopeError
								if !errors.As(check.err, &denial) || denial.Kind != check.kind || denial.Path != path || denial.Profile != profile.ID {
									t.Errorf("scope %v failed to deny %q: %v", check.kind, path, check.err)
								}
							}
						}
					}
				})
			}
		})
	}
}

type reconcileWrites struct {
	file  string
	calls int
}

func (r *reconcileWrites) Allowed(sessionID, path string) bool {
	r.calls++
	return sessionID == "session" && path == r.file
}

func TestCoordinatorScopeRequiresIndependentTurnPin(t *testing.T) {
	root := t.TempDir()
	profile := ToolProfile{ID: "coordinator", WriteGlobs: []string{"work/{self}/**", "work/{job}/**"}, MergeReconcileWrites: true}
	b := NewBoundary(Config{ProjectRootRequired: true}, []ToolProfile{profile})
	for _, tc := range []struct {
		name               string
		tokens             ScopeTokens
		pin                string
		allowed, reconcile bool
	}{
		{"valid self", ScopeTokens{Self: "alice", Job: ".."}, "merge/**", true, true},
		{"valid job", ScopeTokens{Self: "*", Job: "alice"}, "merge/**", true, true},
		{"invalid rules", ScopeTokens{Self: "*", Job: ".."}, "merge/**", false, false},
		{"narrow pin", ScopeTokens{Self: "alice"}, "work/**", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &reconcileWrites{file: filepath.Join(root, "merge/file.go")}
			b.SetMergeReconcileAllowlister(r)
			ctx := WithScopeTokens(WithSessionID(t.Context(), "session"), tc.tokens)
			patterns, restricted := b.WriteScopeForProfile(ctx, profile.ID)
			if !restricted || (tc.reconcile && (len(patterns) != 1 || patterns[0] != "work/alice/**")) || (!tc.reconcile && len(patterns) != 0) {
				t.Fatalf("effective scope %v restricted %v", patterns, restricted)
			}
			for _, path := range []string{"work/alice/file.go", "work/bob/file.go"} {
				permit := path == "work/alice/file.go" && tc.reconcile
				if b.AssertReadGlobs(ctx, path, profile.ID) != nil {
					t.Fatal("write scopes restricted unconfigured reads")
				}
				if (b.AssertWriteScope(ctx, root, path, profile.ID) == nil) != permit {
					t.Fatalf("direct path %s, want allowed=%v", path, permit)
				}
			}
			r.calls = 0
			ctx = WithTurnWritePin(ctx, TurnWritePin{RootPath: root, Globs: []string{tc.pin}})
			err := b.AssertWriteScope(ctx, root, "merge/file.go", profile.ID)
			if (err == nil) != tc.allowed || (r.calls == 1) != tc.reconcile {
				t.Fatalf("reconciliation calls %d, result %v", r.calls, err)
			}
		})
	}
}
