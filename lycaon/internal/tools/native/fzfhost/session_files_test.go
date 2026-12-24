package fzfhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func sessionFileAuthority(t *testing.T, dir string) *HostAuthority {
	t.Helper()
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session", ProjectID: "project"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
	}
	paths, err := projectpaths.NewProgramPaths(context.Background(), nil, tc, dir)
	testutil.FailErr(t, "program paths", err)
	return NewHostAuthority(HostAuthorityConfig{ToolContext: tc, Paths: paths, AllowedRoot: dir, Tool: "fzf", WriteHistory: unreachableHistoryDoor(t)})
}

// unreachableHistoryDoor fails the test when a history write reaches the door.
func unreachableHistoryDoor(t *testing.T) HistoryWriter {
	return func(context.Context, tools.ToolContext, HistoryWrite) error {
		t.Error("history write reached the write door")
		return errors.New("unexpected history write")
	}
}

func TestSessionFilesRequirePathOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input")
	testutil.FailErr(t, "seed", os.WriteFile(path, []byte("--prompt=HELLO"), 0o600))
	for _, tc := range []struct {
		name string
		code policycode.Code
		cfg  SessionConfig
	}{
		{"history", policycode.FzfHistoryRefused, SessionConfig{Argv: []string{"fzf", "--history", "input"}, Input: strings.NewReader("a")}},
		{"options", policycode.FzfOptsFileRefused, SessionConfig{Argv: []string{"fzf"}, Env: map[string]string{"FZF_DEFAULT_OPTS_FILE": "input"}, Input: strings.NewReader("a")}},
		{"walker", policycode.FzfWalkerRefused, SessionConfig{Argv: []string{"fzf"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Cwd = dir
			tc.cfg.Authorizer = NewDefaultAuthorizer(PolicyConfig{AllowedRoot: dir, AllowExec: true})
			p, err := StartSession(t.Context(), tc.cfg)
			if p != nil {
				_ = p.Close()
			}
			var refusal *RefusalError
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Reason != "no_path_owner" {
				t.Fatalf("unowned path effect = %v", err)
			}
		})
	}
}

func TestSessionHistoryPreservedOnRefusal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history")
	const original = "retained\n"
	testutil.FailErr(t, "seed", os.WriteFile(path, []byte(original), 0o600))
	for _, tc := range []struct {
		name      string
		configure func(*HostAuthority)
	}{
		{"read-budget", func(a *HostAuthority) { a.cfg.MaxHistoryBytes = 2 }},
		{"write-budget", func(a *HostAuthority) { a.cfg.MaxHistoryBytes = int64(len(original)) }},
		{"read-only", func(a *HostAuthority) { a.cfg.ToolContext.Source.ReadOnly = true }},
		{"revoked", func(a *HostAuthority) {
			a.cfg.Launch.CurrentAuthority = func(context.Context) error { return os.ErrPermission }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := sessionFileAuthority(t, dir)
			tc.configure(auth)
			if err := auth.AppendHistoryLine(t.Context(), "history", "new", 2); err == nil {
				t.Fatal("unexpected history write")
			}
			got, err := os.ReadFile(path)
			testutil.FailErr(t, "check original", err)
			if string(got) != original {
				t.Fatalf("history became %q", got)
			}
		})
	}
}

func TestSessionWalkerHeldPaths(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "write visible", os.WriteFile(filepath.Join(dir, "visible"), []byte("v"), 0o600))
	testutil.FailErr(t, "write protected", os.WriteFile(filepath.Join(dir, ".env"), []byte("secret"), 0o600))
	testutil.FailErr(t, "write symlink", os.Symlink("visible", filepath.Join(dir, "alias")))
	auth := sessionFileAuthority(t, dir)
	opts := fzf.HostWalkerOpts{File: true, Hidden: true}
	got, err := auth.WalkFiles(t.Context(), nil, nil, opts)
	testutil.FailErr(t, "walk", err)
	if !slices.Equal(got, []string{"alias", "visible"}) {
		t.Fatalf("walk = %q", got)
	}
	opts.Follow = true
	got, err = auth.WalkFiles(t.Context(), nil, nil, opts)
	testutil.FailErr(t, "follow", err)
	if !slices.Equal(got, []string{"alias", "visible"}) {
		t.Fatalf("walk with follow = %q", got)
	}
	auth.cfg.MaxWalkerEntries = 1
	if _, err := auth.WalkFiles(t.Context(), nil, nil, opts); err == nil {
		t.Fatal("entry limit not enforced")
	}
}

