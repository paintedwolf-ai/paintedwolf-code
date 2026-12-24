package fzfhost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestFzfHostDataArgumentDoesNotChangeRequestedEffect(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()

	t.Run("default authorizer treats ordinary data arguments as exec not clipboard", func(t *testing.T) {
		auth := NewDefaultAuthorizer(PolicyConfig{
			AllowedRoot:    dir,
			AllowExec:      true,
			AllowClipboard: false,
		})
		var mu sync.Mutex
		var dispatched []string
		var refusals []error

		p, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{
				"fzf",
				"--bind", "ctrl-a:execute-silent(printf '%s' hello)",
				"--bind", "ctrl-b:execute-silent(printf '%s' clip)",
				"--bind", "ctrl-c:execute-silent(printf '%s' pbcopy)",
			},
			Cwd:        dir,
			Input:      strings.NewReader("alpha\n"),
			Authorizer: auth,
			ExecCommand: func(_ context.Context, _ string, command string, _ map[string]string) ([]byte, []byte, int, error) {
				mu.Lock()
				dispatched = append(dispatched, command)
				mu.Unlock()
				return nil, nil, 0, nil
			},
			OnRefusal: func(_ string, _ string, err error) {
				mu.Lock()
				refusals = append(refusals, err)
				mu.Unlock()
			},
		})
		testutil.FailErr(t, "start data invariance session", err)
		outCh := drainReader(p)

		// Ctrl-A, Ctrl-B, Ctrl-C differ only in ordinary data ("hello", "clip", "pbcopy").
		_, err = p.Write([]byte{0x01, 0x02, 0x03})
		testutil.FailErr(t, "write data invariance keys", err)

		mu.Lock()
		gotDispatched := append([]string(nil), dispatched...)
		gotRefusals := append([]error(nil), refusals...)
		mu.Unlock()

		if len(gotRefusals) != 0 {
			t.Fatalf("unexpected refusals for ordinary exec data: %v", gotRefusals)
		}
		if len(gotDispatched) != 3 {
			t.Fatalf("dispatched = %v, want all 3 exec commands dispatched", gotDispatched)
		}

		// With exec revoked and clipboard granted, all three refuse as FZF_EXEC_REFUSED.
		auth.Update(func(cfg *PolicyConfig) {
			cfg.AllowExec = false
			cfg.AllowClipboard = true
		})
		_, err = p.Write([]byte{0x01, 0x02, 0x03})
		testutil.FailErr(t, "write post-revoke data keys", err)

		mu.Lock()
		afterDispatched := len(dispatched)
		afterRefusals := append([]error(nil), refusals...)
		mu.Unlock()

		if afterDispatched != 3 {
			t.Fatalf("dispatched after exec revoke = %d, want 3", afterDispatched)
		}
		if len(afterRefusals) != 3 {
			t.Fatalf("refusals after exec revoke = %v, want 3", afterRefusals)
		}
		for _, rErr := range afterRefusals {
			var ref *RefusalError
			if !errors.As(rErr, &ref) || ref.Code != policycode.FzfExecRefused || ref.Reason != "exec_not_granted" {
				t.Fatalf("refusal = %v, want FZF_EXEC_REFUSED/exec_not_granted", rErr)
			}
		}

		_ = p.Close()
		<-outCh
	})

	t.Run("host authority treats ordinary data arguments as exec not clipboard", func(t *testing.T) {
		var mu sync.Mutex
		var dispatched []string
		hostAuth := NewHostAuthority(HostAuthorityConfig{
			AllowedRoot:    dir,
			AllowClipboard: false,
			ClipboardSink:  nil,
			ExecRunner: func(_ context.Context, _ string, command string, _ map[string]string) ([]byte, int, error) {
				mu.Lock()
				dispatched = append(dispatched, command)
				mu.Unlock()
				return nil, 0, nil
			},
		})
		var refusals []error
		p, err := StartSession(context.Background(), SessionConfig{
			Argv: []string{
				"fzf",
				"--bind", "ctrl-a:execute-silent(printf '%s' hello)",
				"--bind", "ctrl-b:execute-silent(printf '%s' clip)",
				"--bind", "ctrl-c:execute-silent(printf '%s' pbcopy)",
			},
			Cwd:           dir,
			Input:         strings.NewReader("alpha\n"),
			HostAuthority: hostAuth,
			OnRefusal: func(_ string, _ string, err error) {
				mu.Lock()
				refusals = append(refusals, err)
				mu.Unlock()
			},
		})
		testutil.FailErr(t, "start host authority data session", err)
		outCh := drainReader(p)

		_, err = p.Write([]byte{0x01, 0x02, 0x03})
		testutil.FailErr(t, "write host authority data keys", err)

		mu.Lock()
		gotDispatched := append([]string(nil), dispatched...)
		gotRefusals := append([]error(nil), refusals...)
		mu.Unlock()

		if len(gotRefusals) != 0 {
			t.Fatalf("unexpected refusals on HostAuthority: %v", gotRefusals)
		}
		if len(gotDispatched) != 3 {
			t.Fatalf("HostAuthority dispatched = %v, want 3", gotDispatched)
		}
		for _, rec := range hostAuth.ChildReceipts() {
			if rec.Refused {
				t.Fatalf("unexpected refused child receipt: %+v", rec)
			}
		}

		_ = p.Close()
		<-outCh

		// Unresolved exec authority stays closed even if clipboard is granted.
		var clipCalls atomic.Int32
		closedAuth := NewHostAuthority(HostAuthorityConfig{
			AllowedRoot:    dir,
			AllowClipboard: true,
			ClipboardSink: func(context.Context, string) error {
				clipCalls.Add(1)
				return nil
			},
		})
		for _, cmd := range []string{"printf '%s' hello", "printf '%s' clip", "printf '%s' pbcopy"} {
			err := closedAuth.AuthorizeCommand(context.Background(), "execute", cmd)
			var ref *RefusalError
			if !errors.As(err, &ref) || ref.Code != policycode.FzfExecRefused || ref.Reason != "exec_not_granted" {
				t.Fatalf("unresolved exec authority for %q = %v, want FZF_EXEC_REFUSED/exec_not_granted", cmd, err)
			}
		}
		if clipCalls.Load() != 0 {
			t.Fatalf("clipboard sink called during exec authorization: calls=%d", clipCalls.Load())
		}
	})
}

