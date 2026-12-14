package fzfhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fzf "github.com/junegunn/fzf/src"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func drainReader(r io.Reader) <-chan string {
	ch := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		ch <- string(b)
	}()
	return ch
}

func TestFzfHostInteractiveSelectionMultiResizeCancel(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()

	t.Run("single select with query and resize", func(t *testing.T) {
		p, err := StartSession(context.Background(), SessionConfig{
			Argv:    []string{"fzf"},
			Cwd:     dir,
			WinSize: lycexec.WinSize{Cols: 80, Rows: 24},
			Input:   strings.NewReader("alpha.go\nbeta.go\ncrossbar.go\n"),
		})
		testutil.FailErr(t, "start session", err)
		outCh := drainReader(p)

		testutil.FailErr(t, "resize", p.Resize(lycexec.WinSize{Cols: 100, Rows: 30}))
		_, err = p.Write([]byte("crsbr\r"))
		testutil.FailErr(t, "write query and enter", err)

		testutil.FailErr(t, "wait", p.Wait())
		out := <-outCh
		if !strings.Contains(out, "crossbar.go\n") {
			t.Fatalf("expected accepted crossbar.go in output, got %q", out)
		}
		if _, err := os.Stat(p.TempDir()); !os.IsNotExist(err) {
			t.Fatalf("expected temp dir cleaned up after exit, stat err=%v", err)
		}
	})

	t.Run("multi select with tab and down", func(t *testing.T) {
		p, err := StartSession(context.Background(), SessionConfig{
			Argv:    []string{"fzf", "--multi"},
			Cwd:     dir,
			WinSize: lycexec.WinSize{Cols: 80, Rows: 24},
			Input:   strings.NewReader("one\ntwo\nthree\n"),
		})
		testutil.FailErr(t, "start multi session", err)
		outCh := drainReader(p)

		// Tab selects "one" and moves down to "two"; Tab selects "two"; Enter accepts both.
		_, err = p.Write([]byte("\t\t\r"))
		testutil.FailErr(t, "write multi select", err)

		testutil.FailErr(t, "wait multi", p.Wait())
		out := <-outCh
		if !strings.Contains(out, "one\ntwo\n") {
			t.Fatalf("expected multi-selected items 'one\\ntwo\\n', got %q", out)
		}
	})

	t.Run("cancel via Esc and Stop settles 130", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			cancel func(*NativePTY)
		}{
			{name: "esc", cancel: func(p *NativePTY) { _, _ = p.Write([]byte{0x1b}) }},
			{name: "ctrl-c", cancel: func(p *NativePTY) { _, _ = p.Write([]byte{0x03}) }},
			{name: "close", cancel: func(p *NativePTY) { _ = p.Close() }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, err := StartSession(context.Background(), SessionConfig{
					Argv:    []string{"fzf"},
					Cwd:     dir,
					WinSize: lycexec.WinSize{Cols: 80, Rows: 24},
					Input:   strings.NewReader("alpha\nbeta\n"),
				})
				testutil.FailErr(t, "start cancel session", err)
				outCh := drainReader(p)
				tc.cancel(p)
				err = p.Wait()
				<-outCh
				var exitErr *ExitCodeError
				if !errors.As(err, &exitErr) || exitErr.Code != 130 {
					t.Fatalf("cancel %s wait err = %v, want ExitCodeError(130)", tc.name, err)
				}
			})
		}
	})
}