func TestListenerLiteralState(t *testing.T) {
	const value = "ä<&>\x00\n\"\\"
	state := map[string]any{"query": value}
	handler := (&hostListener{}).handler(hostListenerConfig{OnState: func() map[string]any { return state }}, func(context.Context) error { return nil })
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	body := response.Body.String()
	var got map[string]string
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(body), &got))
	if got["query"] != value || !strings.Contains(body, "<&>") || !strings.HasSuffix(body, "\n") || strings.Count(body, "\n") != 1 {
		t.Fatalf("literal response %q", body)
	}
	state["query"] = make(chan struct{})
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("invalid state status %d", response.Code)
	}
}

func TestSessionWalkerDirectoryLinks(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "a/.hidden", "a/deep", "a/deep/skip", "b", "c"} {
		testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(dir, name), 0o700))
	}
	for _, name := range []string{"a/.hidden/no", "a/deep/skip/no", "b/ok", "c/yes", ".env"} {
		testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, name), []byte("content"), 0o600))
	}
	for name, target := range map[string]string{
		"a/self": ".", "a/parent": "..", "a/loop": "loop", "a/to-b": "../b", "a/to-c": "../c", "a/deep/back": "..", "a/nested-b": "../b", "a/credential": "../.env", "a/outside": t.TempDir(), "a/dangling": "missing", "c/back": "../a", "a/deep/skip2": "../deep/skip",
	} {
		testutil.FailErr(t, "symlink", os.Symlink(target, filepath.Join(dir, name)))
	}
	auth := sessionFileAuthority(t, dir)
	roots := []string{"a", "b"}
	opts := fzf.HostWalkerOpts{File: true, Dir: true, Follow: true}
	got, err := auth.WalkFiles(t.Context(), roots, []string{"deep/skip", "skip2"}, opts)
	testutil.FailErr(t, "walk links", err)
	want := []string{"a/deep/", "a/to-c/", "a/to-c/yes", "b/ok"}
	if !slices.Equal(got, want) {
		t.Fatalf("with links: %q, want %q", got, want)
	}
	opts.Follow = false
	got, err = auth.WalkFiles(t.Context(), roots, []string{"deep/skip", "skip2"}, opts)
	testutil.FailErr(t, "no directory links", err)
	if !slices.Equal(got, []string{"a/deep/", "b/ok"}) {
		t.Fatalf("no links: %q", got)
	}
	opts.Follow = true
	testutil.FailErr(t, "unlink", os.Remove(filepath.Join(dir, "a/to-c")))
	testutil.FailErr(t, "replace", os.Symlink(t.TempDir(), filepath.Join(dir, "a/to-c")))
	got, err = auth.WalkFiles(t.Context(), roots, []string{"deep/skip", "skip2"}, opts)
	testutil.FailErr(t, "after substitution", err)
	if !slices.Equal(got, []string{"a/deep/", "b/ok"}) {
		t.Fatalf("replaced link: %q", got)
	}
}

func TestSessionWalkerWorkIsBoundedBeforeFiltering(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		testutil.FailErr(t, "root", os.Mkdir(filepath.Join(dir, name), 0o700))
		for _, entry := range []string{".hidden", ".env"} {
			testutil.FailErr(t, "entry", os.WriteFile(filepath.Join(dir, name, entry), nil, 0o600))
		}
	}
	auth := sessionFileAuthority(t, dir)
	auth.cfg.MaxWalkerEntries = 3
	opts := fzf.HostWalkerOpts{File: true}
	for _, roots := range [][]string{{"a", "b"}, {"a", "a"}} {
		var refusal *RefusalError
		got, err := auth.WalkFiles(t.Context(), roots, nil, opts)
		if !errors.As(err, &refusal) || refusal.Reason != "entry_budget_exceeded" || got != nil {
			t.Fatalf("%q: %q, %v", roots, got, err)
		}
	}
}