func TestFzfHostUnauthorizedEffectsNeverDispatchAndRevocationAtDispatch(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()

	t.Run("unauthorized effects never dispatch", func(t *testing.T) {
		var execCalls, clipCalls, popupCalls atomic.Int32
		hostAuth := NewHostAuthority(HostAuthorityConfig{
			AllowedRoot: dir,
			ToolContext: tools.ToolContext{
				Source: tools.InvocationSource{ReadOnly: true},
			},
			ExecRunner: func(context.Context, string, string, map[string]string) ([]byte, int, error) {
				execCalls.Add(1)
				return nil, 0, nil
			},
			AllowClipboard: false,
			ClipboardSink: func(context.Context, string) error {
				clipCalls.Add(1)
				return nil
			},
			AllowPopup: false,
		})
		cbs := buildHostCallbacks(context.Background(), dir, nil, nil, SessionConfig{
			popupRunner: func(context.Context, string, []string, map[string]string) ([]byte, int, error) {
				popupCalls.Add(1)
				return nil, 0, nil
			},
		}, hostAuth, hostAuth, nil, lookupInEnvPath)

		_, _, _, err := cbs.ExecCommand(context.Background(), "execute", "printf '%s' ok", nil)
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != policycode.FzfExecRefused || ref.Reason != "read_only_session" {
			t.Fatalf("read-only exec err = %v, want FZF_EXEC_REFUSED/read_only_session", err)
		}

		err = cbs.WriteClipboard(context.Background(), "data")
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfClipboardRefused || ref.Reason != "clipboard_not_granted" {
			t.Fatalf("ungranted clipboard err = %v, want FZF_CLIPBOARD_REFUSED/clipboard_not_granted", err)
		}

		_, _, err = cbs.OpenPopup(context.Background(), "center", nil)
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfPopupRefused || ref.Reason != "popup_not_granted" {
			t.Fatalf("ungranted popup err = %v, want FZF_POPUP_REFUSED/popup_not_granted", err)
		}

		err = hostAuth.AuthorizeListen(context.Background(), fzf.HostListenAddr{Host: "localhost", Port: 0}, false)
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused || ref.Reason != "listen_not_granted" {
			t.Fatalf("ungranted listen err = %v, want FZF_LISTEN_REFUSED/listen_not_granted", err)
		}

		if execCalls.Load() != 0 || clipCalls.Load() != 0 || popupCalls.Load() != 0 {
			t.Fatalf("unauthorized effects dispatched: exec=%d clip=%d popup=%d", execCalls.Load(), clipCalls.Load(), popupCalls.Load())
		}

		// Granted clipboard without a configured sink also refuses.
		noSinkAuth := NewHostAuthority(HostAuthorityConfig{
			AllowedRoot:    dir,
			AllowClipboard: true,
			ClipboardSink:  nil,
		})
		err = noSinkAuth.AuthorizeClipboard(context.Background())
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfClipboardRefused || ref.Reason != "no_clipboard_sink" {
			t.Fatalf("nil sink clipboard err = %v, want FZF_CLIPBOARD_REFUSED/no_clipboard_sink", err)
		}
	})

	t.Run("revocation is honored at dispatch for every effect", func(t *testing.T) {
		var revoked atomic.Bool
		var execCalls, clipCalls, popupCalls atomic.Int32
		hostAuth := NewHostAuthority(HostAuthorityConfig{
			AllowedRoot: dir,
			Launch: lycexec.LaunchPlan{
				CurrentAuthority: func(context.Context) error {
					if revoked.Load() {
						return errors.New("session authority revoked")
					}
					return nil
				},
			},
			ExecRunner: func(context.Context, string, string, map[string]string) ([]byte, int, error) {
				execCalls.Add(1)
				return []byte("ok"), 0, nil
			},
			ListenGrant: ListenGrant{Current: func(context.Context) confine.LocalNetworkGrant {
				return confine.LocalNetworkGrant{Listen: true}
			}},
			AllowClipboard: true,
			ClipboardSink: func(context.Context, string) error {
				clipCalls.Add(1)
				return nil
			},
			AllowPopup: true,
		})
		cbs := buildHostCallbacks(context.Background(), dir, nil, map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0"}, SessionConfig{
			popupRunner: func(context.Context, string, []string, map[string]string) ([]byte, int, error) {
				popupCalls.Add(1)
				return nil, 0, nil
			},
		}, hostAuth, hostAuth, nil, func(string, map[string]string) (string, error) {
			return "/usr/bin/tmux", nil
		})

		// Before revocation, authorized effects dispatch.
		_, _, _, err := cbs.ExecCommand(context.Background(), "execute", "printf '%s' before", nil)
		testutil.FailErr(t, "exec before revoke", err)
		testutil.FailErr(t, "clipboard before revoke", cbs.WriteClipboard(context.Background(), "before"))
		testutil.FailErr(t, "listen before revoke", hostAuth.AuthorizeListen(context.Background(), fzf.HostListenAddr{Host: "localhost", Port: 0}, false))
		_, _, err = cbs.OpenPopup(context.Background(), "center", nil)
		testutil.FailErr(t, "popup before revoke", err)

		if execCalls.Load() != 1 || clipCalls.Load() != 1 || popupCalls.Load() != 1 {
			t.Fatalf("pre-revoke calls: exec=%d clip=%d popup=%d, want 1 each", execCalls.Load(), clipCalls.Load(), popupCalls.Load())
		}

		// Revoke mid-session; every subsequent dispatch must refuse with FZF_AUTHORITY_REVOKED.
		revoked.Store(true)

		_, _, _, err = cbs.ExecCommand(context.Background(), "execute", "printf '%s' after", nil)
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != policycode.FzfAuthorityRevoked || ref.Reason != "authority_revoked" {
			t.Fatalf("post-revoke exec err = %v, want FZF_AUTHORITY_REVOKED/authority_revoked", err)
		}

		err = cbs.WriteClipboard(context.Background(), "after")
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfAuthorityRevoked || ref.Reason != "authority_revoked" {
			t.Fatalf("post-revoke clipboard err = %v, want FZF_AUTHORITY_REVOKED/authority_revoked", err)
		}

		err = hostAuth.AuthorizeListen(context.Background(), fzf.HostListenAddr{Host: "localhost", Port: 0}, false)
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfAuthorityRevoked || ref.Reason != "authority_revoked" {
			t.Fatalf("post-revoke listen err = %v, want FZF_AUTHORITY_REVOKED/authority_revoked", err)
		}

		_, _, err = cbs.OpenPopup(context.Background(), "center", nil)
		ref = nil
		if !errors.As(err, &ref) || ref.Code != policycode.FzfAuthorityRevoked || ref.Reason != "authority_revoked" {
			t.Fatalf("post-revoke popup err = %v, want FZF_AUTHORITY_REVOKED/authority_revoked", err)
		}

		if execCalls.Load() != 1 || clipCalls.Load() != 1 || popupCalls.Load() != 1 {
			t.Fatalf("post-revoke dispatch occurred: exec=%d clip=%d popup=%d, want 1 each", execCalls.Load(), clipCalls.Load(), popupCalls.Load())
		}
	})
}