func TestFzfHostBindActionsAllowedAndDenied(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()

	auth := NewDefaultAuthorizer(PolicyConfig{
		AllowedRoot:     dir,
		AllowExec:       true,
		AllowedCommands: []string{"mock-preview", "mock-reload", "mock-transform", "mock-exec"},
		DeniedCommands:  []string{"forbidden-cmd"},
	})

	var executed []string
	var tempFileSeen string
	var mu sync.Mutex
	var refusals []string

	execFn := func(_ context.Context, kind string, command string, env map[string]string) ([]byte, []byte, int, error) {
		mu.Lock()
		executed = append(executed, kind+":"+command)
		mu.Unlock()
		switch {
		case strings.HasPrefix(command, "mock-preview"):
			return []byte("PREVIEW:" + env["FZF_QUERY"]), nil, 0, nil
		case strings.HasPrefix(command, "mock-reload"):
			return []byte("reloaded-a\nreloaded-b\n"), nil, 0, nil
		case strings.HasPrefix(command, "mock-transform"):
			return []byte("transformed-query"), nil, 0, nil
		case strings.HasPrefix(command, "mock-exec"):
			fields := strings.Fields(command)
			if len(fields) > 1 {
				path := strings.Trim(fields[1], "'")
				mu.Lock()
				tempFileSeen = path
				mu.Unlock()
				if _, err := os.Stat(path); err != nil {
					return nil, []byte(err.Error()), 1, err
				}
			}
			return []byte("ok"), nil, 0, nil
		default:
			return nil, nil, 1, errors.New("unexpected command: " + command)
		}
	}

	p, err := StartSession(context.Background(), SessionConfig{
		Argv: []string{
			"fzf", "--multi",
			"--preview", "mock-preview {}",
			"--bind", "ctrl-r:reload-sync(mock-reload)",
			"--bind", "ctrl-t:transform-query(mock-transform)",
			"--bind", "ctrl-x:execute-silent(mock-exec {+f})",
			"--bind", "ctrl-a:select-all",
			"--bind", "ctrl-b:execute-silent(forbidden-cmd {})",
			"--bind", "ctrl-p:trigger(ctrl-a)",
		},
		Cwd:         dir,
		WinSize:     lycexec.WinSize{Cols: 80, Rows: 24},
		Input:       strings.NewReader("init-one\ninit-two\n"),
		Authorizer:  auth,
		ExecCommand: execFn,
		OnRefusal: func(kind, reason string, err error) {
			mu.Lock()
			refusals = append(refusals, kind+":"+reason)
			mu.Unlock()
		},
	})
	testutil.FailErr(t, "start bind session", err)
	outCh := drainReader(p)

	// Trigger reload-sync (Ctrl-R), transform-query (Ctrl-T), select-all via trigger (Ctrl-P),
	// execute-silent with {+f} temp file (Ctrl-X), and denied command (Ctrl-B).
	_, err = p.Write([]byte{0x12, 0x14, 0x10, 0x18, 0x02})
	testutil.FailErr(t, "write bind keys", err)

	state := p.Session().State()
	if state["query"] != "transformed-query" {
		t.Fatalf("query after transform-query = %v, want transformed-query", state["query"])
	}
	if state["total"] != 2 {
		t.Fatalf("total after reload-sync = %v, want 2", state["total"])
	}

	// Verify temp file created for {+f} was cleaned up immediately after execute-silent.
	mu.Lock()
	seenTemp := tempFileSeen
	refusalCopy := append([]string(nil), refusals...)
	mu.Unlock()
	if seenTemp == "" {
		t.Fatalf("expected {+f} temp file to be passed to mock-exec")
	}
	if _, statErr := os.Stat(seenTemp); !os.IsNotExist(statErr) {
		t.Fatalf("expected {+f} temp file %q to be cleaned up, stat err=%v", seenTemp, statErr)
	}
	if len(refusalCopy) == 0 || !strings.Contains(strings.Join(refusalCopy, ","), "execute:exec_denied") {
		t.Fatalf("expected denied ctrl-b command refusal, got %v", refusalCopy)
	}

	// Revoke exec mid-session and verify subsequent reload-sync is refused.
	auth.Update(func(cfg *PolicyConfig) { cfg.AllowExec = false })
	_, _ = p.Write([]byte{0x12}) // Ctrl-R again -> now refused!
	mu.Lock()
	refusalAfterRevoke := strings.Join(refusals, ",")
	mu.Unlock()
	if !strings.Contains(refusalAfterRevoke, "reload:exec_denied") {
		t.Fatalf("expected reload refusal after mid-session revocation, got %s", refusalAfterRevoke)
	}

	_ = p.Close()
	<-outCh
	if _, err := os.Stat(p.TempDir()); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir removed on Close, stat err=%v", err)
	}
}

