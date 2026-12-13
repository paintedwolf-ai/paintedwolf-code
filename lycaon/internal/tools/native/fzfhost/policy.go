// Package fzfhost implements host-isolated interactive terminal and effect
// adapters for native fzf, shared by the held-terminal argv path and portable
// command ports.
package fzfhost

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	fzf "github.com/junegunn/fzf/src"
)

// RefusalError is a structured host refusal for a disallowed fzf effect.
type RefusalError struct {
	Code   string
	Effect string
	Reason string
	Detail string
}

func (e *RefusalError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("fzf %s refused (%s/%s): %s", e.Effect, e.Code, e.Reason, e.Detail)
	}
	return fmt.Sprintf("fzf %s refused (%s/%s)", e.Effect, e.Code, e.Reason)
}

// EffectAuthorizer reauthorizes every fzf effect at startup and at each
// subsequent callback (including --bind triggers and --listen HTTP events).
type EffectAuthorizer interface {
	AuthorizeCommand(ctx context.Context, kind string, command string) error
	AuthorizeHistory(ctx context.Context, path string, write bool) (string, error)
	AuthorizeListen(ctx context.Context, addr fzf.HostListenAddr, unsafe bool) error
	AuthorizeClipboard(ctx context.Context) error
	AuthorizePopup(ctx context.Context, tmuxSpec string) error
	AuthorizeWalker(ctx context.Context, root string) (string, error)
}

// PolicyConfig configures DefaultAuthorizer's live capability grants.
// Methods on DefaultAuthorizer are concurrency-safe so tests and session
// controllers can revoke grants mid-session.
type PolicyConfig struct {
	AllowedRoot       string
	AllowExec         bool
	AllowedCommands   []string // Optional prefix/program allowlist; empty means any when AllowExec is true.
	DeniedCommands    []string // Explicit denylist checked even when AllowExec is true.
	AllowHistoryRead  bool
	AllowHistoryWrite bool
	AllowListen       bool
	AllowRemoteListen bool
	AllowListenUnsafe bool
	AllowClipboard    bool
	AllowPopup        bool
	AllowWalker       bool
}

// DefaultAuthorizer enforces confinement and dynamic reauthorization for fzf
// effects without consulting ambient process state.
type DefaultAuthorizer struct {
	mu  sync.RWMutex
	cfg PolicyConfig
}

// NewDefaultAuthorizer creates a thread-safe DefaultAuthorizer.
func NewDefaultAuthorizer(cfg PolicyConfig) *DefaultAuthorizer {
	return &DefaultAuthorizer{cfg: cfg}
}

// Update replaces the active policy atomically (e.g. to test mid-session revocation).
func (a *DefaultAuthorizer) Update(fn func(*PolicyConfig)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(&a.cfg)
}

// AuthorizeCommand checks command execution grants and clipboard helper rules.
func (a *DefaultAuthorizer) AuthorizeCommand(_ context.Context, kind string, command string) error {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()

	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return &RefusalError{Code: "FZF_EFFECT_REFUSED", Effect: kind, Reason: "empty_command"}
	}
	if isClipboardHelperCommand(trimmed) && !cfg.AllowClipboard {
		return &RefusalError{
			Code:   "FZF_CLIPBOARD_REFUSED",
			Effect: "clipboard",
			Reason: "clipboard_not_granted",
			Detail: "clipboard helper requires explicit clipboard grant",
		}
	}
	if !cfg.AllowExec {
		return &RefusalError{
			Code:   "FZF_EXEC_REFUSED",
			Effect: kind,
			Reason: "exec_not_granted",
			Detail: "command execution capability not granted",
		}
	}
	prog := firstCommandWord(trimmed)
	for _, denied := range cfg.DeniedCommands {
		if denied != "" && (prog == denied || strings.Contains(trimmed, denied)) {
			return &RefusalError{
				Code:   "FZF_EXEC_REFUSED",
				Effect: kind,
				Reason: "command_denied",
				Detail: fmt.Sprintf("command %q is denied by host policy", prog),
			}
		}
	}
	if len(cfg.AllowedCommands) > 0 {
		matched := false
		for _, allowed := range cfg.AllowedCommands {
			if allowed == prog {
				matched = true
				break
			}
		}
		if !matched {
			return &RefusalError{
				Code:   "FZF_EXEC_REFUSED",
				Effect: kind,
				Reason: "command_not_allowed",
				Detail: fmt.Sprintf("command %q is not in host allowlist", prog),
			}
		}
	}
	return nil
}

