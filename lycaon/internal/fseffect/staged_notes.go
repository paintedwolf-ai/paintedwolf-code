package fseffect

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
)

// stagedNote is written before a hidden entry exists in a project, so that the
// next start can settle one that a stop left there.
type stagedNote struct {
	ID       uint64 `json:"id"`
	Folder   string `json:"folder"`
	FolderID string `json:"folder_id"`
	Name     string `json:"name"`
	Target   string `json:"target"`
	// Aside marks content that was moved out of the way. It is never ours.
	Aside bool `json:"aside,omitempty"`
	// Kept marks an entry that a settlement left for the person. It is not touched again.
	Kept bool `json:"kept,omitempty"`
}

// stagedLine is one line of an engine's notes: a note, the written file that is
// about to change places with the target, or the end of a note.
type stagedLine struct {
	Note *stagedNote `json:"note,omitempty"`
	ID   uint64      `json:"id,omitempty"`
	// Ours is empty again if the names could not be exchanged.
	Ours *writtenFile `json:"ours,omitempty"`
	Done bool         `json:"done,omitempty"`
}

// writtenFile recognizes a file this engine wrote, and whether it is untouched.
type writtenFile struct {
	Identity string `json:"identity,omitempty"`
	Digest   string `json:"digest,omitempty"`
}

const (
	stagedNotesSuffix  = ".notes"
	stagedNotesCompact = 1 << 20
)

// stagedNotes is the file one running engine appends to. The engine holds its
// lock for as long as it lives, so a free lock means that its writer is gone.
type stagedNotes struct {
	lock   *FileLock // Held until the engine ends.
	file   *os.File
	exempt []string // The engine's own state,
	noted  []string // except the project folders in it.

	mu      sync.Mutex
	flushed sync.Cond
	size    int64
	last    uint64
	open    int
	written uint64
	synced  uint64
	syncing bool
}

var keptNotes struct {
	sync.RWMutex
	notes *stagedNotes
}

func currentNotes() *stagedNotes {
	keptNotes.RLock()
	defer keptNotes.RUnlock()
	return keptNotes.notes
}

func newStagedNotes(lock *FileLock, file *os.File, stateFolder string, projectFolders []string) *stagedNotes {
	notes := &stagedNotes{lock: lock, file: file, exempt: spellings(stateFolder), noted: spellings(projectFolders...)}
	notes.flushed.L = &notes.mu
	return notes
}

func spellings(paths ...string) []string {
	var out []string
	for _, path := range paths {
		out = append(out, filepath.Clean(path), fspath.CanonicalPath(path))
	}
	return out
}

func (n *stagedNotes) covers(folder string) bool {
	return !beneath(folder, n.exempt) || beneath(folder, n.noted)
}

func beneath(folder string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		return folder == root || strings.HasPrefix(folder, root+string(os.PathSeparator))
	})
}

func (n *stagedNotes) begin(note stagedNote) (uint64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.last++
	note.ID = n.last
	n.open++
	if err := n.appendLocked(stagedLine{Note: &note}, true); err != nil {
		n.open--
		return 0, err
	}
	return note.ID, nil
}

// exchanging records the written file before it changes places with the target.
func (n *stagedNotes) exchanging(id uint64, ours writtenFile) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.appendLocked(stagedLine{ID: id, Ours: &ours}, true)
}

// notExchanged takes exchanging back. Losing this line keeps a file too many.
func (n *stagedNotes) notExchanged(id uint64) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.appendLocked(stagedLine{ID: id, Ours: &writtenFile{}}, false)
}

// done ends a note whose hidden entry is gone. A lost line is harmless: the next
// start then finds nothing under the name.
func (n *stagedNotes) done(id uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	_ = n.appendLocked(stagedLine{ID: id, Done: true}, false)
	if n.open--; n.open == 0 && n.size > stagedNotesCompact && !n.syncing {
		if n.file.Truncate(0) == nil {
			n.size = 0
		}
	}
}

// appendLocked shares one synchronization among the writers waiting for it.
func (n *stagedNotes) appendLocked(line stagedLine, durable bool) error {
	raw, err := json.Marshal(line)
	if err != nil {
		return err
	}
	written, err := n.file.WriteAt(append(raw, '\n'), n.size)
	if err != nil {
		return errors.Join(err, n.file.Truncate(n.size))
	}
	n.size += int64(written)
	n.written++
	mine := n.written
	for durable && n.synced < mine {
		if n.syncing {
			n.flushed.Wait()
			continue
		}
		n.syncing = true
		upTo := n.written
		n.mu.Unlock()
		err := n.file.Sync()
		n.mu.Lock()
		n.syncing = false
		if err == nil {
			n.synced = upTo
		}
		n.flushed.Broadcast()
		if err != nil {
			return err
		}
	}
	return nil
}

// openNotes reads the notes that were not ended. A last line without its end was
// never synchronized, so nothing was created for it.
func openNotes(raw []byte) (map[uint64]stagedNote, map[uint64]writtenFile, error) {
	notes, ours := map[uint64]stagedNote{}, map[uint64]writtenFile{}
	lines := strings.Split(string(raw), "\n")
	for _, text := range lines[:len(lines)-1] {
		var line stagedLine
		if err := json.Unmarshal([]byte(text), &line); err != nil {
			return nil, nil, err
		}
		switch {
		case line.Note != nil:
			notes[line.Note.ID] = *line.Note
		case line.Done:
			delete(notes, line.ID)
		case line.Ours != nil:
			ours[line.ID] = *line.Ours
		}
	}
	return notes, ours, nil
}

// KeptFile is another program's file that a stopped write left under a hidden
// name, while a newer file has its own. Each start returns it until it is gone.
type KeptFile struct {
	Path   string
	Target string
}

// settledKept holds what the last settlement kept, by name.
var settledKept atomic.Pointer[map[string][]KeptFile]

func rememberKept(kept []KeptFile) {
	byName := make(map[string][]KeptFile, len(kept))
	for _, file := range kept {
		name := filepath.Base(file.Path)
		byName[name] = append(byName[name], file)
	}
	settledKept.Store(&byName)
}

// KeptTarget returns the file that a kept one is a version of.
func KeptTarget(path string) (string, bool) {
	byName := settledKept.Load()
	if byName == nil {
		return "", false
	}
	for _, file := range (*byName)[filepath.Base(path)] {
		if fspath.CanonicalPath(filepath.Dir(file.Path)) == fspath.CanonicalPath(filepath.Dir(path)) {
			return file.Target, true
		}
	}
	return "", false
}