func TestFzfHostEffectsHistoryClipboardAndPopup(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("FZF_API_KEY", "ambient-secret-must-be-ignored")
	dir := t.TempDir()

	t.Run("history admitted in-root and refused out-of-root", func(t *testing.T) {
		histPath := filepath.Join(dir, "fzf.history")
		testutil.FailErr(t, "seed history", os.WriteFile(histPath, []byte("older-query\n"), 0o600))

		// Out-of-root history path refused before touching disk.
		_, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--history", "/etc/passwd"},
			Cwd:  dir,
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot:       dir,
				AllowHistoryRead:  true,
				AllowHistoryWrite: true,
			}),
			Input: strings.NewReader("a\nb\n"),
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != "FZF_HISTORY_REFUSED" {
			t.Fatalf("out-of-root history err = %v, want FZF_HISTORY_REFUSED", err)
		}

		// In-root history reads and appends on accept.
		p, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--history", "fzf.history"},
			Cwd:  dir,
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot:       dir,
				AllowHistoryRead:  true,
				AllowHistoryWrite: true,
			}),
			Input: strings.NewReader("alpha\nbeta\n"),
		})
		testutil.FailErr(t, "start history session", err)
		outCh := drainReader(p)
		_, err = p.Write([]byte("alp\r"))
		testutil.FailErr(t, "accept query", err)
		testutil.FailErr(t, "wait history", p.Wait())
		<-outCh

		data, err := os.ReadFile(histPath)
		testutil.FailErr(t, "read updated history", err)
		if !strings.Contains(string(data), "older-query\nalp\n") {
			t.Fatalf("updated history = %q, want older-query and alp", string(data))
		}
	})

	t.Run("clipboard helper refused without clipboard grant", func(t *testing.T) {
		auth := NewDefaultAuthorizer(PolicyConfig{
			AllowedRoot:    dir,
			AllowExec:      true,
			AllowClipboard: false,
		})
		var refused atomic.Bool
		p, err := StartSession(context.Background(), SessionConfig{
			Argv:       []string{"fzf", "--bind", "ctrl-y:execute-silent(pbcopy {})"},
			Cwd:        dir,
			Input:      strings.NewReader("secret-item\n"),
			Authorizer: auth,
			ExecCommand: func(context.Context, string, string, map[string]string) ([]byte, []byte, int, error) {
				t.Fatal("pbcopy must not execute without clipboard grant")
				return nil, nil, 0, nil
			},
			OnRefusal: func(kind, reason string, err error) {
				if strings.Contains(err.Error(), "FZF_CLIPBOARD_REFUSED") {
					refused.Store(true)
				}
			},
		})
		testutil.FailErr(t, "start clipboard session", err)
		outCh := drainReader(p)
		_, _ = p.Write([]byte{0x19}) // Ctrl-Y
		if !refused.Load() {
			t.Fatal("expected FZF_CLIPBOARD_REFUSED on pbcopy without clipboard grant")
		}
		_ = p.Close()
		<-outCh
	})

	t.Run("popup refused without grant and reports missing tmux when granted", func(t *testing.T) {
		_, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--tmux"},
			Cwd:  dir,
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot: dir,
				AllowPopup:  false,
			}),
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != "FZF_POPUP_REFUSED" {
			t.Fatalf("denied --tmux err = %v, want FZF_POPUP_REFUSED", err)
		}

		_, err = StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--tmux"},
			Cwd:  dir,
			Env:  map[string]string{"PATH": ""},
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot: dir,
				AllowPopup:  true,
			}),
		})
		if err == nil || !strings.Contains(err.Error(), "tmux") {
			t.Fatalf("missing tmux helper err = %v, want missing tmux diagnostic", err)
		}
	})
}