// AuthorizeHistory resolves path inside AllowedRoot and verifies read/write grant.
func (a *DefaultAuthorizer) AuthorizeHistory(_ context.Context, path string, write bool) (string, error) {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()

	if write && !cfg.AllowHistoryWrite {
		return "", &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "history_write_not_granted",
		}
	}
	if !write && !cfg.AllowHistoryRead {
		return "", &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "history_read_not_granted",
		}
	}
	resolved, err := resolveInsideRoot(cfg.AllowedRoot, path)
	if err != nil {
		return "", &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "path_outside_root",
			Detail: err.Error(),
		}
	}
	return resolved, nil
}

// AuthorizeListen checks listener grants, remote-bind policy, and --listen-unsafe.
func (a *DefaultAuthorizer) AuthorizeListen(_ context.Context, addr fzf.HostListenAddr, unsafe bool) error {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()

	if !cfg.AllowListen {
		return &RefusalError{
			Code:   "FZF_LISTEN_REFUSED",
			Effect: "listen",
			Reason: "listen_not_granted",
		}
	}
	if !addr.IsLocal() && !cfg.AllowRemoteListen {
		return &RefusalError{
			Code:   "FZF_LISTEN_REFUSED",
			Effect: "listen",
			Reason: "remote_listen_not_granted",
		}
	}
	if addr.Sock != "" {
		if _, err := resolveInsideRoot(cfg.AllowedRoot, addr.Sock); err != nil {
			return &RefusalError{
				Code:   "FZF_LISTEN_REFUSED",
				Effect: "listen",
				Reason: "socket_outside_root",
				Detail: err.Error(),
			}
		}
	}
	if unsafe && !cfg.AllowListenUnsafe {
		return &RefusalError{
			Code:   "FZF_LISTEN_REFUSED",
			Effect: "listen-unsafe",
			Reason: "listen_unsafe_not_granted",
		}
	}
	return nil
}

// AuthorizeClipboard checks clipboard write grants.
func (a *DefaultAuthorizer) AuthorizeClipboard(_ context.Context) error {
	a.mu.RLock()
	allow := a.cfg.AllowClipboard
	a.mu.RUnlock()
	if !allow {
		return &RefusalError{
			Code:   "FZF_CLIPBOARD_REFUSED",
			Effect: "clipboard",
			Reason: "clipboard_not_granted",
		}
	}
	return nil
}

// AuthorizePopup checks popup helper (--tmux) grants.
func (a *DefaultAuthorizer) AuthorizePopup(_ context.Context, _ string) error {
	a.mu.RLock()
	allow := a.cfg.AllowPopup
	a.mu.RUnlock()
	if !allow {
		return &RefusalError{
			Code:   "FZF_POPUP_REFUSED",
			Effect: "popup",
			Reason: "popup_not_granted",
		}
	}
	return nil
}

// AuthorizeWalker validates walker root stays within AllowedRoot.
func (a *DefaultAuthorizer) AuthorizeWalker(_ context.Context, root string) (string, error) {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	if !cfg.AllowWalker {
		return "", &RefusalError{
			Code:   "FZF_WALKER_REFUSED",
			Effect: "walker",
			Reason: "walker_not_granted",
		}
	}
	if root == "" {
		root = "."
	}
	resolved, err := resolveInsideRoot(cfg.AllowedRoot, root)
	if err != nil {
		return "", &RefusalError{
			Code:   "FZF_WALKER_REFUSED",
			Effect: "walker",
			Reason: "path_outside_root",
			Detail: err.Error(),
		}
	}
	return resolved, nil
}

func resolveInsideRoot(root, target string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("no admitted root configured")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if evalRoot, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil {
		absRoot = evalRoot
	}
	if strings.HasPrefix(target, "~") {
		return "", fmt.Errorf("tilde path %q outside admitted root", target)
	}
	candidate := target
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(absRoot, candidate)
	}
	absTarget, err := filepath.Abs(filepath.Clean(candidate))
	if err != nil {
		return "", err
	}
	// Resolve parent symlinks when target itself may not exist yet.
	if evalTarget, evalErr := filepath.EvalSymlinks(absTarget); evalErr == nil {
		absTarget = evalTarget
	} else if evalParent, parentErr := filepath.EvalSymlinks(filepath.Dir(absTarget)); parentErr == nil {
		absTarget = filepath.Join(evalParent, filepath.Base(absTarget))
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes admitted root", target)
	}
	return absTarget, nil
}

func firstCommandWord(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return ""
	}
	return filepath.Base(fields[0])
}

func isClipboardHelperCommand(cmd string) bool {
	for _, field := range strings.Fields(cmd) {
		base := strings.ToLower(filepath.Base(strings.Trim(field, "|;&")))
		switch base {
		case "pbcopy", "xclip", "xsel", "wl-copy", "clip", "clip.exe":
			return true
		}
	}
	return false
}
