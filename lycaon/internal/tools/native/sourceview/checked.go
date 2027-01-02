package sourceview

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Checked lets one write take away what a path holds. Every write of a tool
// demands one. Only this package makes them: CheckReplaced compares the content
// with what the session read, and the other constructors each state why there is
// nothing to compare, which Admit holds the write to. The zero value lets
// nothing through.
type Checked struct {
	path    string
	reason  reason
	movedTo string
	changes []UnseenChange
}

type reason uint8

const (
	unchecked reason = iota
	compared
	newEntry
	edited
	kept
	movedAway
	renamed
	emptyFolder
	decidedEarlier
)

// NewEntry is for a path where nothing stands. The write makes the entry and
// replaces none.
func NewEntry(path string) Checked { return Checked{path: path, reason: newEntry} }

// Edited is for new content that was made from what the file holds, and for a
// patch that states every line it removes. Changes that nobody read stay in it.
// The write verifies that the file still holds that content.
func Edited(path string) Checked { return Checked{path: path, reason: edited} }

// Kept is for a change of permissions, times or ownership.
func Kept(path string) Checked { return Checked{path: path, reason: kept} }

// MovedAway is for the removal that ends a move: to holds a copy of the content.
func MovedAway(path, to string) Checked { return Checked{path: path, reason: movedAway, movedTo: to} }

// Renamed is for an entry that only gets another name, where path is that entry
// already: on a disk that ignores case, or as another name of the same file.
func Renamed(path string) Checked { return Checked{path: path, reason: renamed} }

// EmptyFolder is for the removal of a folder that holds nothing.
func EmptyFolder(path string) Checked { return Checked{path: path, reason: emptyFolder} }

// At narrows a check of a folder to one path in it.
func (c Checked) At(path string) Checked {
	if !c.covers(path) {
		return Checked{}
	}
	at := Checked{path: path, reason: c.reason, movedTo: c.movedTo}
	for _, change := range c.changes {
		if within(path, change.Path()) {
			at.changes = append(at.changes, change)
		}
	}
	return at
}

// Makes reports whether the path must still be free when the write lands.
func (c Checked) Makes() bool { return c.reason == newEntry }

// Edits reports whether the new content is an edit of the old.
func (c Checked) Edits() bool { return c.reason == edited }

// Changes are the unread changes that the write may take away.
func (c Checked) Changes() []UnseenChange { return c.changes }

// Report records that the write has landed, and with it that the unread changes
// are gone.
func (c Checked) Report(ctx context.Context, tc tools.ToolContext) {
	ReportReplaced(ctx, tc, c.changes...)
}

// Effect is the part of a write that a check is held to.
type Effect struct {
	Path, MovedTo string
	Op            api.SourceChangeOp
	// Folder is set for a folder, and Recursive when its content goes too.
	Folder, Recursive bool
	// Metadata is set when the content stays as it is.
	Metadata bool
}

// ErrUnchecked refuses a write whose caller holds no check for it. It is a
// fault of the host.
var ErrUnchecked = errors.New("nothing checked what this write takes away")

// Admit refuses a write that the check was not made for.
func (c Checked) Admit(effect Effect) error {
	if !c.covers(effect.Path) || !c.allows(effect) {
		return ErrUnchecked
	}
	return nil
}

func (c Checked) allows(effect Effect) bool {
	removes := effect.Op == api.SourceChangeOpDelete
	switch c.reason {
	case compared, decidedEarlier:
		return true
	case newEntry:
		return effect.Op == api.SourceChangeOpCreate
	case edited:
		return !effect.Folder && effect.Op != api.SourceChangeOpRename
	case kept:
		return effect.Metadata
	case movedAway:
		return removes && effect.MovedTo == c.movedTo
	case renamed:
		return effect.Op == api.SourceChangeOpRename || removes && !effect.Folder
	case emptyFolder:
		return removes && effect.Folder && !effect.Recursive
	case unchecked:
	}
	return false
}

func (c Checked) covers(path string) bool {
	return c.reason != unchecked && path != "" && within(c.path, path)
}

// within reports whether path is at or below root.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Pending holds the checks of a program's file changes from their review to
// their publication, by absolute path.
type Pending struct {
	mu      sync.Mutex
	byPath  map[string]Checked
	decided bool
}

// FinishDecided marks the changes as reviewed before the engine stopped. Their
// revisions still hold them to the content that was checked then.
func (p *Pending) FinishDecided() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decided = true
}

// Hold keeps the check of the file at path until its change is published.
func (p *Pending) Hold(path string, checked Checked) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byPath == nil {
		p.byPath = map[string]Checked{}
	}
	p.byPath[path] = checked
}

// At returns the check of the file at path. It reports false when the program's
// review did not come to that file.
func (p *Pending) At(path string) (Checked, bool) {
	if p == nil {
		return Checked{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if checked, held := p.byPath[path]; held {
		return checked, true
	}
	return Checked{path: path, reason: decidedEarlier}, p.decided
}

// Report reports what the publication of the file at path took away, once.
func (p *Pending) Report(ctx context.Context, tc tools.ToolContext, path string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	checked, held := p.byPath[path]
	if held {
		p.byPath[path] = Checked{path: checked.path, reason: checked.reason}
	}
	p.mu.Unlock()
	checked.Report(ctx, tc)
}
