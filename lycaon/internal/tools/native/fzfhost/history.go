package fzfhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// historyFileMode is the mode fzf gives a history file it creates.
const historyFileMode os.FileMode = 0o600

// historyWriteAttempts bounds re-reads when another writer moves the history
// file between its read and the commit.
const historyWriteAttempts = 3

// ErrHistoryChanged reports that the history file no longer holds its read base.
var ErrHistoryChanged = errors.New("fzf history changed before commit")

// HistoryWrite is one --history revision for the host write door. BaseSHA256
// is the digest of the bytes the revision was computed from; empty means the
// file was absent. Admit rechecks live session authority just before commit.
type HistoryWrite struct {
	Boundary   *sandbox.Boundary
	Tool       string
	Target     projectpaths.Resolved
	BaseSHA256 string
	Content    []byte
	Mode       os.FileMode
	Admit      func() error
}

// HistoryWriter publishes a HistoryWrite through the attributed workspace
// write door, returning ErrHistoryChanged when the base no longer holds.
type HistoryWriter func(ctx context.Context, tctx tools.ToolContext, w HistoryWrite) error

// bindHistory binds a history path through the held-path owner, preserving
// read/write separation: a read-only session may read admitted history but
// never write it.
func (h *HostAuthority) bindHistory(ctx context.Context, path string, write bool) (projectpaths.BoundPath, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return projectpaths.BoundPath{}, err
	}
	if h.cfg.Paths == nil {
		return projectpaths.BoundPath{}, &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "no_path_owner"}
	}
	if write && h.cfg.ToolContext.Source.ReadOnly {
		return projectpaths.BoundPath{}, &RefusalError{
			Code:   policycode.FzfHistoryRefused,
			Effect: "history",
			Reason: "history_write_read_only",
			Detail: "history write refused in read-only session",
		}
	}
	bound, err := h.cfg.Paths.Bind(ctx, path, write)
	if err != nil {
		reason := "history_read_refused"
		if write {
			reason = "history_write_refused"
		}
		return projectpaths.BoundPath{}, &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: reason, Detail: err.Error()}
	}
	if protectedpath.IsCredentialFile(bound.Resolved.ScopeRel) {
		return projectpaths.BoundPath{}, &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "credential_path_refused"}
	}
	return bound, nil
}

// ReadHistoryLines reads a history file through the held-path owner up to MaxHistoryBytes.
func (h *HostAuthority) ReadHistoryLines(ctx context.Context, path string) ([]string, error) {
	bound, err := h.bindHistory(ctx, path, false)
	if err != nil {
		return nil, err
	}
	lines, _, err := h.readHistory(bound)
	return lines, err
}

// readHistory returns the file's lines and the digest of its bytes; an absent
// file has no lines and an empty digest.
func (h *HostAuthority) readHistory(bound projectpaths.BoundPath) ([]string, string, error) {
	data, err := readBoundFileLimited(bound, h.cfg.MaxHistoryBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	trimmed := strings.Trim(string(data), "\n")
	if trimmed == "" {
		return nil, hex.EncodeToString(sum[:]), nil
	}
	return strings.Split(trimmed, "\n"), hex.EncodeToString(sum[:]), nil
}

// bindHistoryReadWrite authorizes both directions: a history write rewrites
// the file from its current lines, so a denied read refuses the write too.
func (h *HostAuthority) bindHistoryReadWrite(ctx context.Context, path string) (read, write projectpaths.BoundPath, err error) {
	if read, err = h.bindHistory(ctx, path, false); err != nil {
		return read, write, err
	}
	write, err = h.bindHistory(ctx, path, true)
	return read, write, err
}

// EnsureHistoryFile implements fzf filter-mode --history setup: it leaves an
// existing history file unchanged and creates a missing one, empty, through
// the host write door. A file that appears before commit wins unchanged.
func (h *HostAuthority) EnsureHistoryFile(ctx context.Context, path string) (created bool, err error) {
	read, write, err := h.bindHistoryReadWrite(ctx, path)
	if err != nil {
		return false, err
	}
	if _, base, err := h.readHistory(read); err != nil || base != "" {
		return false, err
	}
	err = h.publishHistory(ctx, write, "", []byte{})
	if errors.Is(err, ErrHistoryChanged) {
		return false, nil
	}
	return err == nil, err
}

// AppendHistoryLine appends entry as fzf does: the newest maxSize lines, each
// newline-terminated, replace the file atomically through the host write door.
// A concurrent change re-reads the file so no other writer's entry is lost.
// The write lands after the accepting call returns, so a refusal is recorded
// as a history receipt.
func (h *HostAuthority) AppendHistoryLine(ctx context.Context, path string, entry string, maxSize int) error {
	if entry == "" {
		return nil
	}
	err := h.appendHistoryLine(ctx, path, entry, maxSize)
	if err != nil {
		code, reason := structuredReceiptOutcome(err)
		h.recordReceipt(ChildReceipt{Kind: "history", Refused: true, RefusalCode: code, Reason: reason})
	}
	return err
}

func (h *HostAuthority) appendHistoryLine(ctx context.Context, path string, entry string, maxSize int) error {
	read, write, err := h.bindHistoryReadWrite(ctx, path)
	if err != nil {
		return err
	}
	for range historyWriteAttempts {
		lines, base, err := h.readHistory(read)
		if err != nil {
			return err
		}
		lines = append(lines, entry)
		if maxSize > 0 && len(lines) > maxSize {
			lines = lines[len(lines)-maxSize:]
		}
		content := strings.Join(lines, "\n") + "\n"
		if int64(len(content)) > h.cfg.MaxHistoryBytes {
			return &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "history_budget_exceeded"}
		}
		if err := h.publishHistory(ctx, write, base, []byte(content)); !errors.Is(err, ErrHistoryChanged) {
			return err
		}
	}
	return &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "history_changed"}
}

func (h *HostAuthority) publishHistory(ctx context.Context, bound projectpaths.BoundPath, base string, content []byte) error {
	if h.cfg.WriteHistory == nil {
		return &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "no_write_door"}
	}
	target, err := bound.MutationTarget()
	if err != nil {
		return &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "history_write_refused", Detail: err.Error()}
	}
	return h.cfg.WriteHistory(ctx, h.cfg.ToolContext, HistoryWrite{
		Boundary:   h.cfg.Paths.Boundary(),
		Tool:       h.cfg.Tool,
		Target:     target,
		BaseSHA256: base,
		Content:    content,
		Mode:       historyFileMode,
		Admit:      func() error { return h.CheckCurrentAuthority(ctx) },
	})
}