func TestSessionWalkerAliasesRespectTargetPolicy(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"from", "ignored", ".hidden"} {
		testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(dir, name), 0o700))
	}
	for _, name := range []string{"ignored/file", ".hidden/file"} {
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	for name, target := range map[string]string{"hidden": "../.hidden", "filtered": "../ignored", "file": "../ignored/file", "nested": "../.hidden/file"} {
		testutil.FailErr(t, "symlink", os.Symlink(target, filepath.Join(dir, "from", name)))
	}
	auth := sessionFileAuthority(t, dir)
	opts := fzf.HostWalkerOpts{File: true, Dir: true, Follow: true}
	got, err := auth.WalkFiles(t.Context(), []string{"from"}, []string{"ignored"}, opts)
	testutil.FailErr(t, "walk", err)
	if len(got) != 0 {
		t.Fatalf("alias policy bypass: %q", got)
	}
	opts.Hidden = true
	got, err = auth.WalkFiles(t.Context(), []string{"from"}, []string{"ignored"}, opts)
	testutil.FailErr(t, "walk hidden", err)
	if !slices.Equal(got, []string{"from/hidden/", "from/hidden/file", "from/nested"}) {
		t.Fatalf("hidden admission: %q", got)
	}
}

func TestSessionWalkerAliasCannotExtendReadScope(t *testing.T) {
	dir := t.TempDir()
	cwd := filepath.Join(dir, "allowed")
	testutil.FailErr(t, "mkdir", os.Mkdir(cwd, 0o700))
	for _, path := range []string{"allowed/visible", "private"} {
		testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, path), nil, 0o600))
	}
	testutil.FailErr(t, "symlink", os.Symlink("../private", filepath.Join(cwd, "looks-public")))
	tc := sessionFileAuthority(t, dir).cfg.ToolContext
	tc.Identity.Agent = "scoped"
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "scoped", Tools: map[string]bool{"read": true, "command": true}, ReadGlobs: []string{"allowed", "allowed/**"}},
	})
	paths, err := projectpaths.NewProgramPaths(t.Context(), boundary, tc, cwd)
	testutil.FailErr(t, "paths", err)
	auth := NewHostAuthority(HostAuthorityConfig{ToolContext: tc, Paths: paths, AllowedRoot: dir})
	got, err := auth.WalkFiles(t.Context(), nil, nil, fzf.HostWalkerOpts{File: true, Follow: true})
	testutil.FailErr(t, "walk", err)
	if !slices.Equal(got, []string{"visible"}) {
		t.Fatalf("scope bypass: %q", got)
	}
}

func TestSessionFilesCancellationRetainsCleanupFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, err := StartSession(ctx, SessionConfig{Cwd: t.TempDir(), Argv: []string{"fzf"}, Input: strings.NewReader("a\n")})
	testutil.FailErr(t, "session", err)
	original := p.TempDir()
	moved := original + "-moved"
	t.Cleanup(func() { _ = p.Close(); _ = os.RemoveAll(original); _ = os.RemoveAll(moved) })
	path, err := p.temps.Create(ctx, []byte("query"))
	testutil.FailErr(t, "placeholder", err)
	testutil.FailErr(t, "move", os.Rename(original, moved))
	testutil.FailErr(t, "replace", os.Mkdir(original, 0o700))
	testutil.FailErr(t, "occupant", os.WriteFile(path, []byte("outside"), 0o600))
	cancel()
	p.Kill()
	if err := p.Wait(); !errors.Is(err, fseffect.ErrPostcondition) {
		t.Fatalf("wait lost cleanup error: %v", err)
	}
	if err := p.Close(); !errors.Is(err, fseffect.ErrPostcondition) {
		t.Fatalf("close lost cleanup error: %v", err)
	}
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "replacement", err)
	if string(data) != "outside" {
		t.Fatalf("replacement became %q", data)
	}
	entries, err := os.ReadDir(moved)
	testutil.FailErr(t, "original", err)
	if len(entries) != 0 {
		t.Fatalf("leaked private material: %v", entries)
	}
}