func TestFzfHostEffectsListenAuthAndRevocation(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("FZF_API_KEY", "ambient-secret-must-be-ignored")
	dir := t.TempDir()

	t.Run("listener denied, admitted, auth-checked, revoked, and cleaned up", func(t *testing.T) {
		// Denied listener refuses before opening any socket.
		_, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--listen", "localhost:0"},
			Cwd:  dir,
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot: dir,
				AllowListen: false,
			}),
			Input: strings.NewReader("a\nb\n"),
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != "FZF_LISTEN_REFUSED" {
			t.Fatalf("denied --listen err = %v, want FZF_LISTEN_REFUSED", err)
		}

		// Remote listen without FZF_API_KEY in invocation env refuses (ignoring ambient env!).
		_, err = StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--listen", "0.0.0.0:0"},
			Cwd:  dir,
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot:       dir,
				AllowListen:       true,
				AllowRemoteListen: true,
			}),
			Input: strings.NewReader("a\nb\n"),
		})
		if err == nil || !strings.Contains(err.Error(), "FZF_API_KEY") {
			t.Fatalf("remote listen without invocation FZF_API_KEY err = %v, want FZF_API_KEY error", err)
		}

		// Admitted --listen-unsafe with API key and dynamic revocation.
		auth := NewDefaultAuthorizer(PolicyConfig{
			AllowedRoot:       dir,
			AllowListen:       true,
			AllowListenUnsafe: true,
			AllowExec:         true,
		})
		p, err := StartSession(context.Background(), SessionConfig{
			Argv:       []string{"fzf", "--listen-unsafe", "localhost:0"},
			Cwd:        dir,
			Env:        map[string]string{"FZF_API_KEY": "session-key-123"},
			Input:      strings.NewReader("alpha\nbeta\n"),
			Authorizer: auth,
			ExecCommand: func(_ context.Context, _ string, _ string, _ map[string]string) ([]byte, []byte, int, error) {
				return []byte("from-listener\n"), nil, 0, nil
			},
		})
		testutil.FailErr(t, "start listener session", err)
		outCh := drainReader(p)
		addr := p.Session().ListenAddr()
		if addr == "" {
			t.Fatal("expected non-empty bound listener address")
		}

		client := &http.Client{Timeout: 2 * time.Second}
		// Missing API key -> 401.
		resp, err := client.Get("http://" + addr + "/")
		testutil.FailErr(t, "unauthenticated GET", err)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET status = %d, want 401", resp.StatusCode)
		}

		// Valid API key -> 200 JSON state.
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
		req.Header.Set("x-api-key", "session-key-123")
		resp, err = client.Do(req)
		testutil.FailErr(t, "authenticated GET", err)
		var state map[string]any
		testutil.FailErr(t, "decode state", json.NewDecoder(resp.Body).Decode(&state))
		_ = resp.Body.Close()
		if state["total"] != float64(2) {
			t.Fatalf("listener state total = %v, want 2", state["total"])
		}

		// Admitted POST reload(...) succeeds.
		postReq, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/", bytes.NewBufferString("reload(echo hi)"))
		postReq.Header.Set("x-api-key", "session-key-123")
		resp, err = client.Do(postReq)
		testutil.FailErr(t, "admitted POST reload", err)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("admitted POST reload status = %d, want 200", resp.StatusCode)
		}

		// Revoke exec mid-session -> subsequent POST reload(...) returns 403!
		auth.Update(func(cfg *PolicyConfig) { cfg.AllowExec = false })
		postReq2, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/", bytes.NewBufferString("reload(echo blocked)"))
		postReq2.Header.Set("x-api-key", "session-key-123")
		resp, err = client.Do(postReq2)
		testutil.FailErr(t, "revoked POST reload", err)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("revoked POST reload status = %d, want 403", resp.StatusCode)
		}

		// Close session -> listener socket must close cleanly with zero leak.
		testutil.FailErr(t, "close listener session", p.Close())
		<-outCh
		if conn, dialErr := net.DialTimeout("tcp", addr, 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			t.Fatalf("listener %s still accepting connections after Close", addr)
		}
	})
}

