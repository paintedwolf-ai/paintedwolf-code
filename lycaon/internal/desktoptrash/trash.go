// Package desktoptrash moves selected entries through the host operating system trash.
package desktoptrash

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// Receipt identifies the exact entry returned by the native Trash service or
// placed in a root's private recovery directory. It retains no file contents
// and is unavailable after that entry is removed or replaced.
type Receipt struct {
	FormatVersion int    `json:"format_version"`
	Platform      string `json:"platform"`
	Path          string `json:"path"`
	Identity      string `json:"identity"`
	Metadata      string `json:"metadata,omitempty"`
}

// Destination selects where a moved-aside entry is retained: the operating
// system Trash for human deletions or the root's private recovery directory
// for agent removals and replacements.
type Destination struct {
	system   bool
	expected string
	source   fseffect.Location
	dir      string
	key      string
	relocate func(fseffect.Location, fseffect.Location, string) error
}

// SystemTrash selects the host operating system Trash.
func SystemTrash() Destination {
	return Destination{system: true}
}

// RecoveryArea selects a host-protected recovery directory on the same
// filesystem as the entry's root.
func RecoveryArea(source fseffect.Location, expected, dir, key string, relocate func(fseffect.Location, fseffect.Location, string) error) Destination {
	return Destination{source: source, expected: expected, dir: dir, key: key, relocate: relocate}
}

var (
	ErrUnavailable = errors.New("the item is no longer available in Trash")
	// ErrSubvolumeSourceCleanupIncomplete reports that the destination copy is
	// complete but removing the staged original source failed.
	ErrSubvolumeSourceCleanupIncomplete = errors.New("desktoptrash: destination copy is complete but removing original source failed")
	// ErrSubvolumeSourceLeftover reports that the destination copy is complete
	// but the original source could not be returned to its original path and
	// remains at the named private path.
	ErrSubvolumeSourceLeftover = errors.New("desktoptrash: destination copy is complete but original source remains at private path")
)

// HasSourceLeftover reports whether err indicates the destination copy is
// complete while the original source or a remnant remains at a private path.
func HasSourceLeftover(err error) bool {
	return errors.Is(err, ErrSubvolumeSourceCleanupIncomplete) || errors.Is(err, ErrSubvolumeSourceLeftover)
}

// Move moves path to the operating system Trash; it never falls back to permanent removal.
func Move(ctx context.Context, path string) (Receipt, error) {
	return MoveTo(ctx, path, SystemTrash())
}

// NewReceipt builds a v1 trash receipt for the running platform.
func NewReceipt(path, identity string) Receipt {
	return Receipt{
		FormatVersion: 1,
		Platform:      runtime.GOOS,
		Path:          path,
		Identity:      identity,
	}
}

// ValidForHost reports whether receipt is a well-formed v1 receipt for the running platform.
func (r Receipt) ValidForHost() bool {
	return r.FormatVersion == 1 && r.Platform == runtime.GOOS && filepath.IsAbs(r.Path) && r.Identity != ""
}

// MoveTo moves path to dest (system Trash or agent recovery area) and records
// its destination path and kernel entry identity without reading file contents.
func MoveTo(ctx context.Context, path string, dest Destination) (Receipt, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return Receipt{}, fmt.Errorf("trash requires an absolute path")
	}
	if err := ctx.Err(); err != nil {
		return Receipt{}, err
	}
	if !dest.system {
		return moveToRecoveryArea(dest)
	}
	receipt, moveErr := platformMove(path)
	if receipt.Path == "" {
		if moveErr == nil {
			moveErr = fmt.Errorf("native Trash did not return a recovery location")
		}
		return receipt, moveErr
	}
	identity, identityErr := fspath.EntryIdentity(receipt.Path)
	metadata := receipt.Metadata
	receipt = NewReceipt(receipt.Path, identity)
	receipt.Metadata = metadata
	return receipt, errors.Join(moveErr, identityErr)
}

func moveToRecoveryArea(dest Destination) (Receipt, error) {
	if dest.expected == "" {
		return Receipt{}, fseffect.ErrPostcondition
	}
	if !filepath.IsAbs(dest.dir) || strings.TrimSpace(dest.key) == "" {
		return Receipt{}, fmt.Errorf("recovery area requires an absolute directory and key")
	}
	if err := os.MkdirAll(dest.dir, 0o700); err != nil {
		return Receipt{}, err
	}
	if err := gitrepo.EnsureRecoveryExcluded(dest.source.Root); err != nil {
		slog.Warn("the recovery folder could not be excluded from Git", "error", err)
	}
	relocate := dest.relocate
	if relocate == nil {
		relocate = fseffect.RelocateGuarded
	}
	target := fseffect.Location{Root: dest.dir, Rel: dest.key}
	targetPath := filepath.Join(dest.dir, dest.key)
	moveErr := relocate(dest.source, target, dest.expected)
	published, err := fspath.EntryIdentity(targetPath)
	if err != nil {
		if moveErr != nil && errors.Is(err, os.ErrNotExist) {
			return Receipt{}, moveErr
		}
		return Receipt{}, fmt.Errorf("observe recovery entry at %q: %w", targetPath, errors.Join(moveErr, err))
	}
	if published == dest.expected {
		return NewReceipt(targetPath, published), moveErr
	}
	// A refused rename proves nothing about an occupant of the destination.
	// Only undo a completed move, and never replace a new source entry.
	var publication *fseffect.PublicationError
	if moveErr != nil && (!errors.As(moveErr, &publication) || !publication.Publication.Committed()) {
		return Receipt{}, errors.Join(fseffect.ErrPostcondition, moveErr)
	}
	if err := fseffect.RelocateGuarded(target, dest.source, published); err != nil {
		return Receipt{}, fmt.Errorf("%w: could not restore replacement from %q: %w", fseffect.ErrPostcondition, targetPath, errors.Join(moveErr, err))
	}
	return Receipt{}, errors.Join(fseffect.ErrPostcondition, moveErr)
}

// RestoreWith restores receipt to destination using relocate when provided.
func RestoreWith(ctx context.Context, receipt Receipt, destination fseffect.Location, relocate func(fseffect.Location, fseffect.Location, string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !receipt.ValidForHost() {
		return ErrUnavailable
	}
	identity, err := fspath.EntryIdentity(receipt.Path)
	if os.IsNotExist(err) {
		return errors.Join(ErrUnavailable, err)
	}
	if err != nil {
		if HasSourceLeftover(err) {
			_ = removeTrashMetadata(receipt)
		}
		return err
	}
	if !fspath.SameEntryAcrossRestart(receipt.Identity, identity) {
		return ErrUnavailable
	}
	if relocate != nil {
		err = relocate(fseffect.Location{Root: filepath.Dir(receipt.Path), Rel: filepath.Base(receipt.Path)}, destination, receipt.Identity)
	} else {
		err = restoreEntry(receipt, destination)
	}
	if err != nil {
		if HasSourceLeftover(err) {
			_ = removeTrashMetadata(receipt)
		}
		return err
	}
	// Restoration has completed; stale native metadata cannot undo that effect.
	_ = removeTrashMetadata(receipt)
	return nil
}