func TestSessionFilesConflictingEffectOwners(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name      string
		configure func(*SessionConfig)
	}{
		{"authorizer", func(c *SessionConfig) {
			c.Authorizer = NewDefaultAuthorizer(PolicyConfig{AllowedRoot: dir, AllowExec: true, AllowListen: true, AllowPopup: true, AllowClipboard: true})
		}},
		{"command", func(c *SessionConfig) {
			c.ExecCommand = func(context.Context, string, string, map[string]string) ([]byte, []byte, int, error) {
				panic("untrusted command override reached")
			}
		}},
		{"clipboard", func(c *SessionConfig) {
			c.WriteClipboard = func(context.Context, string) error { panic("untrusted clipboard override reached") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := sessionFileAuthority(t, dir)
			cfg := SessionConfig{Cwd: dir, HostAuthority: auth, Argv: []string{"fzf"}, Env: map[string]string{"FZF_DEFAULT_COMMAND": "printf untrusted"}}
			tc.configure(&cfg)
			p, err := StartSession(t.Context(), cfg)
			if p != nil {
				_ = p.Close()
			}
			var refusal *RefusalError
			if !errors.Is(err, errConflictingEffectOwners) || errors.As(err, &refusal) || p != nil {
				t.Fatalf("conflicting effects unexpectedly accepted: %v", err)
			}
		})
	}
}