func TestFzfHostOptionFileRevisionAndAmbientIsolation(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("FZF_DEFAULT_OPTS", "--prompt 'AMBIENT>'")
	t.Setenv("FZF_DEFAULT_COMMAND", "echo ambient-should-never-run")
	dir := t.TempDir()

	optPath := filepath.Join(dir, "opts.txt")
	testutil.FailErr(t, "write opts file", os.WriteFile(optPath, []byte("--prompt 'BOUND> '"), 0o600))

	p, err := StartSession(context.Background(), SessionConfig{
		Argv:  []string{"fzf"},
		Cwd:   dir,
		Env:   map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts.txt"},
		Input: strings.NewReader("one\ntwo\n"),
	})
	testutil.FailErr(t, "start with opts file", err)
	outCh := drainReader(p)
	if got := p.Session().State()["prompt"]; got != "BOUND> " {
		t.Fatalf("prompt = %q, want %q (ambient FZF_DEFAULT_OPTS must be ignored)", got, "BOUND> ")
	}
	_ = p.Close()
	<-outCh

	// Revision mismatch refuses before dispatch.
	_, err = StartSession(context.Background(), SessionConfig{
		Argv:           []string{"fzf"},
		Cwd:            dir,
		Env:            map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts.txt"},
		ExpectedOptRev: "0000000000000000000000000000000000000000000000000000000000000000",
		Input:          strings.NewReader("one\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "revision changed") {
		t.Fatalf("expected revision mismatch error, got %v", err)
	}
}

func TestFzfHostConcurrentFilterProgressWhileInteractiveHeld(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()

	// Hold an interactive fzf session open.
	held, err := StartSession(context.Background(), SessionConfig{
		Argv:    []string{"fzf"},
		Cwd:     dir,
		WinSize: lycexec.WinSize{Cols: 80, Rows: 24},
		Input:   strings.NewReader("alpha.go\nbeta.go\ngamma.go\n"),
	})
	testutil.FailErr(t, "start held interactive fzf", err)
	outCh := drainReader(held)
	defer func() {
		_ = held.Close()
		<-outCh
	}()

	// Run 8 concurrent pure filter invocations across schemes while interactive session is open.
	var wg sync.WaitGroup
	schemes := []string{"default", "path", "history"}
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			scheme := schemes[idx%len(schemes)]
			opts, parseErr := fzf.ParseHostOptions([]string{"--scheme=" + scheme, "-f", "crsbr"}, map[string]string{}, nil, false)
			if parseErr != nil {
				t.Errorf("worker %d parse: %v", idx, parseErr)
				return
			}
			matcher, matchErr := fzf.NewHostMatcher(opts, *opts.Filter)
			if matchErr != nil {
				t.Errorf("worker %d matcher: %v", idx, matchErr)
				return
			}
			slab := fzf.NewHostSlab()
			res := matcher.Match([]byte("internal/crossbar/search.go"), 0, slab, nil)
			if !res.Matched || res.Output != "internal/crossbar/search.go" {
				t.Errorf("worker %d unexpected match result: %+v", idx, res)
			}
		}(i)
	}
	// Interleave interactive input while filters run.
	_, err = held.Write([]byte("bet"))
	testutil.FailErr(t, "write while filters run", err)
	wg.Wait()

	if held.Session().State()["query"] != "bet" {
		t.Fatalf("held interactive query = %v, want bet", held.Session().State()["query"])
	}
}

