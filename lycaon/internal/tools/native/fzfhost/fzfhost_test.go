package fzfhost

import (
	"bufio"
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

	fzf "github.com/junegunn/fzf/src"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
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
		AllowedRoot: dir,
		AllowExec:   true,
	})

	type refusalRecord struct {
		kind   string
		reason string
		err    error
	}
	var executed []string
	var tempFileSeen string
	var mu sync.Mutex
	var refusals []refusalRecord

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
			refusals = append(refusals, refusalRecord{kind: kind, reason: reason, err: err})
			mu.Unlock()
		},
	})
	testutil.FailErr(t, "start bind session", err)
	outCh := drainReader(p)

	// Trigger reload-sync (Ctrl-R), transform-query (Ctrl-T), select-all via trigger (Ctrl-P),
	// and execute-silent with {+f} temp file (Ctrl-X) while exec is granted.
	_, err = p.Write([]byte{0x12, 0x14, 0x10, 0x18})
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
	executedBeforeRevoke := len(executed)
	refusalsBeforeRevoke := len(refusals)
	mu.Unlock()
	if seenTemp == "" {
		t.Fatalf("expected {+f} temp file to be passed to mock-exec")
	}
	if _, statErr := os.Stat(seenTemp); !os.IsNotExist(statErr) {
		t.Fatalf("expected {+f} temp file %q to be cleaned up, stat err=%v", seenTemp, statErr)
	}
	if refusalsBeforeRevoke != 0 {
		t.Fatalf("unexpected refusals before revocation: %v", refusalsBeforeRevoke)
	}

	// Revoke exec mid-session and verify subsequent execute-silent and reload-sync are refused
	// with structured FZF_EXEC_REFUSED without dispatching to execFn.
	auth.Update(func(cfg *PolicyConfig) { cfg.AllowExec = false })
	_, err = p.Write([]byte{0x02, 0x12}) // Ctrl-B and Ctrl-R -> both refused
	testutil.FailErr(t, "write post-revoke keys", err)

	mu.Lock()
	executedAfterRevoke := append([]string(nil), executed...)
	refusalCopy := append([]refusalRecord(nil), refusals...)
	mu.Unlock()
	if len(executedAfterRevoke) != executedBeforeRevoke {
		t.Fatalf("exec dispatched after revocation: before=%d after=%v", executedBeforeRevoke, executedAfterRevoke)
	}
	var sawExecuteRefusal, sawReloadRefusal bool
	for _, rec := range refusalCopy {
		var ref *RefusalError
		if !errors.As(rec.err, &ref) {
			t.Fatalf("refusal %+v is not *RefusalError", rec)
		}
		if ref.Code != policycode.FzfExecRefused || ref.Reason != "exec_not_granted" {
			t.Fatalf("refusal = %+v, want FZF_EXEC_REFUSED/exec_not_granted", ref)
		}
		switch rec.kind {
		case "execute":
			sawExecuteRefusal = true
		case "reload":
			sawReloadRefusal = true
		}
	}
	if !sawExecuteRefusal || !sawReloadRefusal {
		t.Fatalf("expected structured execute and reload refusals after revoke, got %+v", refusalCopy)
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

	t.Run("history refused out-of-root", func(t *testing.T) {
		_, err := StartSession(context.Background(), SessionConfig{
			Argv:          []string{"fzf", "--history", "/etc/passwd"},
			Cwd:           dir,
			HostAuthority: sessionFileAuthority(t, dir),
			Input:         strings.NewReader("a\nb\n"),
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != policycode.FzfHistoryRefused {
			t.Fatalf("out-of-root history err = %v, want FZF_HISTORY_REFUSED", err)
		}
	})

	t.Run("clipboard write requires explicit grant and sink", func(t *testing.T) {
		auth := NewDefaultAuthorizer(PolicyConfig{
			AllowedRoot:    dir,
			AllowExec:      true,
			AllowClipboard: false,
		})
		var sinkCalls atomic.Int32
		var copied string
		cbs := buildHostCallbacks(context.Background(), dir, nil, nil, SessionConfig{
			WriteClipboard: func(_ context.Context, text string) error {
				sinkCalls.Add(1)
				copied = text
				return nil
			},
		}, nil, auth, nil, lookupInEnvPath)

		err := cbs.WriteClipboard(context.Background(), "secret-item")
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != policycode.FzfClipboardRefused || ref.Effect != "clipboard" || ref.Reason != "clipboard_not_granted" {
			t.Fatalf("ungranted clipboard err = %v, want FZF_CLIPBOARD_REFUSED/clipboard_not_granted", err)
		}
		if sinkCalls.Load() != 0 {
			t.Fatalf("clipboard sink dispatched without grant: calls=%d", sinkCalls.Load())
		}

		// Granted without sink still refuses cleanly.
		auth.Update(func(cfg *PolicyConfig) { cfg.AllowClipboard = true })
		noSinkCbs := buildHostCallbacks(context.Background(), dir, nil, nil, SessionConfig{}, nil, auth, nil, lookupInEnvPath)
		err = noSinkCbs.WriteClipboard(context.Background(), "secret-item")
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfClipboardRefused || ref.Effect != "clipboard" || ref.Reason != "no_clipboard_sink" {
			t.Fatalf("missing clipboard sink err = %v, want FZF_CLIPBOARD_REFUSED/no_clipboard_sink", err)
		}

		// Granted with explicit sink dispatches once.
		testutil.FailErr(t, "granted clipboard write", cbs.WriteClipboard(context.Background(), "copied-item"))
		if sinkCalls.Load() != 1 || copied != "copied-item" {
			t.Fatalf("clipboard sink calls=%d copied=%q, want 1 and %q", sinkCalls.Load(), copied, "copied-item")
		}

		// Revoking grant blocks subsequent writes without dispatching.
		auth.Update(func(cfg *PolicyConfig) { cfg.AllowClipboard = false })
		err = cbs.WriteClipboard(context.Background(), "after-revoke")
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfClipboardRefused || ref.Effect != "clipboard" || ref.Reason != "clipboard_not_granted" {
			t.Fatalf("revoked clipboard err = %v, want FZF_CLIPBOARD_REFUSED/clipboard_not_granted", err)
		}
		if sinkCalls.Load() != 1 {
			t.Fatalf("clipboard sink dispatched after revocation: calls=%d", sinkCalls.Load())
		}
	})

	t.Run("popup refused without grant and reports missing tmux when granted", func(t *testing.T) {
		var popupCalls atomic.Int32
		popupSpy := func(context.Context, string, []string, map[string]string) ([]byte, int, error) {
			popupCalls.Add(1)
			return nil, 0, nil
		}
		_, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--tmux"},
			Cwd:  dir,
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot: dir,
				AllowPopup:  false,
			}),
			popupRunner: popupSpy,
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != policycode.FzfPopupRefused || ref.Effect != "popup" || ref.Reason != "popup_not_granted" {
			t.Fatalf("denied --tmux err = %v, want FZF_POPUP_REFUSED/popup_not_granted", err)
		}

		_, err = StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--tmux"},
			Cwd:  dir,
			Env:  map[string]string{"PATH": ""},
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot: dir,
				AllowPopup:  true,
			}),
			popupRunner: popupSpy,
		})
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfPopupRefused || ref.Effect != "popup" || ref.Reason != "tmux_session_missing" {
			t.Fatalf("missing TMUX env err = %v, want FZF_POPUP_REFUSED/tmux_session_missing", err)
		}

		_, err = StartSession(context.Background(), SessionConfig{
			Argv: []string{"fzf", "--tmux"},
			Cwd:  dir,
			Env:  map[string]string{"PATH": "", "TMUX": "/tmp/tmux-1000/default,1,0"},
			Authorizer: NewDefaultAuthorizer(PolicyConfig{
				AllowedRoot: dir,
				AllowPopup:  true,
			}),
			popupRunner: popupSpy,
		})
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfPopupRefused || ref.Effect != "popup" || ref.Reason != "tmux_helper_missing" {
			t.Fatalf("missing tmux helper err = %v, want FZF_POPUP_REFUSED/tmux_helper_missing", err)
		}
		if popupCalls.Load() != 0 {
			t.Fatalf("popupRunner dispatched on refusal: calls=%d", popupCalls.Load())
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
		if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused {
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
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused || ref.Effect != "listen" || ref.Reason != "api_key_required" {
			t.Fatalf("remote listen without invocation FZF_API_KEY err = %v, want FZF_LISTEN_REFUSED/api_key_required", err)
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

		// Keep one connection across the authorized and rejected actions.
		// The read after Close must observe the server ending that exact stream.
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
		testutil.FailErr(t, "connect to listener", err)
		defer conn.Close()
		in := bufio.NewReader(conn)
		exchange := func(method, key, body string, want int) []byte {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+"/", strings.NewReader(body))
			testutil.FailErr(t, "create listener request", err)
			if key != "" {
				req.Header.Set("x-api-key", key)
			}
			testutil.FailErr(t, "write listener request", req.Write(conn))
			resp, err := http.ReadResponse(in, req)
			testutil.FailErr(t, "read listener response", err)
			data, err := io.ReadAll(resp.Body)
			testutil.FailErr(t, "consume listener response", err)
			testutil.FailErr(t, "finish listener response", resp.Body.Close())
			if resp.StatusCode != want || resp.Close {
				t.Fatalf("%s: status=%d close=%t, want %d and keep-alive", method, resp.StatusCode, resp.Close, want)
			}
			return data
		}
		const key = "session-key-123"
		exchange(http.MethodGet, "", "", http.StatusUnauthorized)
		var state map[string]any
		testutil.FailErr(t, "decode state", json.Unmarshal(exchange(http.MethodGet, key, "", http.StatusOK), &state))
		if state["total"] != float64(2) {
			t.Fatalf("listener state total = %v, want 2", state["total"])
		}
		exchange(http.MethodPost, key, "reload(echo hi)", http.StatusOK)
		auth.Update(func(cfg *PolicyConfig) { cfg.AllowExec = false })
		exchange(http.MethodPost, key, "reload(echo blocked)", http.StatusForbidden)

		// Close session -> listener socket must close cleanly with zero leak.
		testutil.FailErr(t, "close listener session", p.Close())
		<-outCh
		if b, err := in.ReadByte(); err != io.EOF {
			t.Fatalf("closed listener returned byte %x, error %v, want EOF", b, err)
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
		Argv:          []string{"fzf"},
		Cwd:           dir,
		Env:           map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts.txt"},
		HostAuthority: sessionFileAuthority(t, dir),
		Input:         strings.NewReader("one\ntwo\n"),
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
		HostAuthority:  sessionFileAuthority(t, dir),
		ExpectedOptRev: "0000000000000000000000000000000000000000000000000000000000000000",
		Input:          strings.NewReader("one\n"),
	})
	var revRef *RefusalError
	if !errors.As(err, &revRef) || revRef.Code != policycode.FzfOptsFileRefused || revRef.Effect != "option-file" || revRef.Reason != "revision_changed" {
		t.Fatalf("expected FZF_OPTS_FILE_REFUSED/revision_changed, got %v", err)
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
			} else if !bytes.HasPrefix(lastFrame, []byte("> ")) || !bytes.HasSuffix(lastFrame, []byte("\x1b[1;3H")) {
				// Cancel must leave the rendered screen as the last frame.
				t.Fatalf("cancel emitted unexpected final frame (expected rendered TUI, no settlement): %x (%q)",
					lastFrame, string(lastFrame))
			}
		})
	}
}