func TestHistoryWritesPublishThroughTheDoor(t *testing.T) {
	digest := func(data string) string {
		sum := sha256.Sum256([]byte(data))
		return hex.EncodeToString(sum[:])
	}
	type outcome struct {
		writes  []HistoryWrite
		err     error
		history string
	}
	run := func(t *testing.T, seed string, door func(path string, call int, w HistoryWrite) error, act func(*HostAuthority) error) outcome {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "history")
		if seed != "" {
			testutil.FailErr(t, "seed", os.WriteFile(path, []byte(seed), 0o600))
		}
		auth := sessionFileAuthority(t, dir)
		var got outcome
		auth.cfg.WriteHistory = func(_ context.Context, tc tools.ToolContext, w HistoryWrite) error {
			if tc.Identity.SessionID != "session" || w.Tool != "fzf" || w.Target.ScopeRel != "history" || w.Mode != 0o600 {
				t.Errorf("door received session %q tool %q target %q mode %v", tc.Identity.SessionID, w.Tool, w.Target.ScopeRel, w.Mode)
			}
			got.writes = append(got.writes, w)
			return door(path, len(got.writes), w)
		}
		got.err = act(auth)
		if data, err := os.ReadFile(path); err == nil {
			got.history = string(data)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read history: %v", err)
		}
		return got
	}
	commit := func(path string, _ int, w HistoryWrite) error {
		if err := w.Admit(); err != nil {
			return err
		}
		return os.WriteFile(path, w.Content, w.Mode)
	}
	appendNew := func(auth *HostAuthority) error { return auth.AppendHistoryLine(t.Context(), "history", "new", 2) }

	t.Run("append keeps the newest lines from its base", func(t *testing.T) {
		got := run(t, "older\nold\n", commit, appendNew)
		testutil.FailErr(t, "append", got.err)
		if len(got.writes) != 1 || got.writes[0].BaseSHA256 != digest("older\nold\n") || got.history != "old\nnew\n" {
			t.Fatalf("append = %d writes, history %q", len(got.writes), got.history)
		}
	})
	t.Run("append to a missing file creates it from an absent base", func(t *testing.T) {
		got := run(t, "", commit, appendNew)
		testutil.FailErr(t, "append", got.err)
		if len(got.writes) != 1 || got.writes[0].BaseSHA256 != "" || got.history != "new\n" {
			t.Fatalf("create = %d writes, history %q", len(got.writes), got.history)
		}
	})
	t.Run("append rereads a base another writer moved", func(t *testing.T) {
		got := run(t, "old\n", func(path string, call int, w HistoryWrite) error {
			if call == 1 {
				testutil.FailErr(t, "concurrent writer", os.WriteFile(path, []byte("old\nother\n"), 0o600))
				return ErrHistoryChanged
			}
			return commit(path, call, w)
		}, appendNew)
		testutil.FailErr(t, "append", got.err)
		if len(got.writes) != 2 || got.writes[1].BaseSHA256 != digest("old\nother\n") || got.history != "other\nnew\n" {
			t.Fatalf("reread = %d writes, history %q", len(got.writes), got.history)
		}
	})
	t.Run("append refuses once rereads are exhausted", func(t *testing.T) {
		var receipts []ChildReceipt
		got := run(t, "old\n", func(string, int, HistoryWrite) error { return ErrHistoryChanged }, func(auth *HostAuthority) error {
			err := appendNew(auth)
			receipts = auth.ChildReceipts()
			return err
		})
		var refusal *RefusalError
		if !errors.As(got.err, &refusal) || refusal.Reason != "history_changed" || len(got.writes) != historyWriteAttempts || got.history != "old\n" {
			t.Fatalf("exhausted = %v after %d writes, history %q", got.err, len(got.writes), got.history)
		}
		want := ChildReceipt{Kind: "history", Refused: true, RefusalCode: "FZF_HISTORY_REFUSED", Reason: "history_changed"}
		if !slices.Equal(receipts, []ChildReceipt{want}) {
			t.Fatalf("receipts = %+v", receipts)
		}
	})
	t.Run("commit admission rechecks live authority", func(t *testing.T) {
		var auth *HostAuthority
		got := run(t, "old\n", func(path string, call int, w HistoryWrite) error {
			auth.cfg.Launch.CurrentAuthority = func(context.Context) error { return os.ErrPermission }
			return commit(path, call, w)
		}, func(a *HostAuthority) error {
			auth = a
			return appendNew(a)
		})
		var refusal *RefusalError
		if !errors.As(got.err, &refusal) || refusal.Code != policycode.FzfAuthorityRevoked || got.history != "old\n" {
			t.Fatalf("revoked commit = %v, history %q", got.err, got.history)
		}
	})
	t.Run("ensure creates a missing file empty", func(t *testing.T) {
		var created bool
		got := run(t, "", commit, func(auth *HostAuthority) (err error) {
			created, err = auth.EnsureHistoryFile(t.Context(), "history")
			return err
		})
		testutil.FailErr(t, "ensure", got.err)
		if !created || len(got.writes) != 1 || got.writes[0].BaseSHA256 != "" || len(got.writes[0].Content) != 0 {
			t.Fatalf("ensure = created %v after %d writes", created, len(got.writes))
		}
	})
	t.Run("ensure leaves an occupant that wins the race", func(t *testing.T) {
		var created bool
		got := run(t, "", func(path string, _ int, _ HistoryWrite) error {
			testutil.FailErr(t, "occupant", os.WriteFile(path, []byte("occupant\n"), 0o600))
			return ErrHistoryChanged
		}, func(auth *HostAuthority) (err error) {
			created, err = auth.EnsureHistoryFile(t.Context(), "history")
			return err
		})
		testutil.FailErr(t, "ensure", got.err)
		if created || got.history != "occupant\n" {
			t.Fatalf("raced ensure = created %v, history %q", created, got.history)
		}
	})
}

func TestHistoryWritesRefuseWithoutTheDoor(t *testing.T) {
	dir := t.TempDir()
	auth := sessionFileAuthority(t, dir)
	auth.cfg.WriteHistory = nil
	for name, write := range map[string]func() error{
		"append": func() error { return auth.AppendHistoryLine(t.Context(), "history", "new", 2) },
		"ensure": func() error { _, err := auth.EnsureHistoryFile(t.Context(), "history"); return err },
	} {
		var refusal *RefusalError
		if err := write(); !errors.As(err, &refusal) || refusal.Reason != "no_write_door" {
			t.Fatalf("%s without door = %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "history")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused history write left a file: %v", err)
	}
}