func TestFzfHostAcceptPayloadByteFraming(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()
	const input = "pkg/alpha.go\npkg/beta.go\n"

	cases := []struct {
		name     string
		argv     []string
		keys     string
		wantCode int
		wantOut  []byte
	}{
		{
			name:     "default_no_expect",
			argv:     []string{"fzf"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("pkg/alpha.go\n"),
		},
		{
			name:     "no_expect_after_expect",
			argv:     []string{"fzf", "--expect=ctrl-x", "--no-expect"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("pkg/alpha.go\n"),
		},
		{
			name:     "expect_configured_key_pressed",
			argv:     []string{"fzf", "--expect=ctrl-x"},
			keys:     "alpha\x18",
			wantCode: 0,
			wantOut:  []byte("ctrl-x\npkg/alpha.go\n"),
		},
		{
			name:     "expect_ordinary_enter_empty_key_record",
			argv:     []string{"fzf", "--expect=ctrl-x"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("\npkg/alpha.go\n"),
		},
		{
			name:     "print_query_without_expect",
			argv:     []string{"fzf", "--print-query"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("alpha\npkg/alpha.go\n"),
		},
		{
			name:     "print_query_with_expect_key",
			argv:     []string{"fzf", "--print-query", "--expect=ctrl-x"},
			keys:     "alpha\x18",
			wantCode: 0,
			wantOut:  []byte("alpha\nctrl-x\npkg/alpha.go\n"),
		},
		{
			name:     "print_query_with_expect_enter",
			argv:     []string{"fzf", "--print-query", "--expect=ctrl-x"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("alpha\n\npkg/alpha.go\n"),
		},
		{
			name:     "print0_single_default",
			argv:     []string{"fzf", "--print0"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("pkg/alpha.go\x00"),
		},
		{
			name:     "print0_multi",
			argv:     []string{"fzf", "--multi", "--print0"},
			keys:     "\t\t\r",
			wantCode: 0,
			wantOut:  []byte("pkg/alpha.go\x00pkg/beta.go\x00"),
		},
		{
			name:     "print0_print_query_and_expect",
			argv:     []string{"fzf", "--print0", "--print-query", "--expect=ctrl-x"},
			keys:     "alpha\x18",
			wantCode: 0,
			wantOut:  []byte("alpha\x00ctrl-x\x00pkg/alpha.go\x00"),
		},
		{
			name:     "print0_expect_ordinary_enter",
			argv:     []string{"fzf", "--print0", "--expect=ctrl-x"},
			keys:     "alpha\r",
			wantCode: 0,
			wantOut:  []byte("\x00pkg/alpha.go\x00"),
		},
		{
			name:     "cancel_esc_empty_payload",
			argv:     []string{"fzf"},
			keys:     "\x1b",
			wantCode: 130,
			wantOut:  nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pty, err := StartSession(context.Background(), SessionConfig{
				Argv:    tc.argv,
				Cwd:     dir,
				WinSize: lycexec.WinSize{Cols: 80, Rows: 24},
				Input:   strings.NewReader(input),
			})
			testutil.FailErr(t, "StartSession", err)
			displayCh := drainReader(pty)

			_, err = pty.Write([]byte(tc.keys))
			testutil.FailErr(t, "Write keys", err)

			waitErr := pty.Wait()
			drained := []byte(<-displayCh)
			if len(drained) == 0 {
				t.Fatalf("expected non-empty drained PTY stream")
			}

			gotCode := 0
			if waitErr != nil {
				var ec *ExitCodeError
				if !errors.As(waitErr, &ec) {
					t.Fatalf("Wait() unexpected error = %v", waitErr)
				}
				gotCode = ec.Code
			}
			if gotCode != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (err=%v)", gotCode, tc.wantCode, waitErr)
			}

			const frameSep = "\x1b[2J\x1b[H"
			idx := bytes.LastIndex(drained, []byte(frameSep))
			if idx < 0 {
				t.Fatalf("drained stream missing frame boundary %q: %q", frameSep, string(drained))
			}
			lastFrame := drained[idx+len(frameSep):]
			if tc.wantCode == 0 {
				wantSettlement := append([]byte(frameSep), tc.wantOut...)
				if !bytes.HasSuffix(drained, wantSettlement) {
					t.Fatalf("drained stream suffix mismatch:\n got last frame = %x (%q)\nwant payload    = %x (%q)",
						lastFrame, string(lastFrame), tc.wantOut, string(tc.wantOut))
				}
				if !bytes.Equal(lastFrame, tc.wantOut) {
					t.Fatalf("settlement payload bytes = %x (%q), want %x (%q)",
						lastFrame, string(lastFrame), tc.wantOut, string(tc.wantOut))
				}
			} else {
				// Cancel must emit no settlement frame: the last frame remains a rendered TUI screen.
				if !bytes.HasPrefix(lastFrame, []byte("> ")) || !bytes.HasSuffix(lastFrame, []byte("\x1b[1;3H")) {
					t.Fatalf("cancel emitted unexpected final frame (expected rendered TUI, no settlement): %x (%q)",
						lastFrame, string(lastFrame))
				}
			}
		})
	}
}
